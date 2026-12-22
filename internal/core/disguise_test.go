package core

import (
	"io"
	"net"
	"strings"
	"testing"
)

// HTTP 探针（GET / POST）→ 回 717 字节的假 nginx 页（头 80 + 正文 637）并关连接。
func TestSniffDisguiseHTTP(t *testing.T) {
	c1, c2 := net.Pipe()
	done := make(chan []byte, 1)
	go func() {
		_, _ = c2.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
		b, _ := io.ReadAll(c2)
		done <- b
	}()
	if _, ok := sniffDisguise(c1); ok {
		t.Fatal("HTTP 探针应该被吃掉，不该往下走 core 握手")
	}
	got := <-done
	if len(got) != 717 {
		t.Fatalf("假页面长度 = %d，期望 717", len(got))
	}
	if !strings.HasPrefix(string(got), "HTTP/1.1 200 OK\r\nContent-Type: text/html; charset=utf-8\r\nContent-Length: 637\r\n\r\n") {
		t.Fatalf("响应头不对: %q", string(got[:80]))
	}
	if len(disguiseBody) != 637 || !strings.HasPrefix(disguiseBody, "<!DOCTYPE html>") {
		t.Fatalf("页面正文长度 = %d", len(disguiseBody))
	}
}

// 非 HTTP（比如真客户端的加密帧）→ 6 个字节要原样塞回去，不能丢。
func TestSniffDisguiseReplay(t *testing.T) {
	c1, c2 := net.Pipe()
	go func() { _, _ = c2.Write([]byte("abcdefghij")) }()
	nc, ok := sniffDisguise(c1)
	if !ok {
		t.Fatal("非 HTTP 不该被吃掉")
	}
	buf := make([]byte, 10)
	if _, err := io.ReadFull(nc, buf); err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if string(buf) != "abcdefghij" {
		t.Fatalf("塞回去的字节不对: %q", string(buf))
	}
	_ = nc.Close()
	_ = c2.Close()
}

func TestIsHTTPProbe(t *testing.T) {
	cases := map[string]bool{
		"GET / ":                   true,
		"POST /":                   true,
		"GET /":                    true,
		"get / ":                   false,
		"HEAD /":                   false,
		"PUT / ":                   false,
		"OPTIONS":                  false,
		"\x25\x00\x00\x00\x4a\x79": false,
	}
	for s, want := range cases {
		if got := isHTTPProbe([]byte(s)); got != want {
			t.Errorf("isHTTPProbe(%q) = %v, want %v", s, got, want)
		}
	}
}

// ws 的 upgradeWS 在非 Upgrade 的 HTTP 请求上回同一个假页面。
func TestUpgradeWSDisguise(t *testing.T) {
	c1, c2 := net.Pipe()
	done := make(chan []byte, 1)
	go func() {
		_, _ = c2.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
		b, _ := io.ReadAll(c2)
		done <- b
	}()
	if _, err := upgradeWS(c1); err != errDisguise {
		t.Fatalf("应该走伪装分支，err = %v", err)
	}
	got := <-done
	if len(got) != 717 {
		t.Fatalf("假页面长度 = %d，期望 717", len(got))
	}
}
