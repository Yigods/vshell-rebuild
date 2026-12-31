//go:build !linux && !windows && !darwin

package agent

import (
	"errors"
	"io"
	"os/exec"
)

type pipeShell struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser
	cmd    *exec.Cmd
}

func (p *pipeShell) Read(b []byte) (int, error)  { return p.stdout.Read(b) }
func (p *pipeShell) Write(b []byte) (int, error) { return p.stdin.Write(b) }
func (p *pipeShell) Close() {
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
	if p.stdout != nil {
		_ = p.stdout.Close()
	}
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
		_, _ = p.cmd.Process.Wait()
	}
}

func startPTYShell() (shellIO, error) {
	cmd := exec.Command("/bin/sh")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &pipeShell{stdin: in, stdout: out, cmd: cmd}, nil
}

var _ = errors.New
