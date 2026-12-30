package agent

import "testing"

// SEMENTARA: mencari penyebab Copy-Item gagal dengan exit code 0, dihapus sebelum merge.
func TestCoba(t *testing.T) {
	j := newJentera(t, "a")
	linked(t, j)
	for _, from := range []string{`C:\tidakada`, `C:\tidak é`, `C:\tidak [1]`, `C:\tidak [1`, `C:\tidak*`} {
		for _, command := range []string{"Copy-Item -LiteralPath $env:DARI -Destination C:\\x -Recurse -Force", "Get-Item -LiteralPath $env:DARI"} {
			out, stderr, code := j.exec("jentera-run", map[string]any{"script": "$ErrorActionPreference = 'Stop'; " + command, "env": map[string]string{"DARI": from}}, "")
			t.Logf("%-14s %.12s code=%d out=%q err=%.90q", from, command, code, out, stderr)
		}
	}
}
