package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPkexec(t *testing.T) {
	dir := t.TempDir()
	program := filepath.Join(dir, "jentera-admin")
	if out, err := exec.Command("go", "build", "-o", program, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	run := func(args ...string) (string, int) {
		cmd := exec.Command(program, args...)
		cmd.Env = []string{"PATH=" + dir}
		out, err := cmd.Output()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out)), cmd.ProcessState.ExitCode()
	}
	if _, code := run("id"); code != 1 {
		t.Error("exit code tanpa pkexec:", code)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkexec"), []byte("#!/bin/sh\necho \"$# $*\"\nexit 126\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Tanpa --disable-internal-agent, password bisa diminta di terminal yang terlihat di Jentera.
	if out, code := run("sh", "-c", "echo a b"); out != "4 --disable-internal-agent sh -c echo a b" || code != 126 {
		t.Errorf("%q %d", out, code)
	}
	for _, args := range [][]string{nil, {""}, {"--user", "lain", "id"}} {
		if out, code := run(args...); out != "" || code != 64 {
			t.Errorf("%q: %q %d", args, out, code)
		}
	}
}
