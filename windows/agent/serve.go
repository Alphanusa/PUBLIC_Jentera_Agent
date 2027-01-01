package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// Exit code untuk command dari Jentera, sesuai docs/agent-windows.md di repo backend.
const (
	exitFailed      = 1
	exitUsage       = 64
	exitNoDirectory = 66
	exitNoTerminal  = 69
	exitStopped     = 70 // dihentikan orang di PC
	exitUnknown     = 127
	exitLost        = -1 // tutup channel tanpa exit code: output terbuang, Jentera harus attach lagi
)

const (
	controlChannel = "jentera-control@jentera"
	changedChannel = "jentera-changed@jentera"
)

type size struct{ cols, rows int }

func (s size) valid() bool { return s.cols > 0 && s.cols <= 1000 && s.rows > 0 && s.rows <= 1000 }

// serve melayani satu koneksi sampai putus.
func (a *Agent) serve(ctx context.Context, l *link, conn *ssh.ServerConn, channels <-chan ssh.NewChannel, requests <-chan *ssh.Request) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var global sync.WaitGroup
	global.Go(func() { a.globals(l, conn, requests) })
	go a.announce(ctx, l, conn)
	var sessions sync.WaitGroup
	for opening := range channels {
		if opening.ChannelType() != "session" {
			_ = opening.Reject(ssh.UnknownChannelType, "tidak didukung")
			continue
		}
		channel, requests, err := opening.Accept()
		if err != nil {
			continue
		}
		s := &session{a: a, link: l, ch: channel, out: channel, errs: channel.Stderr(), sizes: make(chan size, 1)}
		sessions.Go(func() { s.serve(ctx, requests) })
	}
	cancel()
	sessions.Wait()
	global.Wait() // socket lama harus tertutup sebelum koneksi berikutnya membuka yang baru
}

// controlState adalah kabar ke Jentera tentang kendali dari PC.
type controlState struct {
	ID    string `json:"id"`
	Local bool   `json:"local"`
	Cols  int    `json:"cols"`
	Rows  int    `json:"rows"`
}

// tell mengabarkan sesuatu lewat channel yang langsung ditutup. Hasilnya false kalau
// koneksinya putus. Jentera versi lama menolak channel yang belum dikenalnya.
func tell(conn *ssh.ServerConn, name string, data []byte) bool {
	channel, requests, err := conn.OpenChannel(name, data)
	var refused *ssh.OpenChannelError
	if err == nil {
		go ssh.DiscardRequests(requests)
		_ = channel.Close()
	}
	return err == nil || errors.As(err, &refused)
}

// announce mengabarkan perubahan di PC: kendali yang diambil atau dilepas orang di sana,
// ukuran selama ia memegangnya, dan tellChanged. Satu goroutine untuk tiap koneksi, supaya
// urutannya terjaga.
func (a *Agent) announce(ctx context.Context, l *link, conn *ssh.ServerConn) {
	told := map[string]controlState{}
	for {
		a.mu.Lock()
		terminals := a.list(l.saved.ID)
		a.mu.Unlock()
		for _, t := range terminals {
			v := t.view()
			now, before := controlState{t.id, v.Local, v.Cols, v.Rows}, told[t.id]
			if !v.Running || now == before || !now.Local && !before.Local {
				continue
			}
			data, err := json.Marshal(now)
			if err != nil {
				continue
			}
			if !tell(conn, controlChannel, data) {
				return
			}
			told[t.id] = now
		}
		select {
		case <-ctx.Done():
			return
		case <-l.sync:
		case <-l.reread:
			if !tell(conn, changedChannel, nil) {
				return
			}
		}
	}
}

// session adalah satu channel "session" dari Jentera.
type session struct {
	a     *Agent
	link  *link
	ch    ssh.Channel
	out   io.Writer
	errs  io.Writer
	size  size
	sizes chan size // window-change terakhir yang belum dipakai
}

func (s *session) serve(ctx context.Context, requests <-chan *ssh.Request) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // Jentera menutup channel
	started := false
	start := func(f func() int) {
		started = true
		go func() {
			code := f()
			if code != exitLost {
				_, _ = s.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{uint32(code)}))
			}
			_ = s.ch.Close()
		}()
	}
	for r := range requests {
		ok := false
		switch r.Type {
		case "pty-req":
			var p struct {
				Term                      string
				Cols, Rows, Width, Height uint32
				Modes                     string
			}
			if !started && ssh.Unmarshal(r.Payload, &p) == nil {
				s.size = size{int(p.Cols), int(p.Rows)}
				ok = s.size.valid()
			}
		case "window-change":
			var p struct{ Cols, Rows, Width, Height uint32 }
			if ssh.Unmarshal(r.Payload, &p) == nil {
				if z := (size{int(p.Cols), int(p.Rows)}); z.valid() {
					ok = true
					select { // hanya ukuran terakhir yang penting
					case <-s.sizes:
					default:
					}
					s.sizes <- z
				}
			}
		case "exec":
			var p struct{ Command string }
			if !started && ssh.Unmarshal(r.Payload, &p) == nil {
				ok = true
				start(func() int { return s.exec(ctx, p.Command) })
			}
		case "subsystem":
			var p struct{ Name string }
			if !started && ssh.Unmarshal(r.Payload, &p) == nil && p.Name == "sftp" {
				ok = true
				start(s.sftp)
			}
		}
		if r.WantReply {
			_ = r.Reply(ok, nil)
		}
	}
}

func (s *session) sftp() int {
	server := newFileServer(s.ch)
	defer func() { _ = server.Close() }()
	if err := server.Serve(); err != nil && !errors.Is(err, io.EOF) {
		return exitFailed
	}
	return 0
}

func (s *session) fail(code int, format string, args ...any) int {
	_, _ = fmt.Fprintf(s.errs, format+"\n", args...)
	return code
}

func (s *session) exec(ctx context.Context, line string) int {
	name, params, _ := strings.Cut(line, " ")
	if params == "" {
		params = "{}"
	}
	commands := map[string]func(context.Context, []byte) int{
		"jentera-info":             s.info,
		"jentera-ai-profiles":      s.profiles,
		"jentera-run":              s.run,
		"jentera-terminal-open":    s.open,
		"jentera-terminal-attach":  s.attach,
		"jentera-terminal-list":    s.list,
		"jentera-terminal-control": s.control,
		"jentera-terminal-kill":    s.kill,
	}
	command := commands[name]
	if command == nil {
		return s.fail(exitUnknown, "command tidak dikenal: %s", name)
	}
	return command(ctx, []byte(params))
}

func (s *session) parse(params []byte, v any) bool {
	if err := json.Unmarshal(params, v); err != nil {
		s.fail(exitUsage, "JSON tidak valid: %v", err)
		return false
	}
	return true
}

func (s *session) reply(v any) int {
	if err := json.NewEncoder(s.out).Encode(v); err != nil {
		return exitFailed
	}
	return 0
}

func (s *session) info(context.Context, []byte) int {
	computer, account := whoami()
	env := environment(nil, "")
	tools := map[string]*string{}
	for _, name := range []string{"codex", "claude", "git"} {
		tools[name] = nil
		if path, err := lookPath(name, "", env); err == nil {
			tools[name] = &path
		}
	}
	return s.reply(map[string]any{"agent_version": s.a.o.Version, "hostname": computer, "username": account,
		"home": toWire(home()), "project_folder": toWire(s.a.ProjectFolder()), "clock": time.Now().Unix(), "boot_id": s.a.bootID, "tools": tools})
}

// directory memeriksa folder dari Jentera; kosong berarti home.
func (s *session) directory(wire string) (string, bool) {
	dir := home()
	if wire != "" {
		dir = fromWire(wire)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		s.fail(exitNoDirectory, "folder tidak ada: %s", dir)
		return "", false
	}
	return dir, true
}

func (s *session) open(ctx context.Context, params []byte) int {
	var p struct {
		ID      string            `json:"id"`
		Cwd     string            `json:"cwd"`
		Command []string          `json:"command"`
		Env     map[string]string `json:"env"`
		Name    string            `json:"name"`
		Purpose string            `json:"purpose"`
		Holder  string            `json:"holder"`
	}
	if !s.parse(params, &p) {
		return exitUsage
	}
	if p.ID == "" || !s.size.valid() {
		return s.fail(exitUsage, "id dan pty-req wajib ada")
	}
	dir, ok := s.directory(p.Cwd)
	if !ok {
		return exitNoDirectory
	}
	env := environment(p.Env, s.a.o.HelperDir)
	if len(p.Command) == 0 {
		p.Command = shell(env)
	}
	line, err := commandLine(p.Command, dir, env)
	if err != nil {
		return s.fail(exitUnknown, "%v", err)
	}
	t := &terminal{id: p.ID, link: s.link.saved.ID, name: p.Name, purpose: p.Purpose, dir: dir, holder: p.Holder,
		size: s.size, started: time.Now(), changed: make(chan struct{}), done: make(chan struct{}), notify: s.a.notify}
	if err := s.a.add(ctx, t, line, env); err != nil {
		return s.fail(exitFailed, "%v", err)
	}
	return s.stream(ctx, t, 0)
}

func (s *session) attach(ctx context.Context, params []byte) int {
	var p struct {
		ID    string `json:"id"`
		After uint64 `json:"after"`
	}
	if !s.parse(params, &p) {
		return exitUsage
	}
	if !s.size.valid() {
		return s.fail(exitUsage, "pty-req wajib ada")
	}
	t := s.a.terminal(s.link.saved.ID, p.ID)
	if t == nil {
		return s.fail(exitNoTerminal, "terminal tidak ada")
	}
	_ = t.resize(s.size, false)
	return s.stream(ctx, t, p.After)
}

// stream meneruskan terminal ke Jentera sampai terminalnya berakhir atau channel ditutup.
func (s *session) stream(ctx context.Context, t *terminal, after uint64) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		for {
			select {
			case z := <-s.sizes:
				_ = t.resize(z, false)
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		p := make([]byte, 32<<10)
		for {
			n, err := s.ch.Read(p)
			if n > 0 {
				// Saat orang di PC memegang kendali, ketikan dari Jentera dibuang.
				_ = t.write(p[:n], false)
			}
			if err != nil {
				return
			}
		}
	}()
	first := true
	for {
		o, err := t.output(ctx, after)
		if err != nil {
			return exitLost
		}
		if o.Offset != after && !first {
			return exitLost
		}
		first = false
		if len(o.Data) > 0 {
			if _, err := s.out.Write(o.Data); err != nil {
				return exitLost
			}
		}
		after = o.Offset + uint64(len(o.Data))
		if o.Ended && after == o.End {
			if t.stoppedHere() {
				return exitStopped
			}
			return 0
		}
	}
}

func (s *session) list(context.Context, []byte) int {
	type item struct {
		ID     string `json:"id"`
		Title  string `json:"title"`
		Cwd    string `json:"cwd"`
		Cols   int    `json:"cols"`
		Rows   int    `json:"rows"`
		Start  uint64 `json:"start"`
		End    uint64 `json:"end"`
		Origin string `json:"origin"`
		Local  bool   `json:"local"`
	}
	s.a.mu.Lock()
	terminals := s.a.list(s.link.saved.ID)
	s.a.mu.Unlock()
	items := []item{}
	for _, t := range terminals {
		if v := t.view(); v.Running {
			start, end := t.bounds()
			items = append(items, item{v.ID, v.Name, toWire(v.Directory), v.Cols, v.Rows, start, end, "jentera", v.Local})
		}
	}
	slices.SortFunc(items, func(x, y item) int { return strings.Compare(x.ID, y.ID) })
	return s.reply(items)
}

func (s *session) control(_ context.Context, params []byte) int {
	var p struct {
		ID     string `json:"id"`
		Holder string `json:"holder"`
	}
	if !s.parse(params, &p) {
		return exitUsage
	}
	t := s.a.terminal(s.link.saved.ID, p.ID)
	if t == nil || !t.setControl(false, p.Holder) {
		return s.fail(exitNoTerminal, "terminal tidak ada")
	}
	return 0
}

func (s *session) kill(_ context.Context, params []byte) int {
	var p struct {
		ID string `json:"id"`
	}
	if !s.parse(params, &p) {
		return exitUsage
	}
	t := s.a.terminal(s.link.saved.ID, p.ID)
	if t == nil || !t.view().Running {
		return s.fail(exitNoTerminal, "terminal tidak ada")
	}
	if err := t.kill(false); err != nil {
		return s.fail(exitFailed, "%v", err)
	}
	return 0
}
