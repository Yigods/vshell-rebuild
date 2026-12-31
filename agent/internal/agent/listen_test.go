package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"testing"
	"time"
)

func TestListenStateCommandSequence(t *testing.T) {
	st := &listenState{cfg: &Config{Vkey: "vk"}}
	if got := st.nextCommand(); got != "conf" {
		t.Fatalf("want conf, got %s", got)
	}
	st.setKey("0123456789abcdef")
	if got := st.nextCommand(); got != "main" {
		t.Fatalf("want main, got %s", got)
	}
	if got := st.nextCommand(); got != "chan" {
		t.Fatalf("want chan, got %s", got)
	}
	st.releaseMain()
	if got := st.nextCommand(); got != "main" {
		t.Fatalf("after release want main, got %s", got)
	}
	if st.currentKey() != "0123456789abcdef" {
		t.Fatalf("bad key %s", st.currentKey())
	}
}

// fakeServer 模拟 Client.Add 的 dialLinkOnce 握手（不加密，直接对明文 stream）。
func fakeServerHandshake(t *testing.T, c net.Conn, cmdWant string) {
	t.Helper()
	hello := []byte(md5HexString(agentProtoVersion))
	// 1) 写 hello，读一个版本帧，再读两个版本帧
	if _, err := c.Write(hello); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	for i := 0; i < 3; i++ {
		b, err := readProtoFrame(br)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != agentProtoVersion {
			t.Fatalf("bad version frame %q", b)
		}
	}
	if _, err := c.Write(hello); err != nil {
		t.Fatal(err)
	}
	vkey := make([]byte, 32)
	if _, err := br.Read(vkey); err != nil {
		t.Fatal(err)
	}
	if string(vkey) != md5HexString("vk") {
		t.Fatalf("bad vkey %q", vkey)
	}
	if _, err := c.Write([]byte("sucs")); err != nil {
		t.Fatal(err)
	}
	cmd := make([]byte, 4)
	if _, err := br.Read(cmd); err != nil {
		t.Fatal(err)
	}
	if string(cmd) != cmdWant {
		t.Fatalf("cmd want %s got %q", cmdWant, cmd)
	}
}

func TestHandleListenConfFlow(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	st := &listenState{cfg: &Config{Vkey: "vk", L: true, Server: "0.0.0.0:1", Type: "tcp", H: 10, D: 30}}
	go handleListenConn(c2, st)
	// 服务端侧：握手 → cmd conf → 写 ack → 读 "conf" → 读 JSON 帧 → 写 ack + key
	hello := []byte(md5HexString(agentProtoVersion))
	c1.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c1.Write(hello); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c1)
	for i := 0; i < 3; i++ {
		if _, err := readProtoFrame(br); err != nil {
			t.Fatal(err)
		}
	}
	c1.Write(hello)
	vk := make([]byte, 32)
	if _, err := br.Read(vk); err != nil {
		t.Fatal(err)
	}
	c1.Write([]byte("sucs"))
	cmd := make([]byte, 4)
	if _, err := br.Read(cmd); err != nil || string(cmd) != "conf" {
		t.Fatalf("cmd=%q err=%v", cmd, err)
	}
	c1.Write([]byte{1})
	cmd2 := make([]byte, 4)
	if _, err := br.Read(cmd2); err != nil || string(cmd2) != "conf" {
		t.Fatalf("cmd2=%q err=%v", cmd2, err)
	}
	raw, err := readProtoFrame(br)
	if err != nil {
		t.Fatal(err)
	}
	var cj map[string]any
	if err := json.Unmarshal(raw, &cj); err != nil {
		t.Fatal(err)
	}
	c1.Write([]byte{1})
	c1.Write([]byte("0123456789abcdef"))
	// agent 应保存新 key
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st.mu.Lock()
		k := st.key
		st.mu.Unlock()
		if k == "0123456789abcdef" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("agent key not updated")
}

func TestWSHandshakeResponse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		wsAccept(c, "salt")
	}()
	c, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	key := "dGhlIHNhbXBsZSBub25jZQ=="
	req := "GET /any HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: " + key + "\r\nSec-WebSocket-Version: 13\r\n\r\n"
	c.Write([]byte(req))
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil || !bytes.Contains([]byte(line), []byte("101")) {
		t.Fatalf("status %q err=%v", line, err)
	}
	if !bytes.Contains([]byte(line), []byte("101")) {
		t.Fatalf("not 101: %s", line)
	}
	found := false
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			break
		}
		if l == "\r\n" {
			break
		}
		if bytes.Contains([]byte(l), []byte("s3pPLMBiTxaQ9kYGzzhZRbK+xOo=")) {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing expected Sec-WebSocket-Accept header")
	}
}

var _ = fakeServerHandshake
