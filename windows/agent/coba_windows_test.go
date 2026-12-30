package agent

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// SEMENTARA: mencatat exit code PowerShell, dihapus sebelum merge.
func TestCoba(t *testing.T) {
	scripts := []string{
		"$ErrorActionPreference='Stop'; Get-Item C:\\tidakada; 'lanjut'",
		"throw 'x'",
		"1/0; 'lanjut'",
		"Get-Item C:\\tidakada; 'lanjut'",
		"Get-Item C:\\tidakada",
		"exit 5",
		"cmd /c exit 3; 'lanjut'",
		"cmd /c exit 3",
		"$input | % { \"<$_>\" }",
		"if (",
		"$ErrorActionPreference='Stop'; Copy-Item -LiteralPath C:\\tidakada -Destination C:\\x -Recurse -Force",
	}
	for i, script := range scripts {
		argv, cleanup, err := scriptArgv(script)
		if err != nil {
			t.Fatal(err)
		}
		file := argv[len(argv)-1]
		base := argv[:len(argv)-2]
		q := "'" + strings.ReplaceAll(file, "'", "''") + "'"
		for name, args := range map[string][]string{
			"file":    argv,
			"command": append(append([]string{}, base...), "-Command", "& "+q+"; exit $LASTEXITCODE"),
			"input":   append(append([]string{}, base...), "-Command", "$input | & "+q+"; exit $LASTEXITCODE"),
		} {
			var out, errs bytes.Buffer
			cmd := exec.Command(args[0], args[1:]...)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader("a\r\n"), &out, &errs
			_ = cmd.Run()
			t.Logf("%2d %-8s code=%d out=%q err=%.160q", i, name, cmd.ProcessState.ExitCode(), out.String(), errs.String())
		}
		cleanup()
	}
	_, err := os.Stat(filepath.Join(t.TempDir(), "x"))
	t.Log(err)
}
