// WebSocket 服务端：ws / wss 模式的监听器要先做一次 HTTP Upgrade，
// 之后的 core 帧全部装在 WebSocket 二进制消息里。
//
// 为什么需要这一层：ws 模式的载荷里写的是 `ws://host:port/ws`，客户端连上来先发
//
//	GET /ws HTTP/1.1
//	Host: ...
//	Upgrade: websocket
//	Connection: Upgrade
//	Sec-WebSocket-Key: <base64 16B>
//	Sec-WebSocket-Version: 13
//
// 服务端要回 101 + Sec-WebSocket-Accept（SHA1(key+GUID) 的 base64），然后才是
// `[u32 5]"4.9.3"` 那套帧（与 tcp 完全一致）。第 43 轮实测：真客户端连 ws 监听器
// 时，如果服务端不做 Upgrade 直接按裸帧读，客户端一帧都发不出来、永远离线。
//
// 帧处理只做必需的部分：客户端 → 服务端是掩码的文本/二进制/分片帧，
// 服务端 → 客户端不掩码；ping/pong 由这一层应答，close 当作 EOF。
package core

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"time"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// prefixConn 先吐 br 里已经缓冲的字节，再走底层连接。
type prefixConn struct {
	net.Conn
	r *bufio.Reader
}

func (p *prefixConn) Read(b []byte) (int, error) { return p.r.Read(b) }

// upgradeWS 读掉 HTTP 请求、回 101，然后返回**裸流**连接。
//
// 注意：VShell 的 ws 模式只把 HTTP Upgrade 当"伪装头"，101 之后两边直接说 core 帧，
// 并不做 WebSocket 分帧。第 43 轮用 Python 抓到的客户端首包就是 `25 00 00 00 ...`
// （u32 长度 + 37 字节帧体），一个 0x82/0x81 的 WS 帧头都没有。
func upgradeWS(c net.Conn) (net.Conn, error) {
	// 和 tcp 模式一样先嗅 6 字节：ws 监听器只认 HTTP 探针（"GET " / "POST "），
	// 不是 HTTP 就立刻关连接（实测官方 ws 端口收到 6 字节垃圾是马上断，不是干等）。
	buf := make([]byte, 6)
	if _, err := io.ReadFull(c, buf); err != nil {
		return nil, err
	}
	if !isHTTPProbe(buf) {
		return nil, errors.New("not http probe")
	}
	br := bufio.NewReaderSize(io.MultiReader(bytes.NewReader(buf), c), 64<<10)
	return httpHandshake(c, br)
}

// httpHandshake 处理"已经嗅到 HTTP 探针"之后的握手：读 HTTP 请求、按官方规则判定，
// 不是 WebSocket 升级就回假页 / 426 / 400 并关连接；是升级就回 101，把（可能还
// 缓冲着后续字节的）连接交回去继续说 core 帧。
//
// 第 97 轮实测：tcp 监听器收到带 WebSocket 升级头的 GET 也回 101，之后照样说
// core 帧（同一份处理逻辑），所以 tcp / ws 两种模式共用这个函数。
func httpHandshake(c net.Conn, br *bufio.Reader) (net.Conn, error) {
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	req, err := http.ReadRequest(br)
	if err != nil {
		// 官方对"请求行没问题、MIME 头行坏掉"（textproto.ProtocolError）回 400
		// `malformed HTTP request`（22 字节，无换行）并关连接；请求行本身畸形
		// （GARBAGE / HTTP/abc / 空行）则一声不吭直接关。
		if _, ok := err.(textproto.ProtocolError); ok {
			hdr := "HTTP/1.1 400 Bad Request\r\n" +
				"Content-Type: text/html; charset=utf-8\r\n" +
				"Content-Length: 22\r\n\r\n"
			_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
			_, _ = c.Write([]byte(hdr + "malformed HTTP request"))
		}
		return nil, err
	}
	// 第 96 轮（对拍官方 ws 端口的 HTTP 层）：官方的 Upgrade 判定只看这几个东西，
	// **Upgrade / Connection 头根本不看**（不给这两个头、或者 Connection 写成
	// keep-alive，官方照样 101）：
	//   方法不是 GET、不是 HTTP/1.1、Host 空、没有 Sec-WebSocket-Version 头、
	//   Sec-WebSocket-Key 不是 16 字节 base64 → 回假 nginx 页（717）；
	//   有 Sec-WebSocket-Version 但不是 "13"（含空串、含 "13, 8"）→ 426；
	//   全过 → 101。
	if req.Method != http.MethodGet || req.Proto != "HTTP/1.1" || req.Host == "" {
		writeDisguise(c)
		return nil, errDisguise
	}
	vs, hasVer := req.Header["Sec-Websocket-Version"]
	if !hasVer {
		writeDisguise(c)
		return nil, errDisguise
	}
	if len(vs) == 0 || vs[0] != "13" {
		// 官方这一笔是 426 + `handshake error: bad "Sec-WebSocket-Version" header`，
		// 带 Sec-WebSocket-Version: 13 头，写完就关连接。
		const body = `handshake error: bad "Sec-WebSocket-Version" header`
		hdr := "HTTP/1.1 426 Upgrade Required\r\n" +
			"Content-Type: text/html; charset=utf-8\r\n" +
			"Sec-WebSocket-Version: 13\r\n" +
			"Content-Length: 51\r\n\r\n"
		_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_, _ = c.Write([]byte(hdr + body))
		return nil, errDisguise
	}
	key := req.Header.Get("Sec-WebSocket-Key")
	if kb, err := base64.StdEncoding.DecodeString(key); key == "" || err != nil || len(kb) != 16 {
		writeDisguise(c)
		return nil, errDisguise
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	hdr := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write([]byte(hdr)); err != nil {
		return nil, err
	}
	_ = c.SetReadDeadline(time.Time{})
	_ = c.SetWriteDeadline(time.Time{})
	return &prefixConn{Conn: c, r: br}, nil
}
