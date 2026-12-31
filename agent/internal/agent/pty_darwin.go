//go:build darwin

package agent

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

// macOS 交互式终端：与 Linux 一致使用真 PTY（/dev/ptmx + TIOCPTYGNAME/TIOCPTYGRANT/TIOCPTYUNLK），
// 不再走普通管道；初始窗口尺寸与原版默认 36x150 对齐。
type ptyShell struct {
	ptmx *os.File
	cmd  *exec.Cmd
}

func (p *ptyShell) Read(b []byte) (int, error)  { return p.ptmx.Read(b) }
func (p *ptyShell) Write(b []byte) (int, error) { return p.ptmx.Write(b) }
func (p *ptyShell) Close() {
	if p.ptmx != nil {
		_ = p.ptmx.Close()
		p.ptmx = nil
	}
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
		_, _ = p.cmd.Process.Wait()
		p.cmd = nil
	}
}

func darwinPtyIoctl(fd uintptr, req uintptr, arg unsafe.Pointer) error {
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg))
	if e != 0 {
		return e
	}
	return nil
}

func startPTYShell() (shellIO, error) {
	pfd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	ptmx := os.NewFile(uintptr(pfd), "/dev/ptmx")

	nameBuf := make([]byte, 128)
	if err := darwinPtyIoctl(ptmx.Fd(), syscall.TIOCPTYGNAME, unsafe.Pointer(&nameBuf[0])); err != nil {
		_ = ptmx.Close()
		return nil, err
	}
	end := 0
	for end < len(nameBuf) && nameBuf[end] != 0 {
		end++
	}
	if end == 0 || end >= len(nameBuf) {
		_ = ptmx.Close()
		return nil, errors.New("invalid TIOCPTYGNAME slave name")
	}
	slaveName := string(nameBuf[:end])

	if err := darwinPtyIoctl(ptmx.Fd(), syscall.TIOCPTYGRANT, nil); err != nil {
		_ = ptmx.Close()
		return nil, err
	}
	if err := darwinPtyIoctl(ptmx.Fd(), syscall.TIOCPTYUNLK, nil); err != nil {
		_ = ptmx.Close()
		return nil, err
	}

	slave, err := os.OpenFile(slaveName, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		_ = ptmx.Close()
		return nil, err
	}
	ws := struct{ Row, Col, Xpixel, Ypixel uint16 }{Row: 36, Col: 150}
	_ = darwinPtyIoctl(ptmx.Fd(), syscall.TIOCSWINSZ, unsafe.Pointer(&ws))

	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	cmd := exec.Command(shell, "-i")
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		_ = ptmx.Close()
		return nil, err
	}
	_ = slave.Close()
	return &ptyShell{ptmx: ptmx, cmd: cmd}, nil
}
