//go:build windows

package agent

import (
	"strings"
	"testing"
	"time"
)

// TestWindowsConPTYTerminal 验证交互式终端：输出 UTF-8 + ANSI 序列、中文输入回显、退出后流结束。
func TestWindowsConPTYTerminal(t *testing.T) {
	sh, err := startPTYShell()
	if err != nil {
		t.Fatalf("startPTYShell: %v", err)
	}
	defer sh.Close()
	var all []byte
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, err := sh.Read(buf)
			if n > 0 {
				all = append(all, buf[:n]...)
			}
			if err != nil {
				return
			}
		}
	}()
	time.Sleep(700 * time.Millisecond)
	if _, err := sh.Write([]byte("echo conpty_中文测试\r\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(string(all), "conpty_中文测试") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	s := string(all)
	if !strings.Contains(s, "conpty_中文测试") {
		t.Fatalf("not echoed, got %q", s)
	}
	if strings.Contains(s, "\uFFFD") {
		t.Fatalf("invalid utf8 in output: %q", s)
	}
	if conPtyAvailable() && !strings.Contains(s, "\x1b[") {
		t.Fatalf("expected ANSI VT sequences from ConPTY, got %q", s)
	}
	// exit 后子进程退出，Read 应因伪控制台关闭而结束。
	sh.Write([]byte("exit\r\n"))
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("read loop did not finish after exit")
	}
}
