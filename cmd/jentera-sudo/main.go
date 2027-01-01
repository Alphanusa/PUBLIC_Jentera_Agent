// jentera-sudo menjalankan satu command sebagai root setelah user menyetujuinya
// di Jentera.
//
//	jentera-sudo [-t] [-r alasan] command [argumen...]
//
// -t memberi command terminal pemanggil, untuk program yang bertanya atau meminta
// password. Jentera memperingatkannya di layar izin. docker dan podman dengan -it
// memakainya otomatis.
//
// JENTERA_ID di environment memilih Jentera yang dimintai izin, dan wajib ada kalau
// server dipakai beberapa Jentera. JENTERA_SESSION ikut dikirim sebagai asal sesi.
//
// Program ini dipanggil user biasa, lalu memanggil dirinya sendiri lewat sudo.
// Tanpa -t, bagian user memegang ujung pipe yang menjadi stdin bagian root. Kalau
// bagian user berhenti karena apa pun, pipe tertutup dan bagian root membatalkan
// command. Sinyal tidak cukup: sudo lama mengabaikan sinyal dari grup prosesnya
// sendiri, dan SIGKILL tidak bisa diteruskan.
//
// Dengan -t, sudo menggantikan bagian user, lalu command menggantikan bagian root.
// Jadi Ctrl+C dan terminal yang ditutup sampai ke command seperti pada sudo biasa.
//
// Semua yang berasal dari pemanggil (argumen, environment, stdin, folder kerja,
// socket) dianggap tidak dipercaya.
package main

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/alphanusa/public_jentera_agent/izin"
)

const (
	self       = "/usr/local/bin/jentera-sudo"
	sudo       = "/usr/bin/sudo"
	configDir  = "/etc/jentera"
	searchPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	maxRequest = 64 << 10
	maxReply   = 4 << 10
	exitDenied = 77 // EX_NOPERM
)

// Diisi saat build. timeout sengaja tidak bisa diatur pemanggil.
var (
	version = "dev"
	timeout = "10m"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println(version)
		return
	}
	if os.Geteuid() != 0 {
		// sudo membuang environment, jadi nilainya dikirim sebagai argumen.
		args := append([]string{"-j", os.Getenv("JENTERA_ID"), "-s", os.Getenv("JENTERA_SESSION")}, os.Args[1:]...)
		if _, _, _, terminal, argv := parseArgs(args); terminal || asksTerminal(argv) && isTerminal(os.Stdin) {
			err := syscall.Exec(sudo, append([]string{sudo, "-n", self, "-t"}, args...), os.Environ())
			fail(1, "sudo tidak bisa dijalankan: %v", err)
		}
		os.Exit(runViaSudo(args))
	}
	jentera, session, reason, terminal, argv := parseArgs(os.Args[1:])
	if len(argv) == 0 {
		fail(2, "pemakaian: jentera-sudo [-t] [-r alasan] command [argumen...]")
	}
	if terminal && !isTerminal(os.Stdin) {
		fail(2, "-t hanya bisa dipakai di terminal")
	}
	var command cancellable
	go command.watch(terminal)

	if !validID.MatchString(session) {
		fail(2, "JENTERA_SESSION tidak valid")
	}
	jentera, err := pickJentera(jentera)
	if err != nil {
		fail(2, "%v", err)
	}
	keyFile, serverFile := filepath.Join(configDir, jentera, "izin.pub"), filepath.Join(configDir, jentera, "server-id")

	limit, err := time.ParseDuration(timeout)
	if err != nil {
		fail(1, "batas waktu tidak valid: %v", err)
	}
	// deadline memakai jam monotonik, jadi mengubah jam server tidak
	// memperpanjang izin.
	deadline := time.Now().Add(limit)

	caller, err := lookupCaller()
	if err != nil {
		fail(1, "%v", err)
	}
	for _, path := range []string{keyFile, serverFile} {
		if caller.canChange(path) {
			fail(1, "%s bisa diubah user %s, jadi izin sudo ditahan", path, caller.Username)
		}
	}
	if _, err := readKey(keyFile); err != nil {
		fail(1, "sudo tidak aktif untuk Jentera %s: %v", jentera, err)
	}
	serverID, err := os.ReadFile(serverFile)
	if err != nil {
		fail(1, "%v", err)
	}

	exe, err := caller.resolve(argv[0])
	if err != nil {
		fail(1, "%v", err)
	}
	nonce := make([]byte, 32)
	rand.Read(nonce) // tidak pernah gagal sejak Go 1.24
	request := izin.Request{
		JenteraID: jentera,
		Nonce:     hex.EncodeToString(nonce),
		ServerID:  strings.TrimSpace(string(serverID)),
		User:      caller.Username,
		Exe:       exe,
		Argv:      argv,
		ExpiresAt: deadline.Unix(),
		Reason:    reason,
		SessionID: session,
		LoginID:   loginID(),
		Terminal:  terminal,
	}
	for _, arg := range argv[1:] {
		if path := pathIn(arg); path != "" && caller.canChange(path) {
			request.WritableArgs = append(request.WritableArgs, arg)
		}
	}
	for _, text := range append([]string{reason}, argv...) {
		// JSON mengganti byte yang tidak valid, sehingga command yang tampil akan
		// berbeda dari command yang dijalankan.
		if !utf8.ValidString(text) {
			fail(2, "argumen harus UTF-8 yang valid")
		}
	}
	line, err := json.Marshal(request)
	if err != nil {
		fail(1, "%v", err)
	}
	if len(line) > maxRequest {
		fail(2, "command terlalu panjang")
	}

	fmt.Fprintf(os.Stderr, "jentera-sudo: menunggu persetujuan di Jentera, paling lama %s\n", limit)
	reply, err := ask(caller, jentera, line, deadline)
	if err != nil {
		fail(exitDenied, "ditolak: %v", err)
	}
	if !reply.Approve {
		fail(exitDenied, "ditolak di Jentera")
	}
	// Dibaca setelah ada jawaban, supaya Jentera yang dicabut selama menunggu tidak
	// bisa lagi memberi izin.
	key, err := readKey(keyFile)
	if err != nil {
		fail(exitDenied, "ditolak: Jentera %s sudah dicabut", jentera)
	}
	if terminal && izin.Verify(key, line, false, reply.Signature) {
		fail(exitDenied, "ditolak: Jentera %s belum mengenal -t, jadi perbarui dulu", jentera)
	}
	if !izin.Verify(key, line, terminal, reply.Signature) {
		fail(exitDenied, "ditolak: tanda tangan izin tidak cocok dengan command ini")
	}
	if !time.Now().Before(deadline) {
		fail(exitDenied, "ditolak: izin kedaluwarsa")
	}
	os.Exit(command.run(exe, argv, terminal))
}

func runViaSudo(args []string) int {
	cmd := exec.Command(sudo, append([]string{"-n", self}, args...)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if _, err := cmd.StdinPipe(); err != nil {
		fail(1, "%v", err)
	}
	if err := cmd.Run(); cmd.ProcessState == nil {
		fail(1, "sudo tidak bisa dijalankan: %v", err)
	}
	return exitCode(cmd.ProcessState)
}

var validID = regexp.MustCompile(`^[A-Za-z0-9_-]{0,64}$`)

// pickJentera menentukan Jentera yang dimintai izin. Pemanggil bebas memilih, karena
// izinnya tetap harus ditandatangani Jentera yang dipilih itu.
func pickJentera(id string) (string, error) {
	if !validID.MatchString(id) {
		return "", errors.New("JENTERA_ID tidak valid")
	}
	if id != "" {
		return id, nil
	}
	found, err := filepath.Glob(filepath.Join(configDir, "*", "login.pub"))
	if err != nil {
		return "", err
	}
	if len(found) != 1 {
		return "", errors.New("server ini dipakai beberapa Jentera, jadi JENTERA_ID harus diisi")
	}
	return filepath.Base(filepath.Dir(found[0])), nil
}

func readKey(path string) (ed25519.PublicKey, error) {
	text, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return izin.ParsePublicKey(string(text))
}

// loginID membaca nomor sesi audit. Kernel memberikannya saat login SSH, lalu
// mewariskannya ke semua proses turunan, termasuk lewat sudo dan setsid.
func loginID() string {
	const unset = "4294967295"
	text, err := os.ReadFile("/proc/self/sessionid")
	if id := strings.TrimSpace(string(text)); err == nil && id != unset {
		return id
	}
	return ""
}

func parseArgs(args []string) (jentera, session, reason string, terminal bool, argv []string) {
	for len(args) >= 2 {
		switch args[0] {
		case "-j":
			jentera = args[1]
		case "-s":
			session = args[1]
		case "-r":
			reason = args[1]
		case "-t":
			terminal = true
			args = args[1:]
			continue
		case "--":
			return jentera, session, reason, terminal, args[1:]
		default:
			return jentera, session, reason, terminal, args
		}
		args = args[2:]
	}
	return jentera, session, reason, terminal, args
}

// asksTerminal mengenali docker run -it dan sejenisnya, yang selalu gagal tanpa
// terminal. Dengan -d docker tidak memakai terminal pemanggil.
func asksTerminal(argv []string) bool {
	if len(argv) == 0 || !slices.Contains([]string{"docker", "podman"}, filepath.Base(argv[0])) {
		return false
	}
	return (slices.Contains(argv, "-it") || slices.Contains(argv, "-ti")) &&
		!slices.Contains(argv, "-d") && !slices.Contains(argv, "--detach")
}

func isTerminal(f *os.File) bool {
	var state syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&state)))
	return errno == 0
}

// ask mengirim permintaan dan menunggu jawaban sampai deadline. Jika koneksi ke
// Jentera putus, permintaan yang sama dikirim lagi. Nonce-nya tetap, jadi Jentera
// bisa mengenalinya sebagai permintaan yang sama.
func ask(c *caller, jentera string, line []byte, deadline time.Time) (izin.Reply, error) {
	told := false
	for {
		if reply, err := askOnce(c, jentera, line, deadline); err == nil {
			return reply, nil
		}
		if time.Until(deadline) <= time.Second {
			return izin.Reply{}, errors.New("tidak ada jawaban sampai batas waktu")
		}
		if !told {
			fmt.Fprintln(os.Stderr, "jentera-sudo: Jentera belum terhubung, mencoba lagi")
			told = true
		}
		time.Sleep(time.Second)
	}
}

func askOnce(c *caller, jentera string, line []byte, deadline time.Time) (reply izin.Reply, err error) {
	var conn net.Conn
	// Socket ada di home pemanggil, jadi bisa berupa symlink ke socket milik root.
	// Kernel harus memeriksanya dengan hak pemanggil.
	c.as(func() {
		conn, err = net.DialTimeout("unix", filepath.Join(c.HomeDir, ".jentera", jentera+".sock"), 5*time.Second)
	})
	if err != nil {
		return reply, err
	}
	defer conn.Close()
	if err = conn.SetDeadline(deadline); err != nil {
		return reply, err
	}
	if _, err = conn.Write(append(line[:len(line):len(line)], '\n')); err != nil {
		return reply, err
	}
	text, err := bufio.NewReader(io.LimitReader(conn, maxReply)).ReadBytes('\n')
	if err != nil {
		return reply, err
	}
	return reply, json.Unmarshal(text, &reply)
}

// cancellable adalah command root yang batal ketika pemanggilnya berhenti.
type cancellable struct {
	mu  sync.Mutex
	pid int // 0 selama command belum dijalankan
}

func (c *cancellable) watch(terminal bool) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGPIPE)
	if !terminal { // dengan terminal, isi stdin milik command
		go func() {
			io.Copy(io.Discard, os.Stdin)
			signals <- syscall.SIGTERM
		}()
	}
	for range signals {
		c.mu.Lock()
		if c.pid == 0 {
			fail(exitDenied, "dibatalkan")
		}
		syscall.Kill(-c.pid, syscall.SIGTERM)
		c.mu.Unlock()
	}
}

var validTerm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)

// run menjalankan command dengan lingkungan yang tidak bisa dipengaruhi pemanggil,
// kecuali terminalnya kalau itu ikut disetujui.
func (c *cancellable) run(exe string, argv []string, terminal bool) int {
	// Limit warisan bisa memotong tulisan atau menghentikan command di tengah jalan.
	unlimited := &syscall.Rlimit{Cur: ^uint64(0), Max: ^uint64(0)}
	for _, resource := range []int{syscall.RLIMIT_FSIZE, syscall.RLIMIT_CPU, syscall.RLIMIT_DATA, syscall.RLIMIT_AS} {
		if err := syscall.Setrlimit(resource, unlimited); err != nil {
			fail(1, "ulimit pemanggil tidak bisa dilepas: %v", err)
		}
	}
	syscall.Umask(0o022)

	env := []string{"PATH=" + searchPath, "HOME=/root", "USER=root", "LOGNAME=root", "SHELL=/bin/sh", "LANG=C.UTF-8"}
	if terminal {
		if term := os.Getenv("TERM"); validTerm.MatchString(term) {
			env = append(env, "TERM="+term)
		}
		if err := os.Chdir("/"); err != nil {
			fail(1, "%v", err)
		}
		c.mu.Lock() // pembatalan sudah terlambat
		fail(1, "%v", syscall.Exec(exe, argv, env))
	}

	cmd := exec.Command(exe)
	cmd.Args = argv
	cmd.Dir = "/"
	cmd.Env = env
	// Stdin kosong, karena isinya tidak ikut disetujui. Output lewat pipe dan
	// Setsid melepas terminal, supaya pemanggil tidak bisa mengetik ke program root,
	// misalnya ke shell yang dibuka dari less.
	cmd.Stdout = struct{ io.Writer }{os.Stdout}
	cmd.Stderr = struct{ io.Writer }{os.Stderr}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Daemon yang ditinggalkan command bisa menahan pipe tetap terbuka.
	cmd.WaitDelay = 2 * time.Second

	c.mu.Lock()
	err := cmd.Start()
	if err != nil {
		fail(1, "%v", err)
	}
	c.pid = cmd.Process.Pid
	c.mu.Unlock()
	if err := cmd.Wait(); cmd.ProcessState == nil {
		fail(1, "%v", err)
	}
	return exitCode(cmd.ProcessState)
}

func exitCode(state *os.ProcessState) int {
	if status := state.Sys().(syscall.WaitStatus); status.Signaled() {
		return 128 + int(status.Signal())
	}
	return state.ExitCode()
}

type caller struct {
	*user.User
	uid, gid int
	groups   []int
}

func lookupCaller() (*caller, error) {
	uid, err := strconv.Atoi(os.Getenv("SUDO_UID"))
	if err != nil || uid == 0 {
		return nil, errors.New("harus dipanggil oleh user biasa")
	}
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return nil, err
	}
	c := &caller{User: u, uid: uid}
	if c.gid, err = strconv.Atoi(u.Gid); err != nil {
		return nil, err
	}
	ids, err := u.GroupIds()
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		gid, err := strconv.Atoi(id)
		if err != nil {
			return nil, err
		}
		c.groups = append(c.groups, gid)
	}
	return c, nil
}

// as menjalankan f dengan hak pemanggil, termasuk grupnya, lalu kembali ke root.
func (c *caller) as(f func()) {
	must(syscall.Setgroups(c.groups))
	must(syscall.Setresgid(-1, c.gid, -1))
	must(syscall.Setresuid(-1, c.uid, -1))
	f()
	must(syscall.Setresuid(-1, 0, -1))
	must(syscall.Setresgid(-1, 0, -1))
	must(syscall.Setgroups([]int{0}))
}

// resolve mencari program di PATH tetap dan menolak program yang bisa diganti
// pemanggil setelah izin diberikan.
func (c *caller) resolve(name string) (string, error) {
	if strings.Contains(name, "/") && !filepath.IsAbs(name) {
		return "", errors.New("tulis path program secara lengkap, diawali /")
	}
	os.Setenv("PATH", searchPath)
	path, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return "", err
	}
	if c.canChange(path) {
		return "", fmt.Errorf("%s bisa diubah user %s setelah disetujui, jadi tidak bisa dijalankan sebagai root", path, c.Username)
	}
	return path, nil
}

// canChange melaporkan apakah pemanggil bisa mengubah path, targetnya, atau salah
// satu folder di atasnya. Path yang belum ada dinilai dari folder terdekatnya.
func (c *caller) canChange(path string) bool {
	paths := []string{path}
	if real, err := filepath.EvalSymlinks(path); err == nil && real != path {
		paths = append(paths, real)
	}
	changeable := false
	c.as(func() {
		for _, path := range paths {
			for ; ; path = filepath.Dir(path) {
				const wOK, atEaccess = 2, 0x200
				var st syscall.Stat_t
				if syscall.Lstat(path, &st) == nil && int(st.Uid) == c.uid ||
					syscall.Faccessat(-1, path, wOK, atEaccess) == nil {
					changeable = true
					return
				}
				if path == "/" {
					break
				}
			}
		}
	})
	return changeable
}

// pathIn mengambil path absolut dari argumen seperti /a/b atau --config=/a/b.
func pathIn(arg string) string {
	if i := strings.Index(arg, "/"); i == 0 || i > 0 && (arg[i-1] == '=' || arg[0] == '-') {
		return filepath.Clean(arg[i:])
	}
	// Command berjalan dari /, jadi path relatif dihitung dari sana.
	if _, err := os.Lstat("/" + arg); arg != "" && err == nil {
		return filepath.Clean("/" + arg)
	}
	return ""
}

func must(err error) {
	if err != nil {
		fail(1, "gagal berganti user: %v", err)
	}
}

func fail(code int, format string, args ...any) {
	fmt.Fprintf(os.Stderr, "jentera-sudo: "+format+"\n", args...)
	os.Exit(code)
}
