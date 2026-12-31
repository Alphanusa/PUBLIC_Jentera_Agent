// Package agent membuat komputer Windows atau desktop Linux bisa dikendalikan dari Jentera,
// tanpa SSH server dan tanpa membuka port: package ini yang menghubungi Jentera, lalu
// memegang terminalnya. Server Linux tidak memakainya, tetapi Jentera Agent dan SSH.
// Aplikasi desktop Jentera menjalankannya di dalam prosesnya sendiri dan menyediakan
// tampilannya. Protokolnya ada di docs/agent-windows.md di repo backend.
//
// Terminal berjalan sebagai akun yang sedang login. AI di dalamnya bisa membaca
// dan mengubah semua file akun itu, jadi tampilkan peringatan sebelum menyalakannya.
//
// Package ini sengaja tidak menyediakan API lewat pipe atau port. Program lain di akun
// yang sama, termasuk AI di dalam terminal, akan bisa memanggilnya.
package agent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

var (
	ErrElevated      = errors.New("aplikasi berjalan dengan hak administrator, jalankan ulang sebagai akun biasa")
	ErrNoSecret      = errors.New("rahasia tidak ada")
	ErrNotFound      = errors.New("tidak ditemukan")
	ErrAlreadyLinked = errors.New("PC ini sudah terdaftar di Jentera itu")
	ErrNotInControl  = errors.New("kendali sedang dipegang Jentera")
	ErrEnded         = errors.New("sesi sudah berakhir")
)

// Supported melaporkan apakah komputer ini bisa dikendalikan.
func Supported() bool { return runtime.GOOS == "windows" || runtime.GOOS == "linux" }

// Risks adalah hak administrator yang bisa didapat AI di komputer ini tanpa popup
// persetujuan. Tampilkan peringatannya sebelum menyalakan Agent.
type Risks struct {
	Admin  bool // sudo tanpa password, atau UAC yang diatur ke "Never notify"
	Docker bool // akun ini bisa memakai Docker milik root, hanya diperiksa di Linux
}

// Secrets menyimpan rahasia, misalnya di Windows Credential Manager. Get mengembalikan
// ErrNoSecret kalau name tidak ada.
type Secrets interface {
	Get(name string) (string, error)
	Set(name, value string) error
	Delete(name string) error
}

type Options struct {
	Dir       string // folder data, tanpa rahasia
	HelperDir string // folder jentera-admin, ditambahkan ke PATH setiap terminal
	Version   string // versi aplikasi, tampil di Jentera
	Secrets   Secrets
	Logger    *slog.Logger
}

// Status sebuah Link.
const (
	StatusOff          = "off"          // salah satu sakelar mati
	StatusConnecting   = "connecting"   // belum pernah tersambung sejak dinyalakan
	StatusConnected    = "connected"    //
	StatusDisconnected = "disconnected" // akan dicoba lagi
	StatusReplaced     = "replaced"     // koneksi lain memakai identitas PC ini, tunggu Reconnect
	StatusRemoved      = "removed"      // dicabut di Jentera, harus didaftarkan lagi
)

// Link adalah satu Jentera tempat PC ini terdaftar.
type Link struct {
	ID          string // ID Jentera
	Name        string // nama Jentera
	Address     string
	ServerID    string
	ServerName  string // nama PC ini di Jentera
	Fingerprint string // dari kunci PC, berbeda untuk setiap Jentera
	Enabled     bool   // sakelar Jentera ini; sakelar utama ada di Agent.Enabled
	Profiles    bool   // Jentera ini mengikuti Profile; versi lama selalu memakai login bawaan
	Status      string
	Reason      string // kalimat untuk ditampilkan, kosong kalau tidak ada masalah
	Since       time.Time
}

// Session adalah terminal yang dibuka Jentera di PC ini. Sesi yang berakhir masih ada di
// daftar sampai satu jam.
type Session struct {
	ID        string
	LinkID    string
	LinkName  string
	Name      string
	Purpose   string
	Directory string
	Running   bool
	Local     bool   // orang di PC ini memegang kendali
	Holder    string // pemegang kendali di Jentera, kosong kalau tidak ada
	StartedAt time.Time
	EndedAt   time.Time
	Cols      int
	Rows      int
}

// saved adalah satu Jentera di pc.json. Private key-nya ada di Secrets.
type saved struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Address    string `json:"address"`
	ServerID   string `json:"server_id"`
	ServerName string `json:"server_name"`
	LoginKey   string `json:"login_key"` // satu-satunya kunci yang boleh masuk
	PublicKey  string `json:"public_key"`
	Secret     string `json:"secret"` // nama private key di Secrets
	Off        bool   `json:"off,omitempty"`
	Removed    bool   `json:"removed,omitempty"`
	Profiles   bool   `json:"profiles,omitempty"` // pernah meminta daftar profil
}

type settings struct {
	Enabled       bool      `json:"enabled"`
	ProjectFolder string    `json:"project_folder,omitempty"`
	Profiles      []Profile `json:"profiles,omitempty"` // dari prioritas tertinggi
	Links         []saved   `json:"links"`
}

type Agent struct {
	o      Options
	bootID string // berubah setiap proses mulai, saat semua terminal lama hilang
	wg     sync.WaitGroup

	saving sync.Mutex // menjaga urutan penulisan pc.json

	mu        sync.Mutex
	ctx       context.Context // nil sebelum Start
	enabled   bool
	projects  string // folder project, kosong berarti bawaannya
	profiles  []Profile
	links     []*link
	terminals map[string]*terminal
	subs      map[chan struct{}]struct{}
}

// elevated diganti oleh tes, karena runner CI selalu berjalan sebagai Administrator.
var elevated = isElevated

func New(o Options) (*Agent, error) {
	if o.Dir == "" || o.Secrets == nil {
		return nil, errors.New("Dir dan Secrets wajib diisi")
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	a := &Agent{o: o, bootID: newID(), profiles: ownProfiles(nil), terminals: map[string]*terminal{}, subs: map[chan struct{}]struct{}{}}
	data, err := os.ReadFile(a.file())
	if errors.Is(err, os.ErrNotExist) {
		return a, nil
	}
	if err != nil {
		return nil, err
	}
	var s settings
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", a.file(), err)
	}
	a.enabled, a.projects, a.profiles = s.Enabled, s.ProjectFolder, ownProfiles(s.Profiles)
	for _, l := range s.Links {
		a.links = append(a.links, newLink(l))
	}
	return a, nil
}

func (a *Agent) file() string { return filepath.Join(a.o.Dir, "pc.json") }

// save menulis pengaturan. Pemanggil tidak boleh memegang a.mu.
func (a *Agent) save() error {
	a.saving.Lock()
	defer a.saving.Unlock()
	a.mu.Lock()
	s := settings{Enabled: a.enabled, ProjectFolder: a.projects, Links: []saved{}}
	for _, p := range a.profiles {
		p.Links = slices.Clone(p.Links)
		s.Profiles = append(s.Profiles, p)
	}
	for _, l := range a.links {
		s.Links = append(s.Links, l.saved)
	}
	a.mu.Unlock()
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(a.o.Dir, 0o700); err != nil {
		return err
	}
	// Ganti sekaligus, supaya listrik mati tidak meninggalkan file setengah jadi.
	if err := os.WriteFile(a.file()+".baru", data, 0o600); err != nil {
		return err
	}
	return os.Rename(a.file()+".baru", a.file())
}

// Start menyambungkan PC kalau sakelarnya menyala, lalu langsung kembali. Saat ctx
// berakhir, koneksi diputus dan semua terminal dihentikan; Wait menunggu itu selesai.
// Dengan ErrElevated, package tetap bisa dipakai tetapi tidak tersambung.
func (a *Agent) Start(ctx context.Context) error {
	a.mu.Lock()
	a.ctx = ctx
	a.mu.Unlock()
	a.wg.Go(func() {
		<-ctx.Done()
		a.StopAll()
	})
	if a.Enabled() && elevated() {
		return ErrElevated
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.connectAll()
	return nil
}

func (a *Agent) Wait() { a.wg.Wait() }

func (a *Agent) Enabled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.enabled
}

// SetEnabled adalah sakelar utama untuk semua Jentera. Saat mati, tidak ada koneksi keluar.
// Terminal yang sudah terbuka tetap berjalan; hentikan dengan StopAll.
func (a *Agent) SetEnabled(on bool) error {
	if on && elevated() {
		return ErrElevated
	}
	a.mu.Lock()
	a.enabled = on
	if on {
		a.connectAll()
	} else {
		for _, l := range a.links {
			a.disconnect(l)
		}
	}
	a.changed()
	a.mu.Unlock()
	return a.save()
}

// SetLinkEnabled menyalakan atau mematikan satu Jentera tanpa menghapus pendaftarannya.
// Terminal miliknya tetap berjalan, sama seperti di SetEnabled.
func (a *Agent) SetLinkEnabled(linkID string, on bool) error {
	if on && elevated() {
		return ErrElevated
	}
	a.mu.Lock()
	l := a.link(linkID)
	if l == nil {
		a.mu.Unlock()
		return ErrNotFound
	}
	l.saved.Off = !on
	if on {
		a.connectAll()
	} else {
		a.disconnect(l)
	}
	a.changed()
	a.mu.Unlock()
	return a.save()
}

// APIError adalah penolakan dari Jentera.
type APIError struct {
	Status  int
	Code    string // kode tetap, misalnya name_taken
	Message string // untuk ditampilkan
}

func (e *APIError) Error() string { return e.Message }

// parseAddress mengubah alamat yang diketik user menjadi origin. Alamat tanpa enkripsi
// hanya boleh ke komputer ini sendiri, karena isinya bisa diubah di jaringan.
func parseAddress(address string) (*url.URL, error) {
	address = strings.TrimSpace(address)
	if !strings.Contains(address, "://") {
		address = "https://" + address
	}
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || u.User != nil {
		return nil, errors.New("alamat Jentera tidak valid")
	}
	ip := net.ParseIP(u.Hostname())
	local := u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()
	if u.Scheme != "https" && (u.Scheme != "http" || !local) {
		return nil, errors.New("alamat Jentera harus memakai https")
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

// Register mendaftarkan PC ini sebagai server baru di Jentera. client sudah membawa login
// user yang punya server:write, dan hanya dipakai untuk satu request ini. Penolakan dari
// Jentera berupa *APIError.
func (a *Agent) Register(ctx context.Context, address, name, description string, client *http.Client) (Link, error) {
	base, err := parseAddress(address)
	if err != nil {
		return Link{}, err
	}
	a.mu.Lock()
	linked := slices.ContainsFunc(a.links, func(l *link) bool { return l.saved.Address == base.String() && !l.saved.Removed })
	a.mu.Unlock()
	if linked {
		return Link{}, ErrAlreadyLinked
	}
	return a.join(func(publicKey string) (saved, error) {
		var reply struct {
			Server struct {
				Name string `json:"name"`
			} `json:"server"`
			Agent access `json:"agent"`
		}
		err := call(ctx, client, http.MethodPost, base.JoinPath("/v1/servers"), map[string]string{
			"platform": runtime.GOOS, "name": name, "description": description, "public_key": publicKey}, &reply)
		return reply.Agent.saved(base, reply.Server.Name), err
	})
}

// ReplaceKey memakai PC ini untuk server yang sudah pernah didaftarkan dengan Register,
// misalnya setelah aplikasi dipasang ulang. PC yang tadinya memakai server itu tidak bisa
// tersambung lagi.
func (a *Agent) ReplaceKey(ctx context.Context, address, serverID, serverName string, client *http.Client) (Link, error) {
	base, err := parseAddress(address)
	if err != nil {
		return Link{}, err
	}
	return a.join(func(publicKey string) (saved, error) {
		var reply access
		err := call(ctx, client, http.MethodPut, base.JoinPath("/v1/servers", serverID, "agent-key"), map[string]string{"public_key": publicKey}, &reply)
		return reply.saved(base, serverName), err
	})
}

// access adalah AgentAccess di kontrak backend.
type access struct {
	JenteraID   string `json:"jentera_id"`
	JenteraName string `json:"jentera_name"`
	ServerID    string `json:"server_id"`
	LoginKey    string `json:"login_key"`
}

func (r access) saved(base *url.URL, serverName string) saved {
	return saved{ID: r.JenteraID, Name: r.JenteraName, Address: base.String(), ServerID: r.ServerID, ServerName: serverName, LoginKey: r.LoginKey}
}

// join membuat kunci PC, mengirim public key-nya lewat send, lalu menyimpan hubungannya.
// Private key tidak pernah dikirim, dan setiap Jentera mendapat kunci yang berbeda.
func (a *Agent) join(send func(publicKey string) (saved, error)) (Link, error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Link{}, err
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		return Link{}, err
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	// Disimpan dulu, supaya Jentera tidak mencatat PC yang kuncinya gagal disimpan.
	secret := "pc-" + newID()
	if err := a.o.Secrets.Set(secret, base64.StdEncoding.EncodeToString(private.Seed())); err != nil {
		return Link{}, fmt.Errorf("menyimpan kunci PC: %w", err)
	}
	s, err := send(line)
	if err == nil {
		if _, _, _, _, e := ssh.ParseAuthorizedKey([]byte(s.LoginKey)); e != nil || s.ID == "" || s.ServerID == "" {
			err = errors.New("jawaban Jentera tidak lengkap")
		}
	}
	if err != nil {
		a.deleteKey(secret)
		return Link{}, err
	}
	s.PublicKey, s.Secret = line, secret

	l := newLink(s)
	a.mu.Lock()
	var old *link
	if i := slices.IndexFunc(a.links, func(other *link) bool { return other.saved.ID == s.ID }); i >= 0 {
		old = a.links[i]
		a.disconnect(old)
		a.links[i] = l
	} else {
		a.links = append(a.links, l)
	}
	a.mu.Unlock()
	if old != nil {
		a.stopLink(s.ID)
		a.deleteKey(old.saved.Secret)
	}
	err = a.save()
	a.mu.Lock()
	defer a.mu.Unlock()
	if !elevated() {
		a.connectAll()
	}
	a.changed()
	return l.view(a.enabled), err
}

// call memanggil API Jentera dan membaca isi data dari jawabannya.
func call(ctx context.Context, client *http.Client, method string, to *url.URL, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, method, to.String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	reply := struct {
		Message string `json:"message"`
		Error   string `json:"error"`
		Data    any    `json:"data"`
	}{Data: out}
	err = json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&reply)
	if response.StatusCode/100 != 2 {
		return &APIError{response.StatusCode, reply.Error, cmp.Or(reply.Message, "Jentera menjawab "+response.Status)}
	}
	if err != nil {
		return fmt.Errorf("jawaban Jentera tidak bisa dibaca: %w", err)
	}
	return nil
}

// Unregister menghapus hubungan dengan satu Jentera beserta semua terminalnya di PC ini.
// Servernya tetap ada di Jentera sebagai terputus sampai dihapus di sana.
func (a *Agent) Unregister(linkID string) error {
	a.mu.Lock()
	l := a.link(linkID)
	if l == nil {
		a.mu.Unlock()
		return ErrNotFound
	}
	a.disconnect(l)
	a.links = slices.DeleteFunc(a.links, func(other *link) bool { return other == l })
	a.forgetLink(linkID)
	a.changed()
	a.mu.Unlock()
	a.stopLink(linkID)
	a.deleteKey(l.saved.Secret)
	return a.save()
}

func (a *Agent) deleteKey(secret string) {
	if err := a.o.Secrets.Delete(secret); err != nil && !errors.Is(err, ErrNoSecret) {
		a.o.Logger.Warn("Menghapus kunci PC gagal", "error", err)
	}
}

// Reconnect menyambung lagi sekarang, misalnya setelah StatusReplaced.
func (a *Agent) Reconnect(linkID string) error {
	if elevated() {
		return ErrElevated
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	l := a.link(linkID)
	if l == nil {
		return ErrNotFound
	}
	a.disconnect(l)
	a.connectAll()
	a.changed()
	return nil
}

// link butuh a.mu.
func (a *Agent) link(id string) *link {
	for _, l := range a.links {
		if l.saved.ID == id {
			return l
		}
	}
	return nil
}

func (a *Agent) Links() []Link {
	a.mu.Lock()
	defer a.mu.Unlock()
	views := make([]Link, len(a.links))
	for i, l := range a.links {
		views[i] = l.view(a.enabled)
	}
	return views
}

// Sessions mengembalikan sesi dari semua Jentera, yang terbaru lebih dulu.
func (a *Agent) Sessions() []Session {
	a.mu.Lock()
	names := map[string]string{}
	for _, l := range a.links {
		names[l.saved.ID] = l.saved.Name
	}
	terminals := a.list("")
	a.mu.Unlock()
	views := make([]Session, len(terminals))
	for i, t := range terminals {
		views[i] = t.view()
		views[i].LinkName = names[t.link]
	}
	slices.SortFunc(views, func(x, y Session) int { return y.StartedAt.Compare(x.StartedAt) })
	return views
}

// Subscribe memberi tahu setiap kali isi Links atau Sessions berubah. Beberapa perubahan
// bisa digabung menjadi satu. Panggil fungsi kedua untuk berhenti.
func (a *Agent) Subscribe() (<-chan struct{}, func()) {
	c := make(chan struct{}, 1)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.subs[c] = struct{}{}
	return c, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.subs, c)
	}
}

// changed memberi tahu pendengar dan koneksi. Butuh a.mu.
func (a *Agent) changed() {
	for c := range a.subs {
		poke(c)
	}
	for _, l := range a.links {
		poke(l.sync)
	}
}

// tellChanged meminta satu Jentera yang sedang tersambung membaca ulang keterangan komputer
// ini. linkID kosong berarti semuanya.
func (a *Agent) tellChanged(linkID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, l := range a.links {
		if linkID == "" || l.saved.ID == linkID {
			poke(l.reread)
		}
	}
}

func (a *Agent) notify() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.changed()
}

func poke(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func whoami() (computer, account string) {
	computer, _ = os.Hostname()
	if u, err := user.Current(); err == nil {
		account = u.Username
	}
	return computer, account
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // tidak pernah gagal
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
