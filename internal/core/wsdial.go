package core

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// ws / wss 的**客户端**拨号（第 87 轮：/api/client/add 的 tp=ws 原来只做了
// url.Parse + tcp 直拨，没有 WebSocket 握手，对端是 ws 监听器时根本连不上）。
//
// 官方实测的报文（与 ws 服务端那层对应，101 之后**直接**说 core 帧，不做 WS 分帧）：
//
//	GET <path> HTTP/1.1
//	Host: <u.Host>
//	Upgrade: websocket
//	Connection: Upgrade
//	Sec-WebSocket-Version: 13
//	Sec-WebSocket-Key: <base64 16B 随机>
//
// 没有 User-Agent，顺序就是这个顺序。wss 走 TLS 且不校验证书（自签证书能直连）。
// 失败文案与官方逐字对齐：
//
//	非 101        "unexpected HTTP response status: 200"（打印状态码数字）
//	Accept 不对   `handshake error: bad "Sec-WebSocket-Accept" header`
//	对端直接关    "EOF"
func DialWS(target string, timeout time.Duration) (net.Conn, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	host := u.Host
	if _, _, e := net.SplitHostPort(host); e != nil {
		// 官方会给没写端口的 URL 补默认端口（ws→:80，wss→:443）
		if u.Scheme == "wss" {
			host += ":443"
		} else {
			host += ":80"
		}
	}
	conn, err := net.DialTimeout("tcp", host, timeout)
	if err != nil {
		// 拨号阶段（TCP/DNS）失败：单独标出来 —— ws+ebpf 时官方在这条路上
		// 是 null 解引用 panic（回 500 空 body），见 client.add。
		return nil, &WSDialFail{err}
	}
	if u.Scheme == "wss" {
		tc := tls.Client(conn, &tls.Config{InsecureSkipVerify: true, ServerName: u.Hostname()})
		_ = tc.SetDeadline(time.Now().Add(timeout))
		if err := tc.Handshake(); err != nil {
			_ = conn.Close()
			return nil, err
		}
		_ = tc.SetDeadline(time.Time{})
		conn = tc
	}
	kb := make([]byte, 16)
	_, _ = rand.Read(kb)
	key := base64.StdEncoding.EncodeToString(kb)
	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	req := "GET " + path + " HTTP/1.1\r\nHost: " + u.Host +
		"\r\nUpgrade: websocket\r\nConnection: Upgrade" +
		"\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: " + key + "\r\n\r\n"
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		_ = conn.Close()
		if err == io.EOF {
			return nil, err
		}
		// 官方对「对端直接关」回的就是纯 "EOF"；net/http 有时给 "unexpected EOF"。
		if err.Error() == "unexpected EOF" {
			return nil, io.EOF
		}
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("unexpected HTTP response status: %d", resp.StatusCode)
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	if resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]) {
		_ = conn.Close()
		return nil, fmt.Errorf("handshake error: bad %q header", "Sec-WebSocket-Accept")
	}
	_ = conn.SetDeadline(time.Time{})
	return &prefixConn{Conn: conn, r: br}, nil
}

// WSDialFail 表示 ws 拨号在「连接都没建起来」的阶段失败（区别于握手阶段失败）。
type WSDialFail struct{ Err error }

func (w *WSDialFail) Error() string { return w.Err.Error() }
func (w *WSDialFail) Unwrap() error { return w.Err }

// ebpfMagic 是 ebpf=true 时官方在 tcp 连接上先写的 5 个字节
// （反编译里是 `[]byte{102, 50, -121, -120, -103}`，实测抓包 f2 87 88 99）。
var ebpfMagic = []byte{0x66, 0x32, 0x87, 0x88, 0x99}

// EbpfMark 拨一条「eBPF 标记连接」：ebpf=true 时每次尝试都先拨这么一条、关掉、
// 睡 500ms 再正常拨（官方实测：tcp 写完 5 字节魔数就关；ws 是把路径后面加上
// "/WhO9" 再 Upgrade，101 之后也是立刻关）。
func EbpfMark(tp, target string, dialTCP func(string) (net.Conn, error)) error {
	switch tp {
	case "tcp":
		var c net.Conn
		var err error
		if dialTCP != nil {
			c, err = dialTCP(target)
		} else {
			c, err = net.DialTimeout("tcp", target, 10*time.Second)
		}
		if err != nil {
			return err
		}
		_, _ = c.Write(ebpfMagic)
		_ = c.Close()
		return nil
	case "ws":
		// 官方的顺序：先 url.Parse(target+"/WhO9")（失败就把这条错原样回出去），
		// 再拨；**握手阶段的错不理会**（标记连接失败也照常往下走）。
		if _, err := url.Parse(target + "/WhO9"); err != nil {
			return err
		}
		c, err := DialWS(target+"/WhO9", 10*time.Second)
		if err != nil {
			var df *WSDialFail
			if errors.As(err, &df) {
				return err // 拨号阶段失败：调用方据此模拟官方的 panic
			}
			return nil
		}
		_ = c.Close()
		return nil
	}
	return nil
}
