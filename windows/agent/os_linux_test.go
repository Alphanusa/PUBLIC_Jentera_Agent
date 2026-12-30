package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

// script menulis program sh ke dir.
func script(t *testing.T, dir, name, text string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+text), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func freshLogin(t *testing.T) {
	forget := func() { login.Lock(); login.until = time.Time{}; login.Unlock() }
	forget()
	t.Cleanup(forget)
}

// Dev server dan daemon sering memisahkan diri dari sesi terminalnya.
func TestStopDetached(t *testing.T) {
	j := newJentera(t, "a")
	p := linked(t, j)
	s := j.open("satu")
	s.send(`setsid -f sleep 601; sleep 602 & echo "siap=$(( $(pgrep -fc 'sleep 60[12]') + 0 ))"`)
	s.waitFor("siap=2")
	if err := p.Stop("satu"); err != nil {
		t.Fatal(err)
	}
	if out, _, code := j.exec("jentera-run", map[string]any{"argv": []string{"pgrep", "-f", "^sleep 60[12]"}}, ""); code != 1 {
		t.Error("proses masih hidup:", out)
	}
}

// Seperti aplikasi terminal biasa, proses yang ditinggal setelah "exit" tetap berjalan, dan
// tidak menahan terminalnya.
func TestExitWithBackground(t *testing.T) {
	j := newJentera(t, "a")
	linked(t, j)
	s := j.open("satu")
	s.send(`sleep 603 & echo "anak=$!"; exit`)
	done := make(chan int, 1)
	go func() { done <- s.exit() }()
	select {
	case code := <-done:
		if code != 0 {
			t.Error("exit code:", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("terminal tidak berakhir")
	}
	if _, _, code := j.exec("jentera-run", map[string]any{"argv": []string{"pkill", "-f", "^sleep 603"}}, ""); code != 0 {
		t.Error("proses yang ditinggal ikut mati")
	}
}

func TestSignalled(t *testing.T) {
	j := newJentera(t, "a")
	linked(t, j)
	if _, _, code := j.exec("jentera-run", map[string]any{"script": "kill -TERM $$"}, ""); code != 143 {
		t.Error("exit code:", code)
	}
}

// Aplikasi yang dibuka dari menu tidak membaca .bashrc, tempat nvm menambah PATH.
func TestLoginPath(t *testing.T) {
	dir := t.TempDir()
	script(t, dir, "codex", "")
	t.Setenv("HOME", dir)
	t.Setenv("SHELL", "/bin/bash")
	freshLogin(t)
	if err := os.WriteFile(filepath.Join(dir, ".bash_profile"), []byte("echo halo\nPATH=$PATH:"+dir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if path, err := lookPath("codex", "", environment(nil, "")); err != nil || path != filepath.Join(dir, "codex") {
		t.Error(path, err)
	}

	// Shell yang macet tidak boleh menahan apa pun terlalu lama.
	t.Setenv("SHELL", script(t, dir, "macet", "sleep 604"))
	freshLogin(t)
	start := time.Now()
	if got := loginPath(); got != os.Getenv("PATH") || time.Since(start) > 8*time.Second {
		t.Errorf("%q setelah %s", got, time.Since(start))
	}
	start = time.Now()
	if loginPath(); time.Since(start) > time.Second {
		t.Error("shell yang macet ditunggu lagi")
	}
}

func TestRisks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if FindRisks(t.Context()).Admin {
		t.Error("tanpa sudo dianggap berisiko")
	}
	script(t, dir, "sudo", `[ "$1 $2" = "-n true" ]`)
	if !FindRisks(t.Context()).Admin {
		t.Error("sudo tanpa password tidak ditemukan")
	}
	script(t, dir, "sudo", "echo 'sudo: a password is required' >&2; exit 1")
	if FindRisks(t.Context()).Admin {
		t.Error("sudo dengan password dianggap berisiko")
	}
}

// Backend mempertahankan mode file yang ia gantikan.
func TestChmod(t *testing.T) {
	j := newJentera(t, "a")
	linked(t, j)
	client, err := sftp.NewClient(j.conn())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	path := script(t, t.TempDir(), "jalan.sh", "")
	when := time.Unix(1700000000, 0)
	if err := errors.Join(client.Chmod(path, 0o640), client.Chtimes(path, when, when), client.Truncate(path, 2)); err != nil {
		t.Fatal(err)
	}
	info, err := client.Stat(path)
	if err != nil || info.Mode() != 0o640 || info.Size() != 2 {
		t.Error(info, err)
	}
	if err := client.Chmod(filepath.Dir(path)+"/tidak-ada", 0o600); !errors.Is(err, os.ErrNotExist) {
		t.Error("chmod file yang tidak ada:", err)
	}
	if list, err := client.ReadDir("/"); err != nil || !strings.Contains(names(list), " usr ") {
		t.Error("akar:", names(list), err)
	}
}

func names(list []os.FileInfo) string {
	text := " "
	for _, info := range list {
		text += info.Name() + " "
	}
	return text
}
