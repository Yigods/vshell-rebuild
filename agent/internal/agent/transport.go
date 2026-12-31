package agent

import (
	"bufio"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const dialTimeout = 10 * time.Second

// streamConn 是各传输（encConn/kcpSession）共同满足的流接口。
type streamConn interface {
	Read([]byte) (int, error)
	Write([]byte) (int, error)
	Close() error
	SetDeadline(time.Time) error
}

func normalizeHostPort(server, defPort string) string {
	if strings.Contains(server, "://") {
		if u, err := url.Parse(server); err == nil && u.Host != "" {
			server = u.Host
		}
	}
	if _, _, err := net.SplitHostPort(server); err != nil {
		return net.JoinHostPort(strings.Trim(server, "[]"), defPort)
	}
	return server
}

// dialWS 建立 WebSocket 升级握手（101 后直接是本协议的 encrypted-stream，不走 WS 帧）。
// 支持 ws://、wss://（TLS，兼容自签证书）以及裸 host:port（默认 ws://），支持经 HTTP/SOCKS5 代理。
func dialWS(server, salt, proxyStr string) (streamConn, error) {
	raw := strings.TrimSpace(server)
	if !strings.Contains(raw, "://") {
		raw = "ws://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("bad ws addr %q", server)
	}
	isTLS := strings.EqualFold(u.Scheme, "wss")
	defPort := "80"
	if isTLS {
		defPort = "443"
	}
	addr := normalizeHostPort(u.Host, defPort)
	conn, err := dialTCPWithProxy(addr, proxyStr, dialTimeout)
	if err != nil {
		return nil, err
	}
	if isTLS {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: u.Hostname(), InsecureSkipVerify: true})
		_ = conn.SetDeadline(time.Now().Add(dialTimeout))
		if err := tlsConn.Handshake(); err != nil {
			_ = conn.Close()
			return nil, err
		}
		_ = conn.SetDeadline(time.Time{})
		conn = tlsConn
	}
	return upgradeWSOver(conn, u, salt)
}

func upgradeWSOver(conn net.Conn, u *url.URL, salt string) (streamConn, error) {
	_ = conn.SetDeadline(time.Now().Add(dialTimeout))
	host := u.Host
	var kb [16]byte
	_, _ = rand.Read(kb[:])
	key := base64.StdEncoding.EncodeToString(kb[:])
	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\nUser-Agent: Mozilla/5.0\r\n\r\n", path, host, key)
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReaderSize(conn, 0x8000)
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("ws upgrade status %d", resp.StatusCode)
	}
	_ = conn.SetDeadline(time.Time{})
	return newEncConn(conn, br, salt, true)
}

// dialKCP 创建 KCP 客户端会话（FEC 150/3、AES(md5hex(salt))，与 listener 的 kcp-go 参数一致）。
func dialKCP(server, salt string) (streamConn, error) {
	raddr, err := net.ResolveUDPAddr("udp", normalizeHostPort(server, "80"))
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenPacket("udp", "0.0.0.0:0")
	if err != nil {
		return nil, err
	}
	var cb [4]byte
	_, _ = rand.Read(cb[:])
	conv := uint32(cb[0]) | uint32(cb[1])<<8 | uint32(cb[2])<<16 | uint32(cb[3])<<24
	if conv == 0 || conv == 0xffffffff {
		conv = 0x12345678
	}
	block, err := newKCPBlockCrypt([]byte(md5HexString(salt)))
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	s := newKCPSession(conv, kcpRemoteDiagShards, kcpRemoteParityShards, nil, conn, true, raddr, block)
	s.mu.Lock()
	s.kcp.SetMtu(1400 - s.headerSize)
	s.mu.Unlock()
	s.SetStreamMode(true)
	s.SetWindowSize(1024, 1024)
	s.SetNoDelay(1, 10, 2, 1)
	s.SetACKNoDelay(true)
	s.SetWriteDelay(false)
	return s, nil
}
