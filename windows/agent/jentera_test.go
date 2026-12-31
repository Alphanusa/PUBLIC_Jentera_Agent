package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
)

func init() { elevated = func() bool { return false } }

// jentera adalah backend tiruan yang mengikuti docs/agent-windows.md di repo backend.
type jentera struct {
	t       *testing.T
	id      string
	server  *httptest.Server
	control chan controlState
	changed chan struct{}

	mu       sync.Mutex
	login    ssh.Signer
	pcKey    string // public key yang terdaftar
	attempts int
	client   *ssh.Client
	ws       *websocket.Conn
	status   int    // bukan 0: jawaban HTTP untuk connect
	body     string // bersama status
	code     websocket.StatusCode
}

func newJentera(t *testing.T, id string) *jentera {
	j := &jentera{t: t, id: id, login: newSigner(t), control: make(chan controlState, 100), changed: make(chan struct{}, 100)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/servers", j.register)
	mux.HandleFunc("PUT /v1/servers/{id}/agent-key", j.replace)
	mux.HandleFunc("GET /v1/agent/connect", j.connect)
	j.server = httptest.NewServer(mux)
	t.Cleanup(j.server.Close)
	return j
}

func newSigner(t *testing.T) ssh.Signer {
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

// bearer meniru http.Client dari aplikasi desktop.
type bearer struct{}

func (bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer login-user")
	return http.DefaultTransport.RoundTrip(r)
}

var loggedIn = &http.Client{Transport: bearer{}}

func (j *jentera) access(w http.ResponseWriter, r *http.Request, wrap func(map[string]any) any) {
	var in struct {
		PublicKey string `json:"public_key"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer login-user" {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"message":"Tidak boleh","error":"forbidden"}`)
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.pcKey = in.PublicKey
	_ = json.NewEncoder(w).Encode(map[string]any{"message": "ok", "data": wrap(map[string]any{"jentera_id": j.id, "jentera_name": "Jentera " + j.id,
		"server_id": "server-" + j.id, "login_key": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(j.login.PublicKey())))})})
}

func (j *jentera) register(w http.ResponseWriter, r *http.Request) {
	j.access(w, r, func(a map[string]any) any { return map[string]any{"agent": a, "server": map[string]any{"name": "PC"}} })
}

func (j *jentera) replace(w http.ResponseWriter, r *http.Request) {
	j.access(w, r, func(a map[string]any) any { return a })
}

func (j *jentera) connect(w http.ResponseWriter, r *http.Request) {
	j.mu.Lock()
	j.attempts++
	status, body, code, key, login := j.status, j.body, j.code, j.pcKey, j.login
	j.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
		return
	}
	if r.URL.Query().Get("server_id") != "server-"+j.id {
		j.t.Errorf("server_id salah: %s", r.URL)
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	if code != 0 {
		_ = ws.Close(code, "")
		return
	}
	conn, channels, requests, err := ssh.NewClientConn(websocket.NetConn(context.Background(), ws, websocket.MessageBinary), "pc", &ssh.ClientConfig{
		User: "jentera", Auth: []ssh.AuthMethod{ssh.PublicKeys(login)},
		HostKeyCallback: func(_ string, _ net.Addr, got ssh.PublicKey) error {
			if strings.TrimSpace(string(ssh.MarshalAuthorizedKey(got))) != key {
				return errors.New("host key lain")
			}
			return nil
		},
	})
	if err != nil {
		_ = ws.CloseNow()
		return
	}
	client := ssh.NewClient(conn, channels, requests)
	control, changed := client.HandleChannelOpen(controlChannel), client.HandleChannelOpen(changedChannel)
	go func() {
		for opening := range changed {
			if channel, requests, err := opening.Accept(); err == nil {
				go ssh.DiscardRequests(requests)
				_ = channel.Close()
			}
			j.changed <- struct{}{}
		}
	}()
	go func() {
		for opening := range control {
			var c controlState
			_ = json.Unmarshal(opening.ExtraData(), &c)
			if channel, requests, err := opening.Accept(); err == nil {
				go ssh.DiscardRequests(requests)
				_ = channel.Close()
			}
			j.control <- c
		}
	}()
	j.mu.Lock()
	j.client, j.ws = client, ws
	j.mu.Unlock()
	_ = client.Wait()
}

// reject memutus koneksi sekarang, dan menentukan jawaban untuk koneksi berikutnya.
func (j *jentera) reject(status int, body string, code websocket.StatusCode) {
	j.mu.Lock()
	j.status, j.body, j.code = status, body, code
	ws := j.ws
	j.ws, j.client = nil, nil
	j.mu.Unlock()
	if ws == nil {
		return
	}
	if code != 0 {
		_ = ws.Close(code, "")
	} else {
		_ = ws.CloseNow()
	}
}

func (j *jentera) conn() *ssh.Client {
	j.t.Helper()
	var client *ssh.Client
	eventually(j.t, "PC tersambung", func() bool {
		j.mu.Lock()
		defer j.mu.Unlock()
		client = j.client
		return client != nil
	})
	return client
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("tidak terjadi: %s", what)
		}
	}
}

// screen adalah satu channel terminal dari sisi Jentera.
type screen struct {
	t       *testing.T
	session *ssh.Session
	stdin   io.Writer
	done    chan struct{}
	err     error

	mu   sync.Mutex
	data bytes.Buffer
}

func (s *screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.Write(p)
}

func (s *screen) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.String()
}

func (s *screen) waitFor(text string) {
	s.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(s.text(), text); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			s.t.Fatalf("output tidak berisi %q:\n%q", text, s.text())
		}
	}
}

func (s *screen) send(line string) {
	s.t.Helper()
	if _, err := io.WriteString(s.stdin, line+"\r"); err != nil {
		s.t.Fatal(err)
	}
}

// exit menunggu channel berakhir. -1 berarti tanpa exit code.
func (s *screen) exit() int {
	s.t.Helper()
	select {
	case <-s.done:
	case <-time.After(30 * time.Second):
		s.t.Fatalf("terminal tidak berakhir:\n%q", s.text())
	}
	return sshCode(s.err)
}

func sshCode(err error) int {
	var exit *ssh.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		return exit.ExitStatus()
	}
	return -1
}

func (j *jentera) terminal(name string, params any) *screen {
	j.t.Helper()
	session, err := j.conn().NewSession()
	if err != nil {
		j.t.Fatal(err)
	}
	s := &screen{t: j.t, session: session, done: make(chan struct{})}
	session.Stdout, session.Stderr = s, s
	if s.stdin, err = session.StdinPipe(); err != nil {
		j.t.Fatal(err)
	}
	if err := session.RequestPty("xterm-256color", 30, 100, ssh.TerminalModes{}); err != nil {
		j.t.Fatal(err)
	}
	data, _ := json.Marshal(params)
	if err := session.Start(name + " " + string(data)); err != nil {
		j.t.Fatal(err)
	}
	go func() {
		s.err = session.Wait()
		close(s.done)
	}()
	return s
}

func (j *jentera) open(id string) *screen {
	j.t.Helper()
	return j.terminal("jentera-terminal-open", map[string]any{"id": id, "name": "Uji", "purpose": "Mencoba", "holder": "Budi", "env": map[string]string{"JENTERA_SESSION": id}})
}

func (j *jentera) attach(id string, after int) *screen {
	j.t.Helper()
	return j.terminal("jentera-terminal-attach", map[string]any{"id": id, "after": after})
}

// exec menjalankan command tanpa terminal.
func (j *jentera) exec(name string, params any, stdin string) (stdout, stderr string, code int) {
	j.t.Helper()
	session, err := j.conn().NewSession()
	if err != nil {
		j.t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	var out, errs strings.Builder
	session.Stdin, session.Stdout, session.Stderr = strings.NewReader(stdin), &out, &errs
	if params != nil {
		data, _ := json.Marshal(params)
		name += " " + string(data)
	}
	code = sshCode(session.Run(name))
	return out.String(), errs.String(), code
}

type memory struct {
	mu     sync.Mutex
	values map[string]string
}

func (m *memory) Get(name string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.values[name]; ok {
		return v, nil
	}
	return "", ErrNoSecret
}

func (m *memory) Set(name, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[name] = value
	return nil
}

func (m *memory) Delete(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.values, name)
	return nil
}

func (m *memory) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.values)
}
