package tunnel

import (
	"bytes"
	"net"
	"testing"
	"time"
)

// socks5 协商：无认证问候 → cmd=1 CONNECT → 回 onOpen 后发成功应答，host/port 解析正确。
func TestSocks5HandshakeConnect(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	done := make(chan struct{})
	var host string
	var open func()
	var err error
	var pc *net.UDPConn
	go func() {
		host, open, pc, _, err = socks5Handshake(c1, "", "")
		if pc != nil {
			pc.Close()
		}
		if open != nil {
			open()
		}
		close(done)
	}()
	// greeting: VER=5 NM=1 METHOD=0
	if _, err := c2.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2)
	if _, err := c2.Read(buf); err != nil || !bytes.Equal(buf, []byte{5, 0}) {
		t.Fatalf("greeting reply=%v err=%v", buf, err)
	}
	// CONNECT 127.0.0.1:8080
	req := []byte{5, 1, 0, 1, 127, 0, 0, 1, 0x1f, 0x90}
	if _, err := c2.Write(req); err != nil {
		t.Fatal(err)
	}
	rep := make([]byte, 10)
	c2.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := c2.Read(rep); err != nil {
		t.Fatal(err)
	}
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if host != "127.0.0.1:8080" {
		t.Fatalf("host=%q", host)
	}
	if rep[0] != 5 || rep[1] != 0 || rep[3] != 1 {
		t.Fatalf("reply=% X", rep)
	}
}

// cmd=2 BIND：官方不回包、把连接读到 EOF 再返回 bad proxy（不得 panic/写响应）。
func TestSocks5HandshakeBindNoReply(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	done := make(chan error, 1)
	go func() {
		_, _, _, _, err := socks5Handshake(c1, "", "")
		done <- err
	}()
	_, _ = c2.Write([]byte{5, 1, 0})
	rd := make([]byte, 2)
	if _, err := c2.Read(rd); err != nil {
		t.Fatal(err)
	}
	_, _ = c2.Write([]byte{5, 2, 0, 1, 127, 0, 0, 1, 0, 0})
	// 不应收到任何字节
	c2.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	nbuf := make([]byte, 16)
	if n, err := c2.Read(nbuf); err == nil && n > 0 {
		t.Fatalf("BIND should not reply, got % X", nbuf[:n])
	}
	c2.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handshake did not finish after close")
	}
}

// 配了 user/pass 时必须走 RFC1929 认证。
func TestSocks5HandshakeAuth(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	got := make(chan error, 1)
	go func() {
		_, _, _, _, err := socks5Handshake(c1, "u", "p")
		got <- err
	}()
	_, _ = c2.Write([]byte{5, 1, 0})
	rd := make([]byte, 2)
	if _, err := c2.Read(rd); err != nil || !bytes.Equal(rd, []byte{5, 2}) {
		t.Fatalf("auth method reply=%v err=%v", rd, err)
	}
	_, _ = c2.Write([]byte{1, 1, 'u', 1, 'p'})
	if _, err := c2.Read(rd); err != nil || !bytes.Equal(rd, []byte{1, 0}) {
		t.Fatalf("auth reply=%v err=%v", rd, err)
	}
	// 给一个不支持的 cmd=9，应回 rep=7 并关闭
	_, _ = c2.Write([]byte{5, 9, 0})
	rep := make([]byte, 10)
	if _, err := c2.Read(rep); err != nil {
		t.Fatal(err)
	}
	if rep[0] != 5 || rep[1] != 7 {
		t.Fatalf("bad cmd reply=% X", rep)
	}
	<-got
}
