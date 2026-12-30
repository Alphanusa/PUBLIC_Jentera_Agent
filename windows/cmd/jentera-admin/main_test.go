//go:build windows

package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestTail(t *testing.T) {
	for line, want := range map[string]string{
		`jentera-admin`:                                "",
		`jentera-admin  choco install -y`:              "choco install -y",
		`"C:\Program Files\jentera-admin.exe" a "b c"`: `a "b c"`,
		`"C:\Program Files\jentera-admin.exe"`:         "",
	} {
		if got := tail(line); got != want {
			t.Errorf("%s: %q", line, got)
		}
	}
}

// Popup UAC tidak bisa dijawab di CI. Tes ini hanya berjalan kalau prosesnya sudah
// Administrator, sehingga Windows tidak bertanya.
func TestRun(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("butuh Administrator")
	}
	exe := filepath.Join(t.TempDir(), "jentera-admin.exe")
	if out, err := exec.Command("go", "build", "-o", exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, c := range []struct {
		line, want string
		code       int
	}{
		{`echo satu & echo "dua & tiga" & cd & exit 7`, "satu \r\n\"dua & tiga\" \r\nC:\\Windows\\system32\r\n", 7},
		{`echo gagal 1>&2 & exit 0`, "gagal  \r\n", 0},
		{`powershell -NoProfile -Command "'héllo ✓'"`, "héllo ✓\r\n", 0},
		{`echo )`, "", 1},
	} {
		cmd := exec.Command(exe)
		cmd.SysProcAttr = &windows.SysProcAttr{CmdLine: `"` + exe + `" ` + c.line}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if cmd.ProcessState == nil {
			t.Fatal(err)
		}
		if got := string(out); !strings.EqualFold(got, c.want) || cmd.ProcessState.ExitCode() != c.code {
			t.Errorf("%s\noutput %q, seharusnya %q\nexit code %d, seharusnya %d\n%s", c.line, got, c.want, cmd.ProcessState.ExitCode(), c.code, stderr.String())
		}
	}
}
