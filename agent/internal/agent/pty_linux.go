//go:build linux

package agent

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

const (
	ioctlTIOCSPTLCK = 0x40045431
	ioctlTIOCGPTN   = 0x80045430
	ioctlTIOCSWINSZ = 0x5414
)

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

func startPTYShell() (shellIO, error) {
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	var unlock int32
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, ptmx.Fd(), uintptr(ioctlTIOCSPTLCK), uintptr(unsafe.Pointer(&unlock))); e != 0 {
		_ = ptmx.Close()
		return nil, e
	}
	var n uint32
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, ptmx.Fd(), uintptr(ioctlTIOCGPTN), uintptr(unsafe.Pointer(&n))); e != 0 {
		_ = ptmx.Close()
		return nil, e
	}
	slaveName := fmt.Sprintf("/dev/pts/%d", n)
	slave, err := os.OpenFile(slaveName, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		_ = ptmx.Close()
		return nil, err
	}
	// 与原版默认窗口尺寸对齐（实测原版 stty size 为 36 150），避免 vim/top 等全屏程序拿到 0x0。
	ws := struct{ Row, Col, Xpixel, Ypixel uint16 }{Row: 36, Col: 150}
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, ptmx.Fd(), uintptr(ioctlTIOCSWINSZ), uintptr(unsafe.Pointer(&ws))); e != 0 {
		_ = slave.Close()
		_ = ptmx.Close()
		return nil, e
	}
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
