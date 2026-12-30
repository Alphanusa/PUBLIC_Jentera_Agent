package agent

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"time"
)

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
	if (len(p.Argv) == 0) == (p.Script == "") {
		return s.fail(exitUsage, "isi argv atau script, salah satu")
	}
	dir, ok := s.directory(p.Cwd)
	if !ok {
		return exitNoDirectory
	}
	env := environment(p.Env, s.a.o.HelperDir)
	if p.Script != "" {
		argv, cleanup, err := scriptArgv(p.Script)
		if err != nil {
			return s.fail(exitFailed, "%v", err)
		}
		defer cleanup()
		p.Argv = argv
	}
	line, err := commandLine(p.Argv, dir, env)
	if err != nil {
		return s.fail(exitUnknown, "%v", err)
	}
	cmd := &exec.Cmd{Path: line.path, Args: line.args, Dir: dir, Env: env, Stdout: s.out, Stderr: s.errs}
	// Proses yang ditinggalkan di belakang tidak boleh menahan jawaban.
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return s.fail(exitFailed, "%v", err)
	}
	group, err := startGroup(cmd, line)
	if err != nil {
		return s.fail(exitFailed, "%v", err)
	}
	defer group.close()
	stop := context.AfterFunc(ctx, func() { _ = group.kill() })
	defer stop()
	go func() {
		_, _ = io.Copy(stdin, s.ch)
		_ = stdin.Close()
	}()
	err = cmd.Wait()
	if cmd.ProcessState == nil {
		return s.fail(exitFailed, "%v", err)
	}
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState.Success() {
		return s.fail(exitFailed, "%v", err)
	}
	return cmd.ProcessState.ExitCode()
}
