package agent

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// dialTCPWithProxy 直连 targetAddr，或经 proxyStr（http:// 或 socks5://，支持用户名密码认证）建立底层 TCP 连接。
// 返回的 net.Conn 的 Read 会先消费代理握手阶段预读进 bufio.Reader 的字节，因此调用方直接把该 conn 交给
// TLS / HTTP Upgrade / encrypted-stream 即可，不会丢字节。
func dialTCPWithProxy(targetAddr, proxyStr string, timeout time.Duration) (net.Conn, error) {
	if timeout <= 0 {
		timeout = dialTimeout
	}
	proxyStr = strings.TrimSpace(proxyStr)
	if proxyStr == "" {
		conn, err := net.DialTimeout("tcp", targetAddr, timeout)
		if err != nil {
			return nil, err
		}
		_ = conn.SetDeadline(time.Now().Add(timeout))
		return conn, nil
	}
	rawProxy := proxyStr
	if !strings.Contains(rawProxy, "://") {
		rawProxy = "http://" + rawProxy
	}
	u, err := url.Parse(rawProxy)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("bad proxy url %q", proxyStr)
	}
	scheme := strings.ToLower(u.Scheme)
	proxyAddr := normalizeHostPort(u.Host, defaultProxyPort(scheme))

	conn, err := net.DialTimeout("tcp", proxyAddr, timeout)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))

	switch scheme {
	case "http":
		return dialHTTPConnect(conn, targetAddr, u)
	case "socks5", "socks5h":
		return dialSOCKS5(conn, targetAddr, u)
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("unsupported proxy scheme %q", scheme)
	}
}

func defaultProxyPort(scheme string) string {
	if scheme == "http" {
		return "8080"
	}
	return "1080"
}

// dialHTTPConnect 通过 HTTP CONNECT 打通隧道（支持 Basic 代理认证）。
func dialHTTPConnect(conn net.Conn, targetAddr string, u *url.URL) (net.Conn, error) {
	var b bytes.Buffer
	fmt.Fprintf(&b, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", targetAddr, targetAddr)
	if u.User != nil {
		user := u.User.Username()
		pass, _ := u.User.Password()
		cred := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
		fmt.Fprintf(&b, "Proxy-Authorization: Basic %s\r\n", cred)
	}
	b.WriteString("\r\n")
	if _, err := conn.Write(b.Bytes()); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReaderSize(conn, 0x8000)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	parts := strings.SplitN(strings.TrimSpace(statusLine), " ", 3)
	if len(parts) < 2 || parts[1] != "200" {
		_ = conn.Close()
		return nil, fmt.Errorf("http proxy CONNECT status %q", strings.TrimSpace(statusLine))
	}
	for i := 0; i < 256; i++ {
		line, rerr := br.ReadString('\n')
		if rerr != nil {
			_ = conn.Close()
			return nil, rerr
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	_ = conn.SetDeadline(time.Time{})
	return &bufioConn{Conn: conn, r: br}, nil
}

// dialSOCKS5 实现 SOCKS5（RFC1928，可选 RFC1929 用户名密码认证）CONNECT。
func dialSOCKS5(conn net.Conn, targetAddr string, u *url.URL) (net.Conn, error) {
	fail := func(err error) (net.Conn, error) {
		_ = conn.Close()
		return nil, err
	}
	methods := []byte{0x00}
	hasAuth := u.User != nil
	if hasAuth {
		methods = append(methods, 0x02)
	}
	greet := append([]byte{0x05, byte(len(methods))}, methods...)
	if _, err := conn.Write(greet); err != nil {
		return fail(err)
	}
	var resp [2]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		return fail(err)
	}
	if resp[0] != 0x05 {
		return fail(fmt.Errorf("socks5 bad version %d", resp[0]))
	}
	switch resp[1] {
	case 0x00:
	case 0x02:
		if !hasAuth {
			return fail(fmt.Errorf("socks5 proxy requires auth"))
		}
		user := u.User.Username()
		pass, _ := u.User.Password()
		if len(user) > 255 || len(pass) > 255 {
			return fail(fmt.Errorf("socks5 auth field too long"))
		}
		authBuf := make([]byte, 0, 3+len(user)+len(pass))
		authBuf = append(authBuf, 0x01, byte(len(user)))
		authBuf = append(authBuf, user...)
		authBuf = append(authBuf, byte(len(pass)))
		authBuf = append(authBuf, pass...)
		if _, err := conn.Write(authBuf); err != nil {
			return fail(err)
		}
		var ar [2]byte
		if _, err := io.ReadFull(conn, ar[:]); err != nil {
			return fail(err)
		}
		if ar[1] != 0x00 {
			return fail(fmt.Errorf("socks5 auth failed"))
		}
	default:
		return fail(fmt.Errorf("socks5 no acceptable auth method"))
	}

	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return fail(fmt.Errorf("bad target addr %q: %v", targetAddr, err))
	}
	port, _ := strconv.Atoi(portStr)
	if port <= 0 || port > 65535 {
		return fail(fmt.Errorf("bad target port %d", port))
	}
	req := []byte{0x05, 0x01, 0x00}
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, 0x01)
			req = append(req, ip4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			return fail(fmt.Errorf("target host too long"))
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	req = append(req, byte(port>>8), byte(port&0xff))
	if _, err := conn.Write(req); err != nil {
		return fail(err)
	}
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return fail(err)
	}
	if hdr[0] != 0x05 || hdr[1] != 0x00 {
		return fail(fmt.Errorf("socks5 connect reply code %d", hdr[1]))
	}
	var skip int
	switch hdr[3] {
	case 0x01:
		skip = 4 + 2
	case 0x03:
		var l [1]byte
		if _, err := io.ReadFull(conn, l[:]); err != nil {
			return fail(err)
		}
		skip = int(l[0]) + 2
	case 0x04:
		skip = 16 + 2
	default:
		return fail(fmt.Errorf("socks5 unknown bind atyp %d", hdr[3]))
	}
	if skip > 0 {
		buf := make([]byte, skip)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return fail(err)
		}
	}
	_ = conn.SetDeadline(time.Time{})
	br := bufio.NewReaderSize(conn, 0x8000)
	return &bufioConn{Conn: conn, r: br}, nil
}

// bufioConn 包装底层 net.Conn，优先从握手阶段遗留的 bufio.Reader 读数据。
type bufioConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufioConn) Read(p []byte) (int, error) {
	if b.r != nil {
		return b.r.Read(p)
	}
	return b.Conn.Read(p)
}
