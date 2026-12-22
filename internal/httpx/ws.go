package httpx

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// WS 是一个最小 WebSocket 连接（够用即可：文本/二进制/关闭/心跳）。
type WS struct {
	wmu sync.Mutex // 读协程回 pong(0xA) 与数据协程发 0x1 会并发写
	c   net.Conn
	br  *bufio.Reader
}

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// Upgrade 完成 WebSocket 握手；不是合法升级请求时返回 err。
//
// 鉴权：浏览器拿不到自定义头，所以 token 允许放在 query、header 或
// Sec-WebSocket-Protocol 里（原程序三种都认）。
func Upgrade(w http.ResponseWriter, r *http.Request) (*WS, error) {
	// 第 103 轮（tools/httpws_diff.py 对拍）：管理面这两个 ws 接口用的是
	// nhooyr.io/websocket 那套握手校验，失败时回 400/405 + 一段固定文案：
	//
	//	body 首行 = Bad Request（405 时是 Method Not Allowed）+ 换行 +
	//	websocket handshake error: websocket: <detail>
	//
	// 头部固定：Content-Type: text/plain; charset=utf-8 / Sec-Websocket-Version: 13 /
	// X-Content-Type-Options: nosniff / Content-Length（按 body 长度，无换行）。
	// 校验顺序：方法 GET → Connection 含 upgrade → Upgrade 含 websocket →
	// Sec-Websocket-Version 含 13 → Sec-WebSocket-Key 是 16 字节 base64。
	if r.Method != http.MethodGet {
		wsFail(w, http.StatusMethodNotAllowed, "the client is not using the websocket protocol: request method is not GET")
		return nil, errors.New("not websocket")
	}
	if !headerHasToken(r.Header, "Connection", "upgrade") {
		wsFail(w, http.StatusBadRequest, "the client is not using the websocket protocol: 'upgrade' token not found in 'Connection' header")
		return nil, errors.New("not websocket")
	}
	if !headerHasToken(r.Header, "Upgrade", "websocket") {
		wsFail(w, http.StatusBadRequest, "the client is not using the websocket protocol: 'websocket' token not found in 'Upgrade' header")
		return nil, errors.New("not websocket")
	}
	if !headerHasToken(r.Header, "Sec-Websocket-Version", "13") {
		wsFail(w, http.StatusBadRequest, "unsupported version: 13 not found in 'Sec-Websocket-Version' header")
		return nil, errors.New("not websocket")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if kb, err := base64.StdEncoding.DecodeString(key); err != nil || len(kb) != 16 {
		wsFail(w, http.StatusBadRequest,
			"not a websocket handshake: 'Sec-WebSocket-Key' header must be Base64 encoded value of 16-byte in length")
		return nil, errors.New("not websocket")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("no hijacker")
	}
	c, brw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	h := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(h[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n" +
		"Connection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := c.Write([]byte(resp)); err != nil {
		_ = c.Close()
		return nil, err
	}
	return &WS{c: c, br: brw.Reader}, nil
}

// wsFail 写官方那套 400/405 的握手失败响应（见 Upgrade 的说明）。
func wsFail(w http.ResponseWriter, code int, detail string) {
	body := http.StatusText(code) + "\nwebsocket handshake error: websocket: " + detail
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Sec-Websocket-Version", "13")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body))
}

// headerHasToken 判断某个头里有没有指定的 token（逗号分隔、大小写不敏感），
// 跟 nhooyr.io/websocket 的 headerContainsToken 一致。
func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, f := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(f), token) {
				return true
			}
		}
	}
	return false
}

// ReadMessage 读一整条消息（自动拼分片、自动回 pong）。
func (w *WS) ReadMessage() (byte, []byte, error) {
	var op byte
	var out []byte
	for {
		h := make([]byte, 2)
		if _, err := io.ReadFull(w.br, h); err != nil {
			return 0, nil, err
		}
		fin := h[0]&0x80 != 0
		o := h[0] & 0x0F
		masked := h[1]&0x80 != 0
		n := int(h[1] & 0x7F)
		switch n {
		case 126:
			ext := make([]byte, 2)
			if _, err := io.ReadFull(w.br, ext); err != nil {
				return 0, nil, err
			}
			n = int(binary.BigEndian.Uint16(ext))
		case 127:
			ext := make([]byte, 8)
			if _, err := io.ReadFull(w.br, ext); err != nil {
				return 0, nil, err
			}
			n = int(binary.BigEndian.Uint64(ext))
		}
		var mask []byte
		if masked {
			mask = make([]byte, 4)
			if _, err := io.ReadFull(w.br, mask); err != nil {
				return 0, nil, err
			}
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(w.br, payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch o {
		case 0x8:
			return 0x8, payload, io.EOF
		case 0x9:
			_ = w.WriteMessage(0xA, payload)
			continue
		case 0xA:
			continue
		}
		op = o
		out = append(out, payload...)
		if fin {
			return op, out, nil
		}
	}
}

// WriteMessage 写一条消息（服务端不掩码）。
func (w *WS) WriteMessage(op byte, data []byte) error {
	hdr := []byte{0x80 | op}
	n := len(data)
	switch {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n < 65536:
		hdr = append(hdr, 126, 0, 0)
		binary.BigEndian.PutUint16(hdr[2:], uint16(n))
	default:
		hdr = append(hdr, 127, 0, 0, 0, 0, 0, 0, 0, 0)
		binary.BigEndian.PutUint64(hdr[2:], uint64(n))
	}
	w.wmu.Lock()
	defer w.wmu.Unlock()
	out := make([]byte, 0, len(hdr)+len(data))
	out = append(out, hdr...)
	out = append(out, data...)
	_, err := w.c.Write(out)
	return err
}

// Close 直接关连接。官方实测（wsprobe / screen2.py）不发 0x8 关闭帧：
// 第二条屏幕流 1ms 关掉时对端读到的是裸 EOF，我们原来多发了一帧 0x8。
func (w *WS) Close() error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	return w.c.Close()
}
