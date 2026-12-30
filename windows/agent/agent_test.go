package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

// Command yang sama untuk PowerShell dan sh. Hasilnya dihitung, supaya tidak tertukar
// dengan gema ketikannya.
var (
	sum      = `echo "$((40+2))x"`
	width    = `echo "lebar=$(stty size | cut -d' ' -f2)"`
	variable = `echo "sesi=$JENTERA_SESSION"`
	sleeper  = `sleep 600 & echo "anak=$!"`
	alive    = func(pid string) map[string]any { return map[string]any{"script": "test -d /proc/" + pid} }
)

func init() {
	if runtime.GOOS == "windows" {
		sum = `"$(40+2)x"`
		width = `"lebar=$([Console]::WindowWidth)"`
		variable = `"sesi=$env:JENTERA_SESSION"`
		sleeper = `$p = Start-Process ping -ArgumentList '-n 600 127.0.0.1' -PassThru -WindowStyle Hidden; "anak=$($p.Id)"`
		alive = func(pid string) map[string]any {
			return map[string]any{"script": "if (Get-Process -Id " + pid + " -ErrorAction SilentlyContinue) { exit 0 } else { exit 1 }"}
		}
	}
}

type pc struct {
	*Agent
	secrets *memory
	dir     string
	stop    func()
}

func newPC(t *testing.T, dir string, secrets *memory) *pc {
	t.Helper()
	a, err := New(Options{Dir: dir, Secrets: secrets, Version: "uji", HelperDir: filepath.Join(dir, "bantu")})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stop := func() { cancel(); a.Wait() }
	t.Cleanup(stop)
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return &pc{a, secrets, dir, stop}
}

// linked adalah PC yang sudah terdaftar dan menyala.
func linked(t *testing.T, jenteras ...*jentera) *pc {
	t.Helper()
	p := newPC(t, t.TempDir(), &memory{values: map[string]string{}})
	if err := p.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	for _, j := range jenteras {
		if _, err := p.Register(t.Context(), j.server.URL, "PC", "", loggedIn); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func (p *pc) status(id string) string {
	for _, l := range p.Links() {
		if l.ID == id {
			return l.Status
		}
	}
	return ""
}

func (p *pc) session(t *testing.T, id string) Session {
	t.Helper()
	for _, s := range p.Sessions() {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("sesi %s tidak ada", id)
	return Session{}
}

func childPID(t *testing.T, s *screen) string {
	t.Helper()
	var pid string
	eventually(t, "nomor proses anak tampil", func() bool {
		for _, part := range strings.Split(s.text(), "anak=")[1:] {
			if n := strings.IndexFunc(part, func(r rune) bool { return r < '0' || r > '9' }); n > 0 {
				pid = part[:n]
				return true
			}
		}
		return false
	})
	return pid
}

func TestRegister(t *testing.T) {
	j := newJentera(t, "a")
	p := newPC(t, t.TempDir(), &memory{values: map[string]string{}})

	var refused *APIError
	if _, err := p.Register(t.Context(), j.server.URL, "PC", "", http.DefaultClient); !errors.As(err, &refused) || refused.Code != "forbidden" || refused.Message != "Tidak boleh" {
		t.Fatalf("penolakan Jentera: %v", err)
	}
	if p.secrets.count() != 0 {
		t.Error("kunci tertinggal setelah pendaftaran gagal")
	}
	for _, address := range []string{"http://jentera.example", "http://127.0.0.1.example", "ftp://localhost", "https://a@b", "", "http://[::"} {
		if _, err := parseAddress(address); err == nil {
			t.Errorf("alamat %q diterima", address)
		}
	}
	if u, err := parseAddress(" jentera.example/server "); err != nil || u.String() != "https://jentera.example" {
		t.Error(u, err)
	}

	link, err := p.Register(t.Context(), j.server.URL, "PC", "Untuk uji", loggedIn)
	if err != nil {
		t.Fatal(err)
	}
	if link.Status != StatusOff || !link.Enabled || link.ServerName != "PC" || !strings.HasPrefix(link.Fingerprint, "SHA256:") {
		t.Errorf("%+v", link)
	}
	time.Sleep(200 * time.Millisecond)
	j.mu.Lock()
	if j.attempts != 0 {
		t.Error("tersambung padahal sakelar mati")
	}
	j.mu.Unlock()
	if _, err := p.Register(t.Context(), j.server.URL, "PC", "", loggedIn); !errors.Is(err, ErrAlreadyLinked) {
		t.Error("pendaftaran kedua:", err)
	}

	if err := p.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	out, _, code := j.exec("jentera-info", nil, "")
	var info struct {
		Version  string             `json:"agent_version"`
		Username string             `json:"username"`
		Home     string             `json:"home"`
		Clock    int64              `json:"clock"`
		BootID   string             `json:"boot_id"`
		Tools    map[string]*string `json:"tools"`
	}
	if err := json.Unmarshal([]byte(out), &info); err != nil || code != 0 {
		t.Fatal(out, err, code)
	}
	if info.Version != "uji" || info.Username == "" || info.BootID == "" || info.Tools["git"] == nil || time.Since(time.Unix(info.Clock, 0)).Abs() > time.Minute {
		t.Errorf("%s", out)
	}
	if runtime.GOOS == "windows" && (len(info.Home) < 4 || info.Home[0] != '/' || info.Home[2:4] != ":/") {
		t.Errorf("home: %s", info.Home)
	}
	eventually(t, "status connected", func() bool { return p.status("a") == StatusConnected })

	// Setelah aplikasi dibuka lagi, PC tersambung sendiri dengan kunci yang sama.
	p.stop()
	j.reject(0, "", 0)
	data, err := os.ReadFile(filepath.Join(p.dir, "pc.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range p.secrets.values {
		if strings.Contains(string(data), secret) {
			t.Error("private key tertulis di pc.json")
		}
	}
	again := newPC(t, p.dir, p.secrets)
	j.conn()
	if !again.Enabled() {
		t.Error("sakelar tidak diingat")
	}
	if err := again.Unregister("a"); err != nil {
		t.Fatal(err)
	}
	if len(again.Links()) != 0 || p.secrets.count() != 0 {
		t.Error("hubungan atau kuncinya masih ada")
	}
}

func TestTerminalSurvivesDisconnect(t *testing.T) {
	j := newJentera(t, "a")
	p := linked(t, j)
	s := j.open("satu")
	s.send(sum)
	s.waitFor("42x")
	s.send(variable)
	s.waitFor("sesi=satu")

	if v := p.session(t, "satu"); !v.Running || v.Name != "Uji" || v.Purpose != "Mencoba" || v.Holder != "Budi" || v.LinkName != "Jentera a" || v.Cols != 100 || v.Rows != 30 {
		t.Errorf("%+v", v)
	}
	if err := s.session.WindowChange(40, 133); err != nil {
		t.Fatal(err)
	}
	eventually(t, "ukuran berubah", func() bool { return p.session(t, "satu").Cols == 133 })
	s.send(width)
	s.waitFor("lebar=133")

	j.reject(0, "", 0) // jaringan putus
	if code := s.exit(); code != -1 {
		t.Error("exit code setelah putus:", code)
	}
	if !p.session(t, "satu").Running {
		t.Fatal("terminal mati saat koneksi putus")
	}
	seen := len(s.text())
	s = j.attach("satu", seen)
	s.send(strings.Replace(sum, "40", "50", 1))
	s.waitFor("52x")
	if strings.Contains(s.text(), "42x") && runtime.GOOS != "windows" { // ConPTY menggambar ulang layar saat ukurannya berubah
		t.Errorf("output lama dikirim lagi: %q", s.text())
	}

	// Terminal yang berakhir saat Jentera terputus masih menyimpan sisa outputnya.
	seen += len(s.text())
	if err := p.TakeOver("satu"); err != nil {
		t.Fatal(err)
	}
	j.reject(0, "", 0)
	if err := p.Input("satu", []byte(strings.Replace(sum, "40", "60", 1)+"\rexit\r")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "terminal berakhir", func() bool { return !p.session(t, "satu").Running })
	s = j.attach("satu", seen)
	if code := s.exit(); code != 0 || !strings.Contains(s.text(), "62x") {
		t.Errorf("exit code %d, output %q", code, s.text())
	}
	if out, _, _ := j.exec("jentera-terminal-list", nil, ""); strings.TrimSpace(out) != "[]" {
		t.Error("terminal yang berakhir masih di daftar:", out)
	}
	if code := j.attach("lain", 0).exit(); code != exitNoTerminal {
		t.Error("exit code terminal yang tidak ada:", code)
	}
}

func TestTakeOver(t *testing.T) {
	j := newJentera(t, "a")
	p := linked(t, j)
	s := j.open("satu")
	s.send(sum)
	s.waitFor("42x")

	if err := p.Input("satu", []byte("x")); !errors.Is(err, ErrNotInControl) {
		t.Error("mengetik tanpa mengambil alih:", err)
	}
	if err := p.TakeOver("satu"); err != nil {
		t.Fatal(err)
	}
	if c := <-j.control; !c.Local || c.ID != "satu" {
		t.Errorf("%+v", c)
	}
	if v := p.session(t, "satu"); !v.Local || v.Holder != "" {
		t.Errorf("%+v", v)
	}
	s.send(strings.Replace(sum, "40", "70", 1)) // harus dibuang
	if err := s.session.WindowChange(40, 133); err != nil {
		t.Fatal(err)
	}
	if err := p.Resize("satu", 90, 25); err != nil {
		t.Fatal(err)
	}
	if c := <-j.control; c.Cols != 90 || c.Rows != 25 {
		t.Errorf("%+v", c)
	}
	time.Sleep(300 * time.Millisecond)
	if err := p.Input("satu", []byte(strings.Replace(sum, "40", "80", 1)+"\r")); err != nil {
		t.Fatal(err)
	}
	s.waitFor("82x") // Jentera tetap melihat isinya
	if strings.Contains(s.text(), "72x") {
		t.Error("ketikan dari Jentera masuk saat orang di PC memegang kendali")
	}
	if v := p.session(t, "satu"); v.Cols != 90 {
		t.Errorf("ukuran dari Jentera dipakai: %+v", v)
	}

	// Orang di PC membaca output yang sama.
	var local strings.Builder
	for after := uint64(0); !strings.Contains(local.String(), "82x"); {
		o, err := p.Output(t.Context(), "satu", after)
		if err != nil {
			t.Fatal(err)
		}
		local.Write(o.Data)
		after = o.Offset + uint64(len(o.Data))
	}

	if _, _, code := j.exec("jentera-terminal-control", map[string]string{"id": "satu", "holder": "Sari"}, ""); code != 0 {
		t.Fatal(code)
	}
	if v := p.session(t, "satu"); v.Local || v.Holder != "Sari" {
		t.Errorf("%+v", v)
	}
	s.send(strings.Replace(sum, "40", "90", 1))
	s.waitFor("92x")
}

func TestStop(t *testing.T) {
	j := newJentera(t, "a")
	p := linked(t, j)
	for _, c := range []struct {
		name string
		stop func(id string) error
		code int
	}{
		{"dari PC", p.Stop, exitStopped},
		{"dari Jentera", func(id string) error {
			if _, stderr, code := j.exec("jentera-terminal-kill", map[string]string{"id": id}, ""); code != 0 {
				return errors.New(stderr)
			}
			return nil
		}, 0},
	} {
		s := j.open(c.name)
		s.send(sleeper)
		pid := childPID(t, s)
		if _, _, code := j.exec("jentera-run", alive(pid), ""); code != 0 {
			t.Fatalf("%s: proses anak %s tidak berjalan", c.name, pid)
		}
		if err := c.stop(c.name); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		eventually(t, c.name+": proses anak berhenti", func() bool {
			_, _, code := j.exec("jentera-run", alive(pid), "")
			return code != 0
		})
		if code := s.exit(); code != c.code {
			t.Errorf("%s: exit code %d", c.name, code)
		}
	}
	if _, _, code := j.exec("jentera-terminal-kill", map[string]string{"id": "lain"}, ""); code != exitNoTerminal {
		t.Error("menghentikan terminal yang tidak ada:", code)
	}
}

func TestRevoked(t *testing.T) {
	j := newJentera(t, "a")
	p := linked(t, j)
	s := j.open("satu")
	s.send(sum)
	s.waitFor("42x")

	// 404 dari reverse proxy bukan pencabutan.
	j.reject(http.StatusNotFound, "404 page not found", 0)
	eventually(t, "dicoba lagi", func() bool { j.mu.Lock(); defer j.mu.Unlock(); return j.attempts >= 3 })
	if status := p.status("a"); status != StatusDisconnected || !p.session(t, "satu").Running {
		t.Fatal("404 dari proxy dianggap pencabutan:", status)
	}
	j.reject(http.StatusNotFound, `{"message":"","error":"server_not_found"}`, 0)
	eventually(t, "status removed", func() bool { return p.status("a") == StatusRemoved })
	eventually(t, "terminal berhenti", func() bool { return !p.session(t, "satu").Running })
	eventually(t, "kunci dihapus", func() bool { return p.secrets.count() == 0 })

	// Setelah dicabut, PC bisa didaftarkan lagi ke Jentera yang sama.
	j.reject(0, "", 0)
	if _, err := p.Register(t.Context(), j.server.URL, "PC", "", loggedIn); err != nil {
		t.Fatal(err)
	}
	s = j.open("dua")
	s.send(sum)
	s.waitFor("42x")
	j.reject(0, "", closeRemoved)
	eventually(t, "status removed", func() bool { return p.status("a") == StatusRemoved })
	eventually(t, "terminal berhenti", func() bool { return !p.session(t, "dua").Running })

	j.reject(0, "", 0)
	if _, err := p.ReplaceKey(t.Context(), j.server.URL, "server-a", "PC lama", loggedIn); err != nil {
		t.Fatal(err)
	}
	j.conn()
	j.reject(0, "", closeReplaced)
	eventually(t, "status replaced", func() bool { return p.status("a") == StatusReplaced })
	j.reject(0, "", 0)
	if err := p.Reconnect("a"); err != nil {
		t.Fatal(err)
	}
	j.conn()
	j.reject(0, "", closeDisabled)
	eventually(t, "dinonaktifkan", func() bool { l := p.Links()[0]; return l.Status == StatusDisconnected && l.Reason == reasonDisabled })
}

func TestOnlyOwnJentera(t *testing.T) {
	a, b := newJentera(t, "a"), newJentera(t, "b")
	p := linked(t, a, b)
	if a.pcKey == b.pcKey {
		t.Error("dua Jentera mendapat kunci PC yang sama")
	}
	s := a.open("satu")
	s.send(sum)
	s.waitFor("42x")
	if out, _, _ := b.exec("jentera-terminal-list", nil, ""); strings.TrimSpace(out) != "[]" {
		t.Error("Jentera lain melihat terminal:", out)
	}
	if code := b.attach("satu", 0).exit(); code != exitNoTerminal {
		t.Error("Jentera lain bisa membuka terminal:", code)
	}
	for _, name := range []string{"jentera-terminal-kill", "jentera-terminal-control"} {
		if _, _, code := b.exec(name, map[string]string{"id": "satu"}, ""); code != exitNoTerminal {
			t.Errorf("%s dari Jentera lain: %d", name, code)
		}
	}
	if code := b.open("satu").exit(); code != exitFailed {
		t.Error("id milik Jentera lain dipakai:", code)
	}

	if err := p.SetLinkEnabled("a", false); err != nil {
		t.Fatal(err)
	}
	if status := p.status("a"); status != StatusOff {
		t.Error("status:", status)
	}
	s.exit()
	if p.status("b") != StatusConnected || !p.session(t, "satu").Running {
		t.Error("mematikan satu Jentera memengaruhi yang lain")
	}
	a.reject(0, "", 0)
	if err := p.SetLinkEnabled("a", true); err != nil {
		t.Fatal(err)
	}
	a.attach("satu", 0).waitFor("42x")

	// Server yang tidak memegang kunci login Jentera tidak bisa masuk.
	a.mu.Lock()
	a.login = newSigner(t)
	a.mu.Unlock()
	a.reject(0, "", 0)
	eventually(t, "identitas Jentera ditolak", func() bool { return p.Links()[0].Reason == reasonNotProven })
}

func TestElevated(t *testing.T) {
	defer func(f func() bool) { elevated = f }(elevated)
	elevated = func() bool { return true }
	p := newPC(t, t.TempDir(), &memory{values: map[string]string{}})
	if err := p.SetEnabled(true); !errors.Is(err, ErrElevated) || p.Enabled() {
		t.Error("menyala sebagai Administrator:", err)
	}
}

func TestRun(t *testing.T) {
	j := newJentera(t, "a")
	linked(t, j)
	dir := t.TempDir()
	if runtime.GOOS == "windows" {
		out, stderr, code := j.exec("jentera-run", map[string]any{"script": "$input | ForEach-Object { \"<$_>\" }; 'é ✓'; [Console]::Error.WriteLine('salah'); exit 5"}, "satu\r\n")
		if out != "<satu>\r\né ✓\r\n" || stderr != "salah\r\n" || code != 5 {
			t.Errorf("%q %q %d", out, stderr, code)
		}
		for script, want := range map[string]int{
			"cmd /c exit 3":                            3,
			"cmd /c exit 3; 'lanjut'":                  0,
			"Get-Item C:\\tidak-ada":                   1,
			`cmd /c "echo catatan 1>&2" 2>&1`:          0,
			`cmd /c "echo catatan 1>&2 & exit 4" 2>&1`: 4,
			"throw 'x'":                                1,
			"'selesai' # tanpa baris baru":             0,
		} {
			if _, _, code := j.exec("jentera-run", map[string]any{"script": script}, ""); code != want {
				t.Errorf("%s: %d, seharusnya %d", script, code, want)
			}
		}
		if out, _, code := j.exec("jentera-run", map[string]any{"argv": []string{"git", "--version"}}, ""); !strings.HasPrefix(out, "git version") || code != 0 {
			t.Errorf("%q %d", out, code)
		}
	} else {
		out, stderr, code := j.exec("jentera-run", map[string]any{"script": "cat; pwd; echo \"$X\"; echo salah >&2; exit 5", "cwd": dir, "env": map[string]string{"X": "nilai"}}, "satu\n")
		if out != "satu\n"+dir+"\nnilai\n" || stderr != "salah\n" || code != 5 {
			t.Errorf("%q %q %d", out, stderr, code)
		}
	}
	for want, params := range map[int]map[string]any{
		exitNoDirectory: {"script": "exit 0", "cwd": toWire(filepath.Join(dir, "tidak-ada"))},
		exitUnknown:     {"argv": []string{"program-yang-tidak-ada"}},
		exitUsage:       {"argv": []string{"a"}, "script": "b"},
	} {
		if _, _, code := j.exec("jentera-run", params, ""); code != want {
			t.Errorf("%v: %d, seharusnya %d", params, code, want)
		}
	}
	if _, _, code := j.exec("whoami", nil, ""); code != exitUnknown {
		t.Error("command di luar daftar dijalankan:", code)
	}

	// Menutup channel menghentikan prosesnya.
	session, err := j.conn().NewSession()
	if err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(dir, "hidup")
	script := `while :; do echo x >> "$F"; sleep 0.1; done`
	if runtime.GOOS == "windows" {
		script = `while ($true) { Add-Content $env:F x; Start-Sleep -Milliseconds 100 }`
	}
	data, _ := json.Marshal(map[string]any{"script": script, "env": map[string]string{"F": mark}})
	if err := session.Start("jentera-run " + string(data)); err != nil {
		t.Fatal(err)
	}
	size := func() int64 {
		if info, err := os.Stat(mark); err == nil {
			return info.Size()
		}
		return 0
	}
	eventually(t, "script berjalan", func() bool { return size() > 0 })
	_ = session.Close()
	eventually(t, "script berhenti", func() bool { before := size(); time.Sleep(time.Second); return size() == before })
}

func TestFiles(t *testing.T) {
	j := newJentera(t, "a")
	linked(t, j)
	client, err := sftp.NewClient(j.conn())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	if got, err := client.RealPath("."); err != nil || got != toWire(home()) {
		t.Errorf("home: %q, seharusnya %q, %v", got, toWire(home()), err)
	}
	dir := toWire(t.TempDir())
	for name, text := range map[string]string{"/lama.txt": "lama", "/baru.txt": "isi baru"} {
		f, err := client.Create(dir + name)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.WriteString(f, text)
		if err := errors.Join(err, f.Close()); err != nil {
			t.Fatal(err)
		}
	}
	// Cara backend menyimpan file: tulis ke file lain, lalu gantikan.
	if err := client.PosixRename(dir+"/baru.txt", dir+"/lama.txt"); err != nil {
		t.Fatal(err)
	}
	f, err := client.Open(dir + "/lama.txt")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	if err := errors.Join(err, f.Close()); err != nil || string(got) != "isi baru" { // file terbuka tidak bisa dipindah di Windows
		t.Errorf("%q %v", got, err)
	}
	if list, err := client.ReadDir(dir); err != nil || len(list) != 1 || list[0].Name() != "lama.txt" {
		t.Error(list, err)
	}
	if _, err := client.OpenFile(dir+"/lama.txt", os.O_CREATE|os.O_EXCL|os.O_WRONLY); err == nil {
		t.Error("O_EXCL menimpa file")
	}
	if err := client.Mkdir(dir + "/folder [1] é"); err != nil {
		t.Fatal(err)
	}
	if err := client.Rename(dir+"/lama.txt", dir+"/folder [1] é"); err == nil {
		t.Error("rename menimpa yang sudah ada")
	}
	if err := client.Rename(dir+"/lama.txt", dir+"/folder [1] é/isi.txt"); err != nil {
		t.Error(err)
	}
	if err := client.RemoveDirectory(dir + "/folder [1] é"); err == nil {
		t.Error("folder yang masih berisi terhapus")
	}
	if _, err := client.Lstat(dir + "/tidak/ada"); !errors.Is(err, os.ErrNotExist) {
		t.Error("path yang tidak ada:", err)
	}
	if info, err := client.Stat("/"); err != nil || !info.IsDir() {
		t.Error("akar:", info, err)
	}
	if runtime.GOOS == "windows" {
		testWindowsFiles(t, j, client, dir)
	}
}

// testWindowsFiles memeriksa hal yang berbeda di Windows. dir berisi "folder [1] é/isi.txt".
func testWindowsFiles(t *testing.T, j *jentera, client *sftp.Client, dir string) {
	drives, err := client.ReadDir("/")
	if err != nil || !slices.ContainsFunc(drives, func(i os.FileInfo) bool { return i.IsDir() && i.Name() == dir[1:3] }) {
		t.Errorf("drive %s tidak ada di %v: %v", dir[1:3], drives, err)
	}
	if _, err := client.Lstat("/Windows"); !errors.Is(err, os.ErrNotExist) {
		t.Error("path tanpa drive:", err)
	}

	for from, to := range map[string]string{"/folder [1] é": "/salinan", "/folder [1] é/isi.txt": "/salinan.txt"} {
		_, stderr, code := j.exec("jentera-run", map[string]any{
			"script": "$ErrorActionPreference = 'Stop'; Copy-Item -LiteralPath $env:DARI -Destination $env:KE -Recurse -Force",
			"env":    map[string]string{"DARI": fromWire(dir + from), "KE": fromWire(dir + to)}}, "")
		if code != 0 {
			t.Errorf("menyalin %s: %d %s", from, code, stderr)
		}
	}
	for _, name := range []string{"/salinan/isi.txt", "/salinan.txt"} {
		if got, err := os.ReadFile(fromWire(dir + name)); string(got) != "isi baru" {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}

	locked := dir + "/salinan.txt"
	if err := os.Chmod(fromWire(locked), 0o444); err != nil {
		t.Fatal(err)
	}
	if _, err := client.OpenFile(locked, os.O_WRONLY); !errors.Is(err, os.ErrPermission) {
		t.Error("file read-only:", err)
	}

	// pnpm memakai junction untuk isi node_modules.
	junction := dir + "/junction"
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", fromWire(junction), fromWire(dir+"/salinan")).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if info, err := client.Lstat(junction); err != nil || info.Mode().Type() != os.ModeSymlink {
		t.Error("junction:", info, err)
	}
	if target, err := client.ReadLink(junction); err != nil || !strings.EqualFold(target, dir+"/salinan") {
		t.Errorf("tujuan junction: %q %v", target, err)
	}
	if err := client.Remove(junction); err != nil {
		t.Error(err)
	}
	if _, err := client.Stat(dir + "/salinan/isi.txt"); err != nil {
		t.Error("menghapus junction ikut menghapus isinya:", err)
	}
}

func TestBuffer(t *testing.T) {
	var b buffer
	chunk := make([]byte, 100_000)
	for i := range 60 {
		chunk[0] = byte(i)
		b.write(chunk)
	}
	if b.end() != 6_000_000 || b.end()-b.start < maxBuffer || len(b.data) > 2*maxBuffer {
		t.Fatal(b.start, b.end())
	}
	if p, offset := b.read(5_900_000, 10); offset != 5_900_000 || len(p) != 10 || p[0] != 59 {
		t.Error(p, offset)
	}
	for _, gone := range []uint64{0, b.end() + 1} {
		if _, offset := b.read(gone, 10); offset != b.start {
			t.Error("offset yang tidak ada:", gone, offset)
		}
	}
	if p, offset := b.read(b.end(), 10); len(p) != 0 || offset != b.end() {
		t.Error(p, offset)
	}
}
