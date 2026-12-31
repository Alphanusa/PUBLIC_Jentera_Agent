package agent

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
)

const (
	dialTimeout      = 20 * time.Second
	handshakeTimeout = 30 * time.Second
	pingEvery        = 30 * time.Second
	pingTimeout      = 15 * time.Second
	maxRetryDelay    = time.Minute
)

// Close code dari Jentera.
const (
	closeWrongKey = 4401
	closeDisabled = 4403
	closeRemoved  = 4404
	closeReplaced = 4409
)

// link adalah satu Jentera. Isinya dijaga Agent.mu, kecuali sync dan reread.
type link struct {
	saved  saved
	status string // kosong berarti StatusOff
	reason string
	since  time.Time
	cancel context.CancelFunc // nil kalau tidak sedang dijalankan
	done   chan struct{}      // ditutup saat run terakhir selesai
	sync   chan struct{}      // ada perubahan yang mungkin perlu dikabarkan ke Jentera
	reread chan struct{}      // Jentera perlu membaca ulang keterangan komputer ini
}

func newLink(s saved) *link {
	return &link{saved: s, since: time.Now(), sync: make(chan struct{}, 1), reread: make(chan struct{}, 1)}
}

func (l *link) view(enabled bool) Link {
	v := Link{ID: l.saved.ID, Name: l.saved.Name, Address: l.saved.Address, ServerID: l.saved.ServerID, ServerName: l.saved.ServerName,
		Enabled: !l.saved.Off, Profiles: l.saved.Profiles, Status: l.status, Reason: l.reason, Since: l.since}
	if key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(l.saved.PublicKey)); err == nil {
		v.Fingerprint = ssh.FingerprintSHA256(key)
	}
	switch {
	case l.saved.Removed:
		v.Status = StatusRemoved
		if v.Reason == "" {
			v.Reason = reasonRemoved
		}
	case !enabled || l.saved.Off || v.Status == "":
		v.Status, v.Reason = StatusOff, ""
	}
	return v
}

// connectAll menjalankan semua link yang belum berjalan dan sakelarnya menyala. Butuh a.mu.
func (a *Agent) connectAll() {
	if a.ctx == nil || a.ctx.Err() != nil || !a.enabled {
		return
	}
	for _, l := range a.links {
		if l.cancel != nil || l.saved.Off || l.saved.Removed {
			continue
		}
		ctx, cancel := context.WithCancel(a.ctx)
		before, done := l.done, make(chan struct{})
		l.cancel, l.done = cancel, done
		l.status, l.reason, l.since = StatusConnecting, "", time.Now()
		a.wg.Go(func() {
			defer close(done)
			defer cancel()
			if before != nil {
				<-before // koneksi lama harus selesai dulu, supaya tidak saling menggantikan
			}
			a.run(ctx, l)
		})
	}
}

// disconnect menghentikan satu link. Butuh a.mu.
func (a *Agent) disconnect(l *link) {
	if l.cancel != nil {
		l.cancel()
		l.cancel = nil
	}
	l.status, l.reason, l.since = "", "", time.Now()
}

// set mencatat keadaan link, kecuali kalau run ini sudah dihentikan.
func (a *Agent) set(ctx context.Context, l *link, status, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil || l.status == status && l.reason == reason {
		return
	}
	l.status, l.reason, l.since = status, reason, time.Now()
	a.o.Logger.Info("Koneksi ke Jentera", "jentera", l.saved.Name, "status", status, "reason", reason)
	a.changed()
}

const (
	reasonRemoved   = "PC ini sudah dicabut di Jentera. Daftarkan lagi untuk memakainya."
	reasonWrongKey  = "Jentera memakai kunci lain untuk PC ini. Daftarkan lagi untuk menggantinya."
	reasonDisabled  = "PC ini dinonaktifkan di Jentera."
	reasonReplaced  = "Ada koneksi lain yang memakai identitas PC ini."
	reasonLost      = "Koneksi ke Jentera terputus."
	reasonNoAnswer  = "Jentera tidak bisa dihubungi."
	reasonNotProven = "Server di alamat itu tidak bisa membuktikan bahwa ia Jentera yang terdaftar."
	reasonNoKey     = "Kunci PC tidak bisa dibaca dari penyimpanan rahasia komputer ini."
)

// verdict adalah alasan sebuah koneksi berakhir.
type verdict struct {
	status  string // StatusDisconnected berarti dicoba lagi
	reason  string
	slow    bool // langsung pakai jeda terpanjang
	reached bool // sempat tersambung
}

// run menjaga satu link tetap tersambung sampai ctx berakhir.
func (a *Agent) run(ctx context.Context, l *link) {
	delay := time.Second
	for {
		v := a.connect(ctx, l)
		if ctx.Err() != nil {
			return
		}
		switch v.status {
		case StatusRemoved:
			a.removed(ctx, l, v.reason)
			return
		case StatusReplaced:
			a.set(ctx, l, v.status, v.reason)
			return
		}
		a.set(ctx, l, v.status, v.reason)
		if v.reached {
			delay = time.Second
		}
		wait := delay + rand.N(delay/2)
		if v.slow {
			wait = maxRetryDelay
		}
		delay = min(delay*2, maxRetryDelay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// removed berlaku saat orang mencabut PC ini di Jentera: semua terminalnya dihentikan,
// supaya AI di dalamnya tidak bekerja terus tanpa ada yang mengawasi.
func (a *Agent) removed(ctx context.Context, l *link, reason string) {
	a.mu.Lock()
	if ctx.Err() != nil {
		a.mu.Unlock()
		return
	}
	l.saved.Removed = true
	l.status, l.reason, l.since = StatusRemoved, reason, time.Now()
	a.changed()
	a.mu.Unlock()
	a.o.Logger.Warn("PC dicabut di Jentera", "jentera", l.saved.Name)
	a.stopLink(l.saved.ID)
	a.deleteKey(l.saved.Secret)
	if err := a.save(); err != nil {
		a.o.Logger.Error("Menyimpan pengaturan gagal", "error", err)
	}
}

func (a *Agent) config(l *link) (*ssh.ServerConfig, error) {
	text, err := a.o.Secrets.Get(l.saved.Secret)
	if err != nil {
		return nil, err
	}
	seed, err := base64.StdEncoding.DecodeString(text)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("isi kunci PC tidak valid")
	}
	signer, err := ssh.NewSignerFromKey(ed25519.NewKeyFromSeed(seed))
	if err != nil {
		return nil, err
	}
	login, _, _, _, err := ssh.ParseAuthorizedKey([]byte(l.saved.LoginKey))
	if err != nil {
		return nil, err
	}
	config := &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-Jentera-Agent",
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if string(key.Marshal()) != string(login.Marshal()) {
				return nil, errors.New("kunci login bukan milik Jentera ini")
			}
			return nil, nil
		},
	}
	config.AddHostKey(signer)
	return config, nil
}

// connect membuka satu koneksi dan melayaninya sampai putus.
func (a *Agent) connect(ctx context.Context, l *link) verdict {
	config, err := a.config(l)
	if err != nil {
		a.o.Logger.Error("Membaca kunci PC gagal", "error", err)
		return verdict{status: StatusDisconnected, reason: reasonNoKey, slow: true}
	}
	dialing, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	ws, response, err := websocket.Dial(dialing, l.saved.Address+"/v1/agent/connect?server_id="+l.saved.ServerID, &websocket.DialOptions{
		// Alamat Jentera sudah pasti sejak didaftarkan, jadi tidak ada alasan untuk pindah.
		HTTPClient: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	})
	if err != nil {
		if response != nil && response.StatusCode == http.StatusNotFound && deleted(response.Body) {
			return verdict{status: StatusRemoved, reason: reasonRemoved}
		}
		a.o.Logger.Debug("Menghubungi Jentera gagal", "error", err)
		return verdict{status: StatusDisconnected, reason: reasonNoAnswer}
	}
	defer func() { _ = ws.CloseNow() }()

	ctx, cancel = context.WithCancel(ctx)
	defer cancel()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(pingEvery):
			}
			ping, cancel := context.WithTimeout(ctx, pingTimeout)
			err := ws.Ping(ping)
			cancel()
			if err != nil {
				_ = ws.CloseNow() // jaringan mati tidak terlihat tanpa ini
				return
			}
		}
	}()
	pipe := &codeConn{Conn: websocket.NetConn(ctx, ws, websocket.MessageBinary)}
	slow := time.AfterFunc(handshakeTimeout, func() { _ = ws.CloseNow() })
	conn, channels, requests, err := ssh.NewServerConn(pipe, config)
	slow.Stop()
	if err != nil {
		if v, ok := pipe.verdict(); ok {
			return v
		}
		a.o.Logger.Warn("Memeriksa identitas Jentera gagal", "jentera", l.saved.Name, "error", err)
		var auth *ssh.ServerAuthError
		if errors.As(err, &auth) {
			return verdict{status: StatusDisconnected, reason: reasonNotProven, slow: true}
		}
		return verdict{status: StatusDisconnected, reason: reasonNoAnswer}
	}
	a.set(ctx, l, StatusConnected, "")
	a.serve(ctx, l, conn, channels, requests)
	if v, ok := pipe.verdict(); ok {
		v.reached = true
		return v
	}
	return verdict{status: StatusDisconnected, reason: reasonLost, reached: true}
}

// deleted membedakan jawaban Jentera dari 404 milik reverse proxy, yang juga muncul saat
// Jentera sedang dimulai ulang.
func deleted(body io.Reader) bool {
	var reply struct {
		Error string `json:"error"`
	}
	return json.NewDecoder(io.LimitReader(body, 64<<10)).Decode(&reply) == nil && reply.Error == "server_not_found"
}

// codeConn mengingat close code dari Jentera, yang tidak diteruskan package ssh.
type codeConn struct {
	net.Conn
	code atomic.Int32
}

func (c *codeConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if code := websocket.CloseStatus(err); code > 0 {
		c.code.Store(int32(code))
	}
	return n, err
}

func (c *codeConn) verdict() (verdict, bool) {
	switch c.code.Load() {
	case closeRemoved:
		return verdict{status: StatusRemoved, reason: reasonRemoved}, true
	case closeWrongKey:
		return verdict{status: StatusRemoved, reason: reasonWrongKey}, true
	case closeDisabled:
		return verdict{status: StatusDisconnected, reason: reasonDisabled, slow: true}, true
	case closeReplaced:
		return verdict{status: StatusReplaced, reason: reasonReplaced}, true
	}
	return verdict{}, false
}
