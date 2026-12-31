package agent

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// 正向 listen 模式（配置 l=true，由 Listen / ListenDll 接口生成的载荷）。
//
// 协议与反向模式对称但方向相反：服务端 Client.Add 作为拨号方并作为 encrypted-stream initiator
// （tcp/ws：AES-256-GCM，key=ASCII MD5-hex(salt)；kcp：Salsa20，key=salt 原文零补齐 32B，
// FEC 10/3，无独立 enc 层），agent 负责监听并在每条被接受的连接上完成"双握手"：
//
//	服务端: 写 32B MD5("4.9.3") → 读 版本帧 "4.9.3"
//	        → 再读 2 个版本帧 → 写 32B MD5("4.9.3") → 读 32B vkey
//	        → 校验（已注册客户端 MD5-hex(VerifyKey) 或首次参数 MD5-hex(vkey)）→ 写 4B "sucs"/"vkey"/"limi"
//	        → 读 4B 命令（conf / main / chan / file）
//	conf:  服务端写 1B 0x01 → 读 4B "conf" → 读 JSON 帧 → 注册 → 写 1B 0x01 + 16B 新 VerifyKey
//	main:  agent 周期性写 JSON 帧（心跳）；服务端 handleAgentMain 读取
//	chan:  同一套 mux（服务端为 mux server 端，agent 仍响应 OPEN/DATA 等）
//
// 连接角色选择（由 agent 决定命令）：未注册 → conf；已注册但 main 会话未建立 → main；
// 否则 → chan（后续每次 Client.Add 首条连接即可直接 chan）。

type listenState struct {
	cfg *Config

	mu         sync.Mutex
	key        string // 当前 VerifyKey 原文（conf 后由服务端下发）
	mainActive bool
	localIP    string // 最近一次接入连接推断的本端 IP（上报 LocalIP 用）
}

func (s *listenState) setLocalIP(ip string) {
	if ip == "" {
		return
	}
	s.mu.Lock()
	s.localIP = ip
	s.mu.Unlock()
}

func (s *listenState) getLocalIP() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.localIP
}

func (s *listenState) currentKey() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key != "" {
		return s.key
	}
	return s.cfg.Vkey
}

func (s *listenState) setKey(k string) {
	s.mu.Lock()
	s.key = k
	s.mu.Unlock()
}

func (s *listenState) nextCommand() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key == "" {
		return "conf"
	}
	if !s.mainActive {
		s.mainActive = true
		return "main"
	}
	return "chan"
}

func (s *listenState) releaseMain() {
	s.mu.Lock()
	s.mainActive = false
	s.mu.Unlock()
}

func runListenMode(cfg *Config) error {
	st := &listenState{cfg: cfg}
	if cfg.E {
		if names, err := startEBPFForListen(cfg.Server); err != nil {
			dbg("ebpf xdp start failed: %v", err)
		} else {
			dbg("ebpf xdp attached on %v", names)
		}
	}
	return runListenProtocolLoop(cfg, st)
}

// wsAccept 在普通 TCP 连接上完成 WebSocket 服务端握手（不校验路径），返回包装了缓冲读取源的加密流。
func wsAccept(c net.Conn, salt string) (streamConn, error) {
	br := bufio.NewReaderSize(c, 0x8000)
	req, err := http.ReadRequest(br)
	if err != nil {
		return nil, err
	}
	key := req.Header.Get("Sec-WebSocket-Key")
	if key == "" || !strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
		_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n"))
		return nil, errors.New("not a websocket upgrade")
	}
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := c.Write([]byte(resp)); err != nil {
		return nil, err
	}
	return newEncConn(c, br, salt, false)
}

// handleListenConn 在一条被服务端拨入的连接上完成 listen 模式握手并按其命令处理。
func handleListenConn(conn streamConn, st *listenState) {
	st.setLocalIP(localIPForConn(conn))
	br := bufio.NewReaderSize(conn, 0x10000)
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	fail := func(format string, args ...any) {
		dbg("listen handshake: "+format, args...)
		_ = conn.Close()
	}

	// 1) 读服务端首个 32B hello digest，回 3 个版本帧
	hello := make([]byte, 32)
	if _, err := io.ReadFull(br, hello); err != nil {
		fail("read hello: %v", err)
		return
	}
	if string(hello) != md5HexString(agentProtoVersion) {
		fail("bad hello digest")
		return
	}
	for i := 0; i < 3; i++ {
		if err := writeProtoFrame(conn, []byte(agentProtoVersion)); err != nil {
			fail("write version frame: %v", err)
			return
		}
	}
	// 2) 读服务端第二个 hello，回 32B vkey
	if _, err := io.ReadFull(br, hello); err != nil {
		fail("read hello2: %v", err)
		return
	}
	if string(hello) != md5HexString(agentProtoVersion) {
		fail("bad hello2 digest")
		return
	}
	if _, err := conn.Write([]byte(md5HexString(st.currentKey()))); err != nil {
		fail("write vkey: %v", err)
		return
	}
	status := make([]byte, 4)
	if _, err := io.ReadFull(br, status); err != nil {
		fail("read status: %v", err)
		return
	}
	switch string(status) {
	case "sucs":
	case "vkey":
		fail("server rejected vkey")
		return
	case "limi":
		fail("license limit")
		return
	default:
		fail("unexpected status %q", string(status))
		return
	}
	// 3) 由 agent 决定本条连接的角色
	cmd := st.nextCommand()
	if _, err := conn.Write([]byte(cmd)); err != nil {
		if cmd == "main" {
			st.releaseMain()
		}
		fail("write cmd: %v", err)
		return
	}
	_ = conn.SetDeadline(time.Time{})
	switch cmd {
	case "conf":
		handleListenConf(conn, br, st)
	case "main":
		handleListenMain(conn, br, st)
	case "chan":
		handleListenMux(conn, br)
	}
}

func handleListenConf(conn streamConn, br *bufio.Reader, st *listenState) {
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	ack := make([]byte, 1)
	if _, err := io.ReadFull(br, ack); err != nil || ack[0] != 1 {
		dbg("listen conf: first ack err=%v ack=%v", err, ack)
		_ = conn.Close()
		return
	}
	if _, err := conn.Write([]byte("conf")); err != nil {
		_ = conn.Close()
		return
	}
	body, err := json.Marshal(buildConfClientWithIP(st.cfg, st.getLocalIP()))
	if err != nil {
		_ = conn.Close()
		return
	}
	if err := writeProtoFrame(conn, body); err != nil {
		_ = conn.Close()
		return
	}
	if _, err := io.ReadFull(br, ack); err != nil || ack[0] != 1 {
		dbg("listen conf: register ack err=%v ack=%v", err, ack)
		_ = conn.Close()
		return
	}
	key := make([]byte, 16)
	if _, err := io.ReadFull(br, key); err != nil {
		dbg("listen conf: read key: %v", err)
		_ = conn.Close()
		return
	}
	st.setKey(string(key))
	dbg("listen conf registered, new key=%s", string(key))
	_ = conn.Close()
}

func handleListenMain(conn streamConn, br *bufio.Reader, st *listenState) {
	defer func() {
		st.releaseMain()
		_ = conn.Close()
		dbg("listen main disconnected")
	}()
	dbg("listen main connected")
	// 服务端 handleAgentMain 只读帧（不写数据）；读到错误说明连接已断。
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 1024)
		for {
			if _, err := br.Read(buf); err != nil {
				done <- err
				return
			}
		}
	}()
	sendReport := func() error {
		payload, err := json.Marshal(buildConfClientWithIP(st.cfg, st.getLocalIP()))
		if err != nil {
			return err
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		err = writeProtoFrame(conn, payload)
		_ = conn.SetDeadline(time.Time{})
		return err
	}
	if err := sendReport(); err != nil {
		return
	}
	hb := time.NewTicker(time.Duration(st.cfg.H) * time.Second)
	defer hb.Stop()
	for {
		select {
		case <-done:
			return
		case <-exitCh:
			return
		case <-hb.C:
			if err := sendReport(); err != nil {
				return
			}
		}
	}
}

func handleListenMux(conn streamConn, br *bufio.Reader) {
	dbg("listen mux connected")
	m := newMuxSession(conn, br)
	err := m.serve()
	dbg("listen mux ended: %v", err)
	_ = conn.Close()
}
