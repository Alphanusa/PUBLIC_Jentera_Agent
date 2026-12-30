//go:build !windows

package agent

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// File ini untuk desktop Linux. Di macOS ia hanya bisa dikompilasi: Supported bernilai false.

func isElevated() bool { return os.Geteuid() == 0 }

func home() string {
	dir, _ := os.UserHomeDir()
	return dir
}

func toWire(path string) string   { return path }
func fromWire(path string) string { return path }
func drives() []string            { return nil }

func sameVariable(a, b string) bool { return a == b }

// environment adalah environment untuk proses baru.
func environment(extra map[string]string, pathDir string) []string {
	path := loginPath()
	// Installer Claude Code menaruh programnya di ~/.local/bin, dan tidak semua distro
	// memasukkan folder itu ke PATH.
	for _, dir := range []string{filepath.Join(home(), ".local", "bin"), filepath.Join(home(), "bin"), pathDir} {
		if dir != "" && !strings.Contains(":"+path+":", ":"+dir+":") {
			path += ":" + dir
		}
	}
	env := setenv(os.Environ(), "PATH", path)
	env = setenv(env, "TERM", "xterm-256color")
	env = setenv(env, "COLORTERM", "truecolor")
	for name, value := range extra {
		env = setenv(env, name, value)
	}
	return env
}

func userShell() string { return cmp.Or(os.Getenv("SHELL"), "/bin/sh") }

func shell([]string) []string { return []string{userShell()} }

var login struct {
	sync.Mutex
	path  string
	until time.Time
}

// loginPath adalah PATH dari shell user. Aplikasi yang dibuka dari menu tidak membaca
// .bashrc, padahal nvm dan banyak installer lain menambah PATH di sana. Hasilnya disimpan
// sebentar saja, supaya program yang baru dipasang tetap ditemukan.
func loginPath() string {
	login.Lock()
	defer login.Unlock()
	if time.Now().Before(login.until) {
		return login.path
	}
	path, keep := os.Getenv("PATH"), time.Hour // shell yang tidak menjawab jangan ditunggu terus
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, userShell(), "-ilc", `printf '\n%s\n' "JENTERA_PATH=$PATH"`)
	cmd.Stdout, cmd.WaitDelay = &out, time.Second
	g := newGroup(cmd)
	cmd.Cancel = func() error { return g.kill() }
	_ = cmd.Run()
	_ = g.kill() // misalnya ssh-agent yang dijalankan .bashrc setiap kali dibaca
	for line := range strings.Lines(out.String()) {
		if found, ok := strings.CutPrefix(strings.TrimSpace(line), "JENTERA_PATH="); ok && found != "" {
			path, keep = found, time.Minute
		}
	}
	login.path, login.until = path, time.Now().Add(keep)
	return path
}

func lookPath(name, dir string, env []string) (string, error) {
	folders := filepath.SplitList(getenv(env, "PATH"))
	if strings.Contains(name, "/") {
		folders = []string{dir}
		if filepath.IsAbs(name) {
			folders = []string{"/"}
		}
	}
	for _, folder := range folders {
		if path := filepath.Join(folder, name); filepath.IsAbs(path) {
			if info, err := os.Stat(path); err == nil && !info.IsDir() && unix.Access(path, unix.X_OK) == nil {
				return path, nil
			}
		}
	}
	return "", fmt.Errorf("program tidak ditemukan: %s", name)
}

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

// exitCode mengikuti sh untuk proses yang dihentikan sinyal.
func exitCode(state *os.ProcessState) int {
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return state.ExitCode()
}

// group adalah sebuah proses dan semua turunannya. Turunannya dikenali dari sesi proses dan
// dari tanda di environment, karena proses seperti dev server sering memisahkan diri dengan
// setsid.
type group struct {
	cmd    *exec.Cmd
	mark   string
	closed atomic.Bool
}

// newGroup menyiapkan cmd yang belum dijalankan.
func newGroup(cmd *exec.Cmd) *group {
	g := &group{cmd: cmd, mark: "JENTERA_GROUP=" + newID()}
	cmd.Env = append(cmd.Environ(), g.mark)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return g
}

func startGroup(cmd *exec.Cmd, _ command) (*group, error) {
	g := newGroup(cmd)
	return g, cmd.Start()
}

// close melepas grup tanpa menghentikan proses yang masih ada. Setelah ini nomor prosesnya
// bisa dipakai program lain, jadi kill tidak boleh berbuat apa-apa lagi.
func (g *group) close() { g.closed.Store(true) }

// kill menghentikan semua anggota yang boleh dihentikan akun ini. Program yang sudah
// disetujui berjalan sebagai root tidak termasuk.
func (g *group) kill() error {
	if g.closed.Load() {
		return nil
	}
	for deadline := time.Now().Add(killTimeout); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		left := false
		for _, pid := range g.members() {
			left = syscall.Kill(pid, syscall.SIGKILL) == nil || left
		}
		if !left {
			return nil
		}
	}
	return errors.New("proses belum berhenti")
}

func (g *group) members() (pids []int) {
	folders, _ := filepath.Glob("/proc/[0-9]*")
	for _, folder := range folders {
		pid, _ := strconv.Atoi(filepath.Base(folder))
		stat, err := os.ReadFile(folder + "/stat")
		if err != nil {
			continue
		}
		// Nama program ada di dalam kurung dan bisa berisi spasi. Setelahnya: status, induk,
		// grup, sesi.
		fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
		if len(fields) < 4 || fields[0] == "Z" || fields[0] == "X" {
			continue
		}
		env, _ := os.ReadFile(folder + "/environ")
		if fields[3] == strconv.Itoa(g.cmd.Process.Pid) || bytes.Contains(env, []byte(g.mark)) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// FindRisks memeriksa komputer ini tanpa menampilkan apa pun dan tanpa meminta password.
func FindRisks(ctx context.Context) Risks {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	sudo := exec.CommandContext(ctx, "sudo", "-n", "true")
	sudo.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return Risks{Admin: sudo.Run() == nil, Docker: unix.Access("/var/run/docker.sock", unix.W_OK) == nil}
}
