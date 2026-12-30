//go:build !windows

package agent

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/creack/pty"
)

// File ini hanya untuk pengujian: di luar Windows, package ini tidak dipakai sungguhan.

func isElevated() bool { return false }

func home() string {
	dir, _ := os.UserHomeDir()
	return dir
}

func toWire(path string) string   { return path }
func fromWire(path string) string { return path }
func drives() []string            { return nil }

func environment(extra map[string]string, pathDir string) []string {
	env := os.Environ()
	if pathDir != "" {
		env = append(env, "PATH="+os.Getenv("PATH")+":"+pathDir)
	}
	for name, value := range extra {
		env = append(env, name+"="+value)
	}
	return env
}

func lookPath(name, dir string, _ []string) (string, error) {
	if strings.Contains(name, "/") && !filepath.IsAbs(name) {
		name = filepath.Join(dir, name)
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("program tidak ditemukan: %s", name)
	}
	return path, nil
}

func shell([]string) []string { return []string{"/bin/sh"} }

func scriptArgv(script string) ([]string, func(), error) {
	return []string{"/bin/sh", "-c", script}, func() {}, nil
}

type command struct {
	path string
	args []string
}

func commandLine(argv []string, dir string, env []string) (command, error) {
	path, err := lookPath(argv[0], dir, env)
	return command{path, argv}, err
}

type group struct{ pid int }

// kill menghentikan semua proses di sesi itu, termasuk job yang dipindah shell ke grup lain.
func (g group) kill() error {
	err := exec.Command("pkill", "-KILL", "-s", strconv.Itoa(g.pid)).Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil // tidak ada proses yang tersisa
	}
	return err
}

func (g group) close() {}

func startGroup(cmd *exec.Cmd, _ command) (group, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return group{}, err
	}
	return group{cmd.Process.Pid}, nil
}

type unixPTY struct {
	*os.File
	group
}

func startPTY(line command, dir string, env []string, z size) (ptyFile, error) {
	cmd := &exec.Cmd{Path: line.path, Args: line.args, Dir: dir, Env: env}
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(z.cols), Rows: uint16(z.rows)})
	if err != nil {
		return nil, err
	}
	p := &unixPTY{f, group{cmd.Process.Pid}}
	go func() {
		_ = cmd.Wait()
		_ = p.kill()
		time.Sleep(100 * time.Millisecond) // output terakhir
		_ = f.Close()
	}()
	return p, nil
}

func (p *unixPTY) Resize(z size) error {
	return pty.Setsize(p.File, &pty.Winsize{Cols: uint16(z.cols), Rows: uint16(z.rows)})
}
func (p *unixPTY) Kill() error { return p.kill() }
func (p *unixPTY) Close()      { _ = p.File.Close() }
