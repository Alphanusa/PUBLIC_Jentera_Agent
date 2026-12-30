package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func isElevated() bool { return windows.GetCurrentProcessToken().IsElevated() }

func home() string {
	dir, _ := os.UserHomeDir()
	return dir
}

// toWire mengubah C:\Users menjadi /C:/Users, seperti path di SFTP.
func toWire(path string) string { return "/" + filepath.ToSlash(path) }

func fromWire(path string) string {
	if len(path) >= 3 && path[0] == '/' && path[2] == ':' {
		path = path[1:]
	}
	path = filepath.FromSlash(path)
	if len(path) == 2 && path[1] == ':' {
		path += `\` // "C:" sendirian berarti folder aktif di drive itu
	}
	return path
}

// drives mengembalikan drive yang siap dipakai, misalnya "C:".
func drives() (list []string) {
	mask, _ := windows.GetLogicalDrives()
	for i := range 26 {
		if mask&(1<<i) == 0 {
			continue
		}
		name := string(rune('A'+i)) + ":"
		root := name + `\`
		// Drive jaringan yang putus bisa menahan Stat lama sekali, jadi tidak diperiksa.
		if windows.GetDriveType(windows.StringToUTF16Ptr(root)) != windows.DRIVE_REMOTE {
			if _, err := os.Stat(root); err != nil {
				continue // misalnya pembaca kartu yang kosong
			}
		}
		list = append(list, name)
	}
	return list
}

// environment adalah environment untuk proses baru. Isinya dibaca ulang dari Windows, supaya
// program yang dipasang setelah aplikasi menyala langsung ditemukan di PATH.
func environment(extra map[string]string, pathDir string) []string {
	env := os.Environ()
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE, &token); err == nil {
		if fresh, err := token.Environ(false); err == nil {
			env = fresh
		}
		_ = token.Close()
	}
	path := []string{strings.TrimRight(getenv(env, "PATH"), ";")}
	if profile := getenv(env, "USERPROFILE"); profile != "" {
		// Installer Claude Code menaruh programnya di sini tanpa mengubah PATH.
		path = append(path, filepath.Join(profile, ".local", "bin"))
	}
	if pathDir != "" {
		path = append(path, pathDir)
	}
	env = setenv(env, "PATH", strings.Join(path, ";"))
	for name, value := range extra {
		env = setenv(env, name, value)
	}
	return env
}

func sameVariable(a, b string) bool { return strings.EqualFold(a, b) }

// lookPath mencari program seperti cmd.exe, tetapi memakai env dan tidak mencari di dir
// kecuali kalau name memang berisi path.
func lookPath(name, dir string, env []string) (string, error) {
	extensions := strings.Split(strings.ToLower(cmp.Or(getenv(env, "PATHEXT"), ".com;.exe;.bat;.cmd")), ";")
	try := func(path string) (string, bool) {
		names := []string{path}
		if !slices.Contains(extensions, strings.ToLower(filepath.Ext(path))) {
			names = nil
			for _, extension := range extensions {
				names = append(names, path+extension)
			}
		}
		for _, name := range names {
			// Lstat, karena alias aplikasi Microsoft Store tidak bisa dibuka dengan Stat.
			if info, err := os.Lstat(name); err == nil && !info.IsDir() {
				return name, true
			}
		}
		return "", false
	}
	if strings.ContainsAny(name, `\/:`) {
		path := fromWire(name)
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		if found, ok := try(path); ok {
			return found, nil
		}
		return "", fmt.Errorf("program tidak ditemukan: %s", name)
	}
	for _, folder := range filepath.SplitList(getenv(env, "PATH")) {
		if filepath.IsAbs(folder) {
			if found, ok := try(filepath.Join(folder, name)); ok {
				return found, nil
			}
		}
	}
	return "", fmt.Errorf("program tidak ditemukan: %s", name)
}

func systemProgram(path ...string) string {
	root, err := windows.GetSystemDirectory()
	if err != nil {
		root = `C:\Windows\System32`
	}
	return filepath.Join(append([]string{root}, path...)...)
}

func powershell() string { return systemProgram("WindowsPowerShell", "v1.0", "powershell.exe") }

// shell adalah shell bawaan: PowerShell 7 kalau ada, selain itu Windows PowerShell.
func shell(env []string) []string {
	path, err := lookPath("pwsh.exe", "", env)
	if err != nil {
		path = powershell()
	}
	return []string{path, "-NoLogo"}
}

// scriptEnd meneruskan kegagalan command terakhir, seperti sh. Tanpa ini, exit code dari
// -File tetap 0 walaupun, misalnya, "npm test" gagal. "npm test 2>&1" yang berhasil juga
// membuat $? menjadi false kalau ada tulisan di stderr, jadi error itu tidak dihitung.
const scriptEnd = "\r\nif (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE }; if ($Error[0].FullyQualifiedErrorId -notlike 'NativeCommandError*') { exit 1 } }\r\n"

// scriptArgv menyimpan teks PowerShell ke file sementara. Lewat command line, panjangnya
// terbatas dan error-nya keluar sebagai XML.
func scriptArgv(script string) (argv []string, cleanup func(), err error) {
	f, err := os.CreateTemp("", "jentera-*.ps1")
	if err != nil {
		return nil, nil, err
	}
	cleanup = func() { _ = os.Remove(f.Name()) }
	// Tanpa BOM, Windows PowerShell membaca file sebagai ANSI. Tanpa OutputEncoding,
	// output yang dialihkan memakai code page lama.
	_, err = f.WriteString("\ufeff[Console]::OutputEncoding = [Text.Encoding]::UTF8; $ProgressPreference = 'SilentlyContinue'\r\n" + script + scriptEnd)
	if err := errors.Join(err, f.Close()); err != nil {
		cleanup()
		return nil, nil, err
	}
	return []string{powershell(), "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", f.Name()}, cleanup, nil
}

// command adalah program dan command line persis untuk CreateProcess.
type command struct {
	path string
	args []string
	line string
}

func commandLine(argv []string, dir string, env []string) (command, error) {
	for _, arg := range argv {
		if strings.Contains(arg, "\x00") {
			return command{}, errors.New("argumen tidak boleh berisi NUL")
		}
	}
	path, err := lookPath(argv[0], dir, env)
	if err != nil {
		return command{}, err
	}
	if extension := strings.ToLower(filepath.Ext(path)); extension != ".bat" && extension != ".cmd" {
		return command{path, argv, windows.ComposeCommandLine(append([]string{path}, argv[1:]...))}, nil
	}
	// File batch dijalankan cmd.exe, yang punya aturan tanda kutip sendiri. Tanpa ini,
	// & atau % di argumen npm dan codex akan ditafsirkan sebagai perintah.
	line := `"` + path + `"`
	for _, arg := range argv[1:] {
		if strings.ContainsAny(arg, "\r\n") {
			return command{}, fmt.Errorf("%s adalah file batch, argumennya tidak boleh lebih dari satu baris", filepath.Base(path))
		}
		line += " " + quoteBatch(arg)
	}
	shell := systemProgram("cmd.exe")
	return command{shell, argv, `"` + shell + `" /e:ON /v:OFF /d /c "` + line + `"`}, nil
}

// quoteBatch mengikuti cara Rust menutup CVE-2024-24576: % diikuti nama variabel yang
// pasti kosong, supaya tidak pernah menjadi %NAMA%.
func quoteBatch(arg string) string {
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for _, r := range arg {
		switch r {
		case '\\':
			slashes++
		case '"':
			b.WriteString(strings.Repeat(`\`, slashes) + `"`)
			slashes = 0
		case '%':
			b.WriteString("%%cd:~,")
			slashes = 0
		default:
			slashes = 0
		}
		b.WriteRune(r)
	}
	b.WriteString(strings.Repeat(`\`, slashes) + `"`)
	return b.String()
}

func exitCode(state *os.ProcessState) int { return state.ExitCode() }

// job mengumpulkan sebuah proses dan semua turunannya, supaya bisa dihentikan sekaligus.
type job struct {
	mu     sync.Mutex
	handle windows.Handle
}

func newJob() (*job, error) {
	handle, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	return &job{handle: handle}, nil
}

func (j *job) kill() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.handle == 0 {
		return nil
	}
	if err := windows.TerminateJobObject(j.handle, 1); err != nil {
		return err
	}
	for deadline := time.Now().Add(killTimeout); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		// JOBOBJECT_BASIC_ACCOUNTING_INFORMATION
		var info struct {
			_               [4]int64
			_, _            uint32
			ActiveProcesses uint32
			_               uint32
		}
		if err := windows.QueryInformationJobObject(j.handle, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
			return err
		}
		if info.ActiveProcesses == 0 {
			return nil
		}
	}
	return errors.New("proses belum berhenti")
}

// close melepas job tanpa menghentikan proses yang masih ada, misalnya editor yang dibuka
// dari terminal lalu ditinggal.
func (j *job) close() {
	j.mu.Lock()
	defer j.mu.Unlock()
	_ = windows.CloseHandle(j.handle)
	j.handle = 0
}

// startGroup menjalankan cmd di dalam job.
// shortcut: turunan yang dibuat sebelum proses masuk job tidak ikut dihentikan; pakai
// PROC_THREAD_ATTRIBUTE_JOB_LIST kalau os/exec sudah mendukungnya.
func startGroup(cmd *exec.Cmd, line command) (*job, error) {
	j, err := newJob()
	if err != nil {
		return nil, err
	}
	// Tanpa CREATE_NO_WINDOW, setiap command memunculkan jendela console di layar user.
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: line.line, CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Start(); err != nil {
		j.close()
		return nil, err
	}
	// Gagal hanya kalau prosesnya sudah selesai, jadi tidak ada yang perlu dihentikan.
	_ = cmd.Process.WithHandle(func(handle uintptr) {
		_ = windows.AssignProcessToJobObject(j.handle, windows.Handle(handle))
	})
	return j, nil
}

// FindRisks memeriksa komputer ini tanpa menampilkan apa pun dan tanpa meminta password.
func FindRisks(context.Context) Risks {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System`, registry.QUERY_VALUE)
	if err != nil {
		return Risks{}
	}
	defer func() { _ = key.Close() }()
	// 0 adalah pilihan "Never notify" di pengaturan UAC. Pilihan itu hanya berlaku untuk akun
	// administrator, yang token sehari-harinya dibatasi.
	prompt, _, err := key.GetIntegerValue("ConsentPromptBehaviorAdmin")
	const limited = 3 // TokenElevationTypeLimited
	var kind, size uint32
	_ = windows.GetTokenInformation(windows.GetCurrentProcessToken(), windows.TokenElevationType, (*byte)(unsafe.Pointer(&kind)), uint32(unsafe.Sizeof(kind)), &size)
	return Risks{Admin: err == nil && prompt == 0 && kind == limited}
}
