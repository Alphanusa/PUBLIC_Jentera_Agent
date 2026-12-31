package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

// Command adalah program atau script yang dijalankan tanpa terminal. Isi Argv atau Script,
// salah satu. Script berisi teks PowerShell, atau teks sh di Linux.
type Command struct {
	Argv   []string
	Script string
	Dir    string // kosong berarti home
	Env    map[string]string
	Stdin  io.Reader // boleh nil
	Stdout io.Writer
	Stderr io.Writer
}

// Run menjalankan command seperti saat Jentera memintanya, dengan PATH yang sama, dan
// mengembalikan exit code-nya. Kegagalan menjalankannya dijelaskan di Stderr. Saat ctx
// berakhir, command dan semua yang dibukanya dihentikan.
func (a *Agent) Run(ctx context.Context, c Command) int {
	fail := func(code int, format string, args ...any) int {
		_, _ = fmt.Fprintf(c.Stderr, format+"\n", args...)
		return code
	}
	if (len(c.Argv) == 0) == (c.Script == "") {
		return fail(exitUsage, "isi argv atau script, salah satu")
	}
	if c.Dir == "" {
		c.Dir = home()
	}
	if info, err := os.Stat(c.Dir); err != nil || !info.IsDir() {
		return fail(exitNoDirectory, "folder tidak ada: %s", c.Dir)
	}
	env := environment(c.Env, a.o.HelperDir)
	if c.Script != "" {
		argv, cleanup, err := scriptArgv(c.Script)
		if err != nil {
			return fail(exitFailed, "%v", err)
		}
		defer cleanup()
		c.Argv = argv
	}
	line, err := commandLine(c.Argv, c.Dir, env)
	if err != nil {
		return fail(exitUnknown, "%v", err)
	}
	cmd := &exec.Cmd{Path: line.path, Args: line.args, Dir: c.Dir, Env: env, Stdout: c.Stdout, Stderr: c.Stderr}
	// Proses yang ditinggalkan di belakang tidak boleh menahan jawaban.
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fail(exitFailed, "%v", err)
	}
	group, err := startGroup(cmd, line)
	if err != nil {
		return fail(exitFailed, "%v", err)
	}
	defer group.close()
	stop := context.AfterFunc(ctx, func() { _ = group.kill() })
	defer stop()
	go func() {
		if c.Stdin != nil {
			_, _ = io.Copy(stdin, c.Stdin)
		}
		_ = stdin.Close()
	}()
	err = cmd.Wait()
	if cmd.ProcessState == nil {
		return fail(exitFailed, "%v", err)
	}
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState.Success() {
		return fail(exitFailed, "%v", err)
	}
	return exitCode(cmd.ProcessState)
}

// run menjalankan command tanpa terminal, misalnya dari MCP.
func (s *session) run(ctx context.Context, params []byte) int {
	var p struct {
		Argv   []string          `json:"argv"`
		Script string            `json:"script"`
		Cwd    string            `json:"cwd"`
		Env    map[string]string `json:"env"`
	}
	if !s.parse(params, &p) {
		return exitUsage
	}
	c := Command{Argv: p.Argv, Script: p.Script, Env: p.Env, Stdin: s.ch, Stdout: s.out, Stderr: s.errs}
	if p.Cwd != "" {
		c.Dir = fromWire(p.Cwd)
	}
	return s.a.Run(ctx, c)
}
