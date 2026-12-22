package core

// 端口伪装：tcp / ws 监听器在握手之前先看一眼对端发来的字节，
// 如果是个 HTTP 探针（GET / POST）就回一个假的 nginx 欢迎页然后关连接，
// 不暴露这是 VShell 的监听端口。（第 83 轮抓包实测，官方行为）
//
// 实测细节（官方监听器）：
//   * 只认 "GET " / "POST " 前缀（大小写敏感，其它方法/小写都直接关连接）；
//   * 要先读满 6 个字节才决定：不足 6 字节就等着（不是超时）；
//   * 前缀命中后按 HTTP 读完整请求（行为等价于 http.ReadRequest：
//     "GET /\r\n\r\n" 这种不合法请求直接关连接）；
//   * 回 200 + 637 字节的 nginx 默认页，Content-Type: text/html; charset=utf-8，
//     没有 Server 头，回完就关；不管路径、不管后续请求。
//   * 不是 HTTP 就把这 6 个字节塞回去，继续走 core 握手。
//   * ws 模式非 Upgrade 的 HTTP 请求也回同一个页面（同一份字节，md5 一致）。

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"time"
)

// disguiseBody 是假 nginx 页的正文（637 字节，CRLF 换行，与官方逐字节一致）。
const disguiseBody = "<!DOCTYPE html>\r\n<html>\r\n<head>\r\n<title>Welcome to nginx!</title>\r\n<style>\r\n    body {\r\n        width: 35em;\r\n        margin: 0 auto;\r\n        font-family: Tahoma, Verdana, Arial, sans-serif;\r\n    }\r\n</style>\r\n</head>\r\n<body>\r\n<h1>Welcome to nginx!</h1>\r\n<p>If you see this page, the nginx web server is successfully installed and\r\nworking. Further configuration is required.</p>\r\n\r\n<p>For online documentation and support please refer to\r\n<a href=\"http://nginx.org/\">nginx.org</a>.<br/>\r\nCommercial support is available at\r\n<a href=\"http://nginx.com/\">nginx.com</a>.</p>\r\n\r\n<p><em>Thank you for using nginx.</em></p>\r\n</body>\r\n</html>\r\n"

// disguiseHeader 是响应头（与官方逐字节一致）。
const disguiseHeader = "HTTP/1.1 200 OK\r\nContent-Type: text/html; charset=utf-8\r\nContent-Length: 637\r\n\r\n"

// writeDisguise 写出假页面并关连接。
func writeDisguise(c net.Conn) {
	_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, _ = c.Write([]byte(disguiseHeader + disguiseBody))
	_ = c.Close()
}

var errDisguise = errors.New("http disguise")

// sniffDisguise 在 tcp 监听器上先嗅探 6 个字节：
//   - 命中 HTTP 探针 → 回假页面并返回 (nil, false)（连接已处理完）
//   - 否则 → 把 6 个字节塞回读缓冲，返回 (包装后的连接, true)
func sniffDisguise(c net.Conn) (net.Conn, bool) {
	buf := make([]byte, 6)
	if _, err := io.ReadFull(c, buf); err != nil {
		// 不足 6 字节就 EOF（对端半关）→ 官方直接关连接（第 97 轮实测：发 "GET" 就
		// shutdown(SHUT_WR)，官方立刻断；rebuild 原来把连接晾着）。
		_ = c.Close()
		return nil, false
	}
	if isHTTPProbe(buf) {
		// 第 97 轮：tcp 监听器走的是和 ws 模式同一套 HTTP 处理（假页 / 426 / 400 /
		// 101 升级都认；官方 tcp 端口收到带 WebSocket 升级头的 GET 也回 101）。
		pre := bufio.NewReaderSize(io.MultiReader(bytes.NewReader(buf), c), 64<<10)
		if nc, err := httpHandshake(c, pre); err == nil {
			return nc, true
		}
		_ = c.Close()
		return nil, false
	}
	return &prefixConn{Conn: c, r: bufio.NewReader(io.MultiReader(bytes.NewReader(buf), c))}, true
}

func isHTTPProbe(b []byte) bool {
	s := string(b)
	return strings.HasPrefix(s, "GET ") || strings.HasPrefix(s, "POST ")
}
