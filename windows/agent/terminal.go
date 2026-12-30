package agent

import (
	"context"
	"errors"
	"sync"
	"time"
)

const (
	// keepEnded adalah lama terminal yang sudah berakhir disimpan, supaya Jentera yang
	// sempat terputus masih bisa mengambil sisa outputnya.
	keepEnded = time.Hour
	maxEnded  = 20

	outputChunk = 32 << 10
	killTimeout = 10 * time.Second
)

// ptyFile adalah terminal semu milik sistem operasi beserta prosesnya.
type ptyFile interface {
	// Read berakhir dengan error setelah proses utama selesai dan output terakhir terbaca.
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Resize(size) error
	// Kill menghentikan proses utama dan semua turunannya, dan kembali setelah
	// semuanya benar-benar berhenti.
	Kill() error
	Close()
}

// terminal adalah satu terminal yang dibuka Jentera. Ia tetap hidup saat koneksi putus.
type terminal struct {
	id, link, name, purpose, dir string
	started                      time.Time
	pty                          ptyFile
	done                         chan struct{} // ditutup setelah berakhir
	notify                       func()        // isi view berubah

	writing sync.Mutex // satu penulis, dan pergantian kendali menunggu ketikan yang sedang ditulis

	mu      sync.Mutex
	out     buffer
	changed chan struct{} // ditutup lalu diganti setiap ada output, dan saat berakhir
	size    size
	local   bool
	holder  string
	ended   time.Time
	stopped bool // oleh orang di PC
}

// add menjalankan terminal baru.
func (a *Agent) add(ctx context.Context, t *terminal, line command, env []string) error {
	// Dijalankan di luar a.mu, karena antivirus bisa menahan proses baru cukup lama.
	var err error
	if t.pty, err = startPTY(line, t.dir, env, t.size); err != nil {
		return err
	}
	a.mu.Lock()
	switch {
	case ctx.Err() != nil || a.ctx.Err() != nil: // PC baru saja dicabut atau dimatikan
		err = context.Canceled
	case a.terminals[t.id] != nil:
		err = errors.New("terminal dengan id itu sudah ada")
	default:
		a.terminals[t.id] = t
		a.wg.Go(func() {
			t.run()
			a.keepSome()
			time.AfterFunc(keepEnded, func() { a.forget(t) })
		})
		a.changed()
	}
	a.mu.Unlock()
	if err != nil {
		go t.run()
		_ = t.kill(false)
	}
	return err
}

func (a *Agent) forget(t *terminal) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.terminals[t.id] == t {
		delete(a.terminals, t.id)
		a.changed()
	}
}

// keepSome membuang terminal berakhir yang paling lama kalau sudah terlalu banyak.
func (a *Agent) keepSome() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for {
		var oldest *terminal
		var when time.Time
		n := 0
		for _, t := range a.terminals {
			if ended := t.view().EndedAt; !ended.IsZero() {
				n++
				if oldest == nil || ended.Before(when) {
					oldest, when = t, ended
				}
			}
		}
		if n <= maxEnded {
			break
		}
		delete(a.terminals, oldest.id)
	}
	a.changed()
}

// terminal mencari terminal milik satu Jentera. Jentera lain tidak bisa melihatnya.
func (a *Agent) terminal(link, id string) *terminal {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t := a.terminals[id]; t != nil && (link == "" || t.link == link) {
		return t
	}
	return nil
}

// list mengembalikan terminal milik satu Jentera, atau semuanya. Butuh a.mu.
func (a *Agent) list(link string) []*terminal {
	var found []*terminal
	for _, t := range a.terminals {
		if link == "" || t.link == link {
			found = append(found, t)
		}
	}
	return found
}

// stopLink menghentikan semua terminal milik satu Jentera, atau semuanya, lalu menunggu.
func (a *Agent) stopLink(link string) {
	a.mu.Lock()
	terminals := a.list(link)
	a.mu.Unlock()
	var wg sync.WaitGroup
	for _, t := range terminals {
		if t.view().Running {
			wg.Go(func() {
				if err := t.kill(true); err != nil {
					a.o.Logger.Error("Menghentikan terminal gagal", "session", t.id, "error", err)
				}
			})
		}
	}
	wg.Wait()
}

func (t *terminal) run() {
	p := make([]byte, 32<<10)
	for {
		n, err := t.pty.Read(p)
		if n > 0 {
			t.mu.Lock()
			t.out.write(p[:n])
			t.signal()
			t.mu.Unlock()
		}
		if err != nil {
			break
		}
	}
	t.pty.Close()
	t.mu.Lock()
	t.ended, t.local, t.holder = time.Now(), false, ""
	t.signal()
	t.mu.Unlock()
	close(t.done)
}

// signal butuh t.mu.
func (t *terminal) signal() {
	close(t.changed)
	t.changed = make(chan struct{})
}

func (t *terminal) view() Session {
	t.mu.Lock()
	defer t.mu.Unlock()
	return Session{ID: t.id, LinkID: t.link, Name: t.name, Purpose: t.purpose, Directory: t.dir, Running: t.ended.IsZero(),
		Local: t.local, Holder: t.holder, StartedAt: t.started, EndedAt: t.ended, Cols: t.size.cols, Rows: t.size.rows}
}

func (t *terminal) bounds() (start, end uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.out.start, t.out.end()
}

func (t *terminal) stoppedHere() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stopped
}

// Output adalah potongan output terminal.
type Output struct {
	Data   []byte
	Offset uint64 // posisi Data[0]. Berbeda dari yang diminta kalau output lama sudah terbuang; kosongkan layar dulu
	End    uint64 // akhir output saat ini. Output sebelum End adalah putaran ulang
	Ended  bool   // terminal sudah berakhir. Selesai kalau Offset+len(Data) sama dengan End
}

// output menunggu sampai ada output setelah after, atau terminalnya berakhir.
func (t *terminal) output(ctx context.Context, after uint64) (Output, error) {
	for {
		t.mu.Lock()
		data, offset := t.out.read(after, outputChunk)
		o := Output{Data: data, Offset: offset, End: t.out.end(), Ended: !t.ended.IsZero()}
		changed := t.changed
		t.mu.Unlock()
		if len(data) > 0 || o.Ended {
			return o, nil
		}
		select {
		case <-ctx.Done():
			return Output{}, ctx.Err()
		case <-changed:
		}
	}
}

// write mengetik p, kalau pihak itu sedang memegang kendali.
func (t *terminal) write(p []byte, local bool) error {
	t.writing.Lock()
	defer t.writing.Unlock()
	t.mu.Lock()
	ended, mine := !t.ended.IsZero(), t.local == local
	t.mu.Unlock()
	switch {
	case ended:
		return ErrEnded
	case !mine:
		return ErrNotInControl
	}
	_, err := t.pty.Write(p)
	return err
}

func (t *terminal) resize(z size, local bool) error {
	t.mu.Lock()
	if !t.ended.IsZero() || t.local != local || t.size == z {
		err := error(nil)
		if !t.ended.IsZero() {
			err = ErrEnded
		} else if t.local != local {
			err = ErrNotInControl
		}
		t.mu.Unlock()
		return err
	}
	t.size = z
	err := t.pty.Resize(z)
	t.mu.Unlock()
	t.notify()
	return err
}

// setControl memindahkan kendali, dan melaporkan apakah terminalnya masih berjalan.
func (t *terminal) setControl(local bool, holder string) bool {
	t.mu.Lock()
	running := t.ended.IsZero()
	if running {
		t.local, t.holder = local, holder
	}
	t.mu.Unlock()
	t.notify()
	return running
}

// kill menghentikan terminal dan menunggu sampai benar-benar berhenti.
func (t *terminal) kill(here bool) error {
	t.mu.Lock()
	if t.ended.IsZero() && here {
		t.stopped = true
	}
	t.mu.Unlock()
	if err := t.pty.Kill(); err != nil {
		return err
	}
	select {
	case <-t.done:
		return nil
	case <-time.After(killTimeout):
		return errors.New("terminal belum berhenti")
	}
}

func (a *Agent) find(sessionID string) (*terminal, error) {
	if t := a.terminal("", sessionID); t != nil {
		return t, nil
	}
	return nil, ErrNotFound
}

// Output menunggu output setelah offset after. Panggil berulang dengan
// after = Offset+len(Data) sampai Ended dan semuanya terbaca.
func (a *Agent) Output(ctx context.Context, sessionID string, after uint64) (Output, error) {
	t, err := a.find(sessionID)
	if err != nil {
		return Output{}, err
	}
	return t.output(ctx, after)
}

// Input mengetik ke terminal. Butuh TakeOver lebih dulu.
func (a *Agent) Input(sessionID string, p []byte) error {
	t, err := a.find(sessionID)
	if err != nil {
		return err
	}
	return t.write(p, true)
}

// Resize mengubah ukuran terminal. Butuh TakeOver lebih dulu.
func (a *Agent) Resize(sessionID string, cols, rows int) error {
	t, err := a.find(sessionID)
	if err != nil {
		return err
	}
	z := size{cols, rows}
	if !z.valid() {
		return errors.New("ukuran terminal tidak valid")
	}
	return t.resize(z, true)
}

// TakeOver memindahkan kendali ke orang di PC ini. Ketikan dari Jentera dibuang sampai
// Release, atau sampai orang di Jentera mengambilnya lagi.
func (a *Agent) TakeOver(sessionID string) error { return a.setControl(sessionID, true) }

func (a *Agent) Release(sessionID string) error { return a.setControl(sessionID, false) }

func (a *Agent) setControl(sessionID string, local bool) error {
	t, err := a.find(sessionID)
	if err != nil {
		return err
	}
	if !t.setControl(local, "") {
		return ErrEnded
	}
	return nil
}

// Stop menghentikan satu sesi beserta semua proses di dalamnya.
func (a *Agent) Stop(sessionID string) error {
	t, err := a.find(sessionID)
	if err != nil {
		return err
	}
	return t.kill(true)
}

// StopAll menghentikan semua sesi, lalu menunggu sampai semuanya berhenti.
func (a *Agent) StopAll() { a.stopLink("") }
