//go:build !windows

package agent

import (
	"os"
	"os/exec"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

type unixPTY struct {
	*os.File
	group *group
}

func startPTY(line command, dir string, env []string, z size) (ptyFile, error) {
	cmd := &exec.Cmd{Path: line.path, Args: line.args, Dir: dir, Env: env}
	p := &unixPTY{group: newGroup(cmd)}
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(z.cols), Rows: uint16(z.rows)})
	if err != nil {
		return nil, err
	}
	// Package pty meninggalkan f dalam mode blocking. Di mode itu, Close dan deadline tidak
	// bisa menghentikan Read selama masih ada proses latar belakang yang memegang terminal.
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err == nil {
		err = unix.SetNonblock(fd, true)
	}
	_ = f.Close()
	if err != nil {
		go func() { _ = cmd.Wait() }()
		_ = p.group.kill()
		return nil, err
	}
	p.File = os.NewFile(uintptr(fd), "pty")
	go func() {
		_ = cmd.Wait()
		p.finish()
	}()
	return p, nil
}

// finish mengakhiri Read. Read berakhir sendiri setelah output terakhir, kecuali kalau masih
// ada proses yang memegang terminal.
func (p *unixPTY) finish() { _ = p.SetReadDeadline(time.Now().Add(300 * time.Millisecond)) }

func (p *unixPTY) Resize(z size) error {
	conn, err := p.SyscallConn()
	if err != nil {
		return err
	}
	failed := conn.Control(func(fd uintptr) {
		err = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Col: uint16(z.cols), Row: uint16(z.rows)})
	})
	if failed != nil {
		return nil // terminalnya baru saja berakhir
	}
	return err
}

// Kill tidak bisa menghentikan command yang berjalan sebagai root lewat sudo. Command itu
// menerima SIGHUP dari sistem saat terminalnya ditutup.
func (p *unixPTY) Kill() error {
	defer p.finish()
	return p.group.kill()
}

func (p *unixPTY) Close() {
	p.group.close()
	_ = p.File.Close()
}
