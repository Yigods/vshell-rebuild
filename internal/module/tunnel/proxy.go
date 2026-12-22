package tunnel

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"vshell/rebuild/internal/core"
	"vshell/rebuild/internal/logx"
)

// 隧道端口的两种代理模式都在**服务端**完成协商，然后开一条 ConnType=tcp、
// Host=<目标 host:port> 的流转给客户端。依据：官方抓包（captun.py，socks5 和 http
// 两种模式都是这样）
//
//	{"ConnType":"tcp","Host":"127.0.0.1:19555","LocalProxy":false,
//	 "RemoteAddr":"127.0.0.1:52080","Req":{"Pass":"","Type":"",...}}
//
// 也就是说客户端只负责按 Host 去 dial 并把字节搬运回来，socks5/HTTP 的协议细节
// 全在服务端；客户端拿不到 "socks5" 这种模式串。

// errBadProxy 协商失败（回给用户之前就断开）。
var errBadProxy = errors.New("bad proxy handshake")

// serveProxied 处理隧道端口上的一条用户连接：按 mode 协商后交给 core 转发。
func (m *Module) serveProxied(clientID int, mode, target, user, pass string, c net.Conn) {
	defer c.Close()
	switch strings.ToLower(mode) {
	case "socks5", "socks":
		host, onOpen, pc, pre, err := socks5Handshake(c, user, pass)
		if pc != nil {
			m.relaySocksUDP(clientID, c, pc)
			return
		}
		if err != nil {
			// 日志在 socks5Handshake 里按官方口径打：只有读 greeting 头失败才打
			// "negotiation err <err>"（EOF/unexpected EOF），后面各步失败都静默。
			return
		}
		var rw io.ReadWriter = c
		if len(pre) > 0 {
			rw = &replayConn{Conn: c, pre: pre}
		}
		// RemoteAddr 用**用户**的地址（抓包实录 127.0.0.1:52080 就是发起方的端口）。
		m.run.ServeTunnelRWOpen(clientID, "tcp", host, c.RemoteAddr().String(), rw, onOpen)
	case "http", "https":
		host, pre, isConnect, err := httpProxyHandshake(c, user, pass)
		if err != nil {
			// 官方 HTTP 代理握手失败不打日志（实测：空连/乱码/EOF 都静默）
			return
		}
		p := &httpPeer{c: c, in: make(chan []byte, 1), done: make(chan struct{})}
		if !isConnect && len(pre) > 0 {
			p.in <- pre
		}
		go p.watch(isConnect)
		m.run.ServeTunnelRW(clientID, "tcp", host, c.RemoteAddr().String(), p)
	default:
		// 其它模式（端口转发等）原样转发，模式串照抄给客户端。
		m.run.ServeTunnel(clientID, mode, target, c)
	}
}

// relaySocksUDP 是 cmd=3（UDP ASSOCIATE）的数据面（第 127 轮实测官方 8083）：
//
//	① 用户在关联端口发来一个数据报 → 服务端开一条 `ConnType:"udp5"` 的流：
//	   {"ConnType":"udp5","Host":"","LocalProxy":false,"RemoteAddr":"<用户UDP地址>",
//	    "Req":{"Pass":"","Type":"","File":null,"Z1":"","Z2":"","Z3":"","Z4":"","Z5":""},
//	    "Option":{"Timeout":5000000000}}
//	② 紧接着把**整个数据报原文**（含 socks5 UDP 头 00 00 00 01 + IP + 端口 + 载荷）
//	   当裸数据帧发过去。
//	③ 客户端回来的字节**原样**发回用户 UDP 地址（官方不补 socks5 UDP 响应头）。
//	④ 回完一包就收摊：UDP socket 关、TCP 连接 EOF（实测后面的数据报没人接）。
func (m *Module) relaySocksUDP(clientID int, c net.Conn, pc *net.UDPConn) {
	defer pc.Close()
	defer c.Close()
	p := &s5Peer{pc: pc, addr: nil, in: make(chan []byte, 4), done: make(chan struct{})}
	// 用户把 TCP 关了 → 整个关联结束
	go func() {
		_, _ = io.Copy(io.Discard, c)
		_ = pc.Close()
		p.close()
	}()
	// 读缓冲 1672 字节（官方反汇编 sub_869290：对 0x688 字节的 buffer 池分配；实测
	// 2000/3000 字节的数据报官方都只转前 1672 字节）。
	buf := make([]byte, 1672)
	n, addr, err := pc.ReadFromUDP(buf)
	if err != nil {
		return
	}
	p.addr = addr
	pkt := make([]byte, n)
	copy(pkt, buf[:n])
	p.in <- pkt
	// RemoteAddr 是 **TCP 用户连接**的地址（官方实测是 127.0.0.1:<tcp端口>，不是 UDP 源）
	m.run.ServeStream(clientID, core.StreamCfg{ConnType: "udp5", Host: "", RemoteAddr: c.RemoteAddr().String()}, p)
	p.close()
}

// s5Leftover 取 bufio 里已经多读进来的字节（socks5 握手一包里带了多余字节时：
// 官方会把这部分带进隧道流转发/回显，实测 `req + "ZZ"` → 回包尾巴 5a5a）。
func s5Leftover(br *bufio.Reader) []byte {
	if br.Buffered() <= 0 {
		return nil
	}
	b, _ := br.Peek(br.Buffered())
	out := make([]byte, len(b))
	copy(out, b)
	_, _ = br.Discard(len(b))
	return out
}

// replayConn 先把 pre 里的字节吐完，再读真正的连接（socks5 头部多读的尾巴用）。
type replayConn struct {
	net.Conn
	pre []byte
}

func (r *replayConn) Read(b []byte) (int, error) {
	if len(r.pre) > 0 {
		n := copy(b, r.pre)
		r.pre = r.pre[n:]
		return n, nil
	}
	return r.Conn.Read(b)
}

// socks5Handshake 复刻官方 Kp6dl5 包的 socks5 代理协商（第 113 轮 zword 反编译）：
//
//	sub_FA7230  协商：读 [ver,nmethods] + methods；ver!=5 → log "only support socks5,
//	            request from: <addr>" 然后关；隧道配了 Username+Password 就回 05 02
//	            并要求 RFC1929 认证，否则回 05 00
//	Kp6dl5.(*PJnX_u1rR1kA).Auth  RFC1929：读 VER/ULEN/UNAME/PLEN/PASSWD，对上一律回
//	            [1, 0] 否则回 [1, 1] 并关；VER!=1 直接关
//	sub_FA5450   请求：只读 3 字节 [ver cmd rsv]（**不校验 ver**），按 cmd 分：
//	              1 → sub_FA57C0 CONNECT；2 → 什么都不回（connection 挂着）；3 → UDP ASSOCIATE；
//	              其它 → sub_FA55D0(...,7) 回 rep=7 然后关
//	sub_FA57C0   读 ATYP(+地址)+端口；ATYP 不认识 → 回 rep=8（BND = 本端地址）然后关
//	sub_FA55D0   回包模板：05 <rep> 00 01 <本端 IP 4 字节> <本端端口 2 字节>
//
// 返回 ("", errBadProxy) 表示"这条连接处理完了/不转发"，调用方直接关连接。
func socks5Handshake(c net.Conn, user, pass string) (string, func(), *net.UDPConn, []byte, error) {
	br := bufio.NewReader(c)
	// ① greeting：VER NMETHODS METHODS...
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil {
		// 官方只在这一步打日志：0 字节 → EOF；只收到 1 字节 → unexpected EOF（io.ReadFull）
		logx.Warnf("negotiation err %v", err)
		return "", nil, nil, nil, errBadProxy
	}
	if hdr[0] != 0x05 {
		logx.Warnf("only support socks5, request from: %v", c.RemoteAddr())
		return "", nil, nil, nil, errBadProxy
	}
	if _, err := io.ReadFull(br, make([]byte, int(hdr[1]))); err != nil {
		return "", nil, nil, nil, err
	}
	if user != "" && pass != "" {
		// 官方：配了用户名密码就要求 RFC1929（回 05 02）
		if _, err := c.Write([]byte{0x05, 0x02}); err != nil {
			return "", nil, nil, nil, err
		}
		b2 := make([]byte, 2)
		if _, err := io.ReadFull(br, b2); err != nil {
			return "", nil, nil, nil, err
		}
		if b2[0] != 0x01 {
			return "", nil, nil, nil, errBadProxy
		}
		un := make([]byte, int(b2[1]))
		if _, err := io.ReadFull(br, un); err != nil {
			return "", nil, nil, nil, err
		}
		pl := make([]byte, 1)
		if _, err := io.ReadFull(br, pl); err != nil {
			return "", nil, nil, nil, err
		}
		pw := make([]byte, int(pl[0]))
		if _, err := io.ReadFull(br, pw); err != nil {
			return "", nil, nil, nil, err
		}
		if string(un) == user && string(pw) == pass {
			if _, err := c.Write([]byte{0x01, 0x00}); err != nil {
				return "", nil, nil, nil, err
			}
		} else {
			_, _ = c.Write([]byte{0x01, 0x01})
			logx.Warnf("only support socks5, request from: %v", c.RemoteAddr())
			return "", nil, nil, nil, errBadProxy
		}
	} else if _, err := c.Write([]byte{0x05, 0x00}); err != nil {
		return "", nil, nil, nil, err
	}
	// ② 请求：官方只读 3 字节 [ver cmd rsv]，ver 不校验
	req := make([]byte, 3)
	if _, err := io.ReadFull(br, req); err != nil {
		return "", nil, nil, nil, err
	}
	switch req[1] {
	case 1:
		// CONNECT：读完地址回成功应答（BND = 本端地址），再交给隧道转发。
		// 官方是在「隧道通到客户端之后」由回调 sub_FA5B50 回这条应答的，顺序一样。
		host, port, at, err := s5Addr(br, c)
		if err != nil {
			return "", nil, nil, nil, err
		}
		// 成功应答**等隧道通到客户端之后**再发（官方回调 sub_FA5B50 也是那时候）。
		// 第 128 轮实测：域名分支**没有**多写 2 字节（之前以为有，是因为 tunproxy_diff
		// 的 DOM 常量长度写错成 0x09 了——官方的"多出来的 2 字节"其实是请求里剩下的
		// 端口字节被流回显）。现在 at 用不上了。
		_ = at
		sent := false
		onOpen := func() {
			if sent {
				return
			}
			sent = true
			s5Reply(c, 0x00)
		}
		return net.JoinHostPort(host, strconv.Itoa(port)), onOpen, nil, s5Leftover(br), nil
	case 2:
		// BIND：官方什么都不回，连接一直挂着（等对端关）
		_, _ = io.Copy(io.Discard, br)
		return "", nil, nil, nil, errBadProxy
	case 3:
		// UDP ASSOCIATE：官方回一个自己 UDP socket 的本端地址（LAN IP + 临时端口），
		// 真正的转发在 serveProxied 里做（见 relaySocksUDP）。
		if _, _, _, err := s5Addr(br, c); err != nil {
			return "", nil, nil, nil, err
		}
		pc := s5UDPListen(c)
		return "", nil, pc, nil, errBadProxy
	default:
		s5Reply(c, 0x07)
		return "", nil, nil, nil, errBadProxy
	}
}

// s5Addr 读 ATYP + 地址 + 端口；不认识的 ATYP 按官方回 rep=8（BND=本端地址）然后报错。
func s5Addr(br *bufio.Reader, c net.Conn) (string, int, byte, error) {
	at := make([]byte, 1)
	if _, err := io.ReadFull(br, at); err != nil {
		return "", 0, 0, err
	}
	var host string
	switch at[0] {
	case 0x01:
		b := make([]byte, 4)
		if _, err := io.ReadFull(br, b); err != nil {
			return "", 0, 0, err
		}
		host = net.IP(b).String()
	case 0x03:
		lb := make([]byte, 1)
		if _, err := io.ReadFull(br, lb); err != nil {
			return "", 0, 0, err
		}
		b := make([]byte, int(lb[0]))
		if _, err := io.ReadFull(br, b); err != nil {
			return "", 0, 0, err
		}
		host = string(b)
	case 0x04:
		b := make([]byte, 16)
		if _, err := io.ReadFull(br, b); err != nil {
			return "", 0, 0, err
		}
		host = net.IP(b).String()
	default:
		s5Reply(c, 0x08)
		return "", 0, 0, errBadProxy
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(br, pb); err != nil {
		return "", 0, 0, err
	}
	return host, int(pb[0])<<8 | int(pb[1]), at[0], nil
}

// s5Reply 回官方模板的应答：05 <rep> 00 01 <本端 IP> <本端端口>。
func s5Reply(c net.Conn, code byte) {
	la, _ := c.LocalAddr().(*net.TCPAddr)
	ip := net.IPv4(127, 0, 0, 1).To4()
	var port int
	if la != nil {
		if v4 := la.IP.To4(); v4 != nil {
			ip = v4
		}
		port = la.Port
	}
	_, _ = c.Write([]byte{0x05, code, 0x00, 0x01, ip[0], ip[1], ip[2], ip[3],
		byte(port >> 8), byte(port)})
}

// s5UDPListen：cmd=3 时开一个 UDP socket（官方日志里是 `[::]:<临时端口>`，即绑全地址），
// 回 `05 00 00 01 <LAN IP> <端口>`（IP 用对外路由的源地址，实测 172.17.0.3 这种）。
func s5UDPListen(c net.Conn) *net.UDPConn {
	ip := net.IPv4(127, 0, 0, 1).To4()
	if uc, err := net.Dial("udp4", "8.8.8.8:80"); err == nil {
		if la, ok := uc.LocalAddr().(*net.UDPAddr); ok {
			if v4 := la.IP.To4(); v4 != nil {
				ip = v4
			}
		}
		_ = uc.Close()
	}
	pc, err := net.ListenUDP("udp", nil)
	if err != nil {
		s5Reply(c, 0x01)
		return nil
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, ip[0], ip[1], ip[2], ip[3],
		byte(port >> 8), byte(port)})
	return pc
}

// s5Peer 是「socks5 UDP 关联里的一个用户地址 ↔ 一条 udp5 流」的 io.ReadWriter 适配：
// Read 每次吐一个数据报（整包，含 socks5 UDP 头），Write 把客户端回来的裸字节发回该地址。
type s5Peer struct {
	pc    *net.UDPConn
	addr  *net.UDPAddr
	in    chan []byte
	rest  []byte
	done  chan struct{}
	once  sync.Once
	wrote sync.Once
}

func (p *s5Peer) close() { p.once.Do(func() { close(p.done) }) }

func (p *s5Peer) Read(b []byte) (int, error) {
	if len(p.rest) > 0 {
		n := copy(b, p.rest)
		p.rest = p.rest[n:]
		return n, nil
	}
	select {
	case pkt := <-p.in:
		n := copy(b, pkt)
		if n < len(pkt) {
			p.rest = pkt[n:]
		}
		return n, nil
	case <-p.done:
		return 0, io.EOF
	}
}

func (p *s5Peer) Write(b []byte) (int, error) {
	// 客户端把 udp5 当普通请求回：应答帧正文是 `[u32 长度]["->|"正文"|<-"]`。官方实测
	// 发给用户 UDP 的是按 u32 LE 长度截出来的正文（通常就是去掉 4 字节前缀）。
	// 长度越界时官方 4.9.3 直接 panic 退出（exit 2，33 轮记的 FCUDP5 quirk），
	// 默认 rebuild 安全截断，VSQUIRK=udp5 时复刻官方行为（见 quirk.go）。
	data, crash := s5ReplyPayload(b)
	if crash && quirkEnabled("udp5") {
		os.Exit(2)
	}
	if _, err := p.pc.WriteToUDP(data, p.addr); err != nil {
		return 0, err
	}
	// 官方实测：客户端回一包之后这条流/关联就结束（回完第一包 TCP 就 EOF）。
	p.wrote.Do(func() {
		go func() { time.Sleep(20 * time.Millisecond); p.close() }()
	})
	return len(data), nil
}

// httpProxyHandshake 读掉一条 HTTP 代理请求的头（到空行为止），返回目标 host:port
// 和已经消耗掉的原始字节（要原样转发给目标，官方就是这么转的——绝对 URI 不改写，
// 所以 Python 的 SimpleHTTPRequestHandler 会回 404）。
// http401 是官方 HTTP 代理模式用户名密码不对/没带时的 401 页（逐字节照抄：
// 行尾是单个 \n，realm 是 "easyProxy"，正文就是 "401 Unauthorized" 没有换行结尾）。
const http401 = "HTTP/1.1 401 Unauthorized\nContent-Type: text/plain; charset=utf-8\n" +
	"WWW-Authenticate: Basic realm=\"easyProxy\"\n\n401 Unauthorized"

// httpProxyHandshake 官方 HTTP 代理模式（第 128 轮用 fakeclient 逐块量出来的）：
//
//	① 读循环：**一直累积**读到的字节，直到缓冲**以 `\r\n\r\n` 结尾**才停
//	   （一次包里带 body 也不会提前结束；只按 LF 换行、`\r\n` 后面还跟了字节都不算）。
//	② 之后才解析首行/认证/目标；CONNECT 回 200 且不转发这段头；非 CONNECT 把
//	   **整段累积字节原样**转给隧道（绝对 URI 不改写）。
//	③ 转发之后官方**不再读用户数据**：非 CONNECT 后面再发的字节直接丢；CONNECT 只
//	   再读**一块**转过去（之后也丢）。回程（隧道→用户）一直搬到流结束。
func httpProxyHandshake(c net.Conn, user, pass string) (string, []byte, bool, error) {
	var buf []byte
	tmp := make([]byte, 4096)
	for {
		n, err := c.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if bytes.HasSuffix(buf, []byte("\r\n\r\n")) {
				break
			}
		}
		if err != nil {
			return "", nil, false, err
		}
		if len(buf) > 64<<10 {
			return "", nil, false, errBadProxy
		}
	}
	raw := string(buf)
	first := raw
	if i := strings.IndexAny(first, "\r\n"); i >= 0 {
		first = first[:i]
	}
	f := strings.Fields(first)
	if len(f) < 2 {
		// 官方对读不出「方法 目标」的请求：什么都不回，直接关
		return "", nil, false, errBadProxy
	}
	// CONNECT：官方回一句 200 就把请求行吞掉（不再原样转给目标），后续字节才是数据
	isConnect := strings.EqualFold(f[0], "CONNECT")
	if isConnect {
		if _, err := c.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
			return "", nil, false, err
		}
	}
	// 配了用户名密码就要求 Proxy-Authorization: Basic base64(user:pass)；
	// 不满足回 401 页然后关（CONNECT 是先回 200 再回 401，实测就是这样）。
	if user != "" && pass != "" {
		if !httpAuthOK(raw, user, pass) {
			_, _ = c.Write([]byte(http401))
			return "", nil, false, errBadProxy
		}
	}
	if isConnect {
		return f[1], nil, true, nil
	}
	// 目标：绝对 URI 优先，其次 Host 头。
	var target string
	if u := f[1]; strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		rest := u[strings.Index(u, "://")+3:]
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			rest = rest[:i]
		}
		target = rest
	}
	if target == "" {
		for _, ln := range strings.Split(raw, "\n") {
			if k, v, ok := strings.Cut(ln, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "host") {
				target = strings.TrimSpace(v)
				break
			}
		}
	}
	if target == "" {
		return "", nil, false, errBadProxy
	}
	if !strings.Contains(target, ":") {
		if strings.HasPrefix(f[1], "https://") {
			target += ":443"
		} else {
			target += ":80"
		}
	}
	return target, buf, false, nil
}

// httpPeer 是 HTTP 代理模式下「用户连接 ↔ 隧道流」的适配：
//   - Read 只吐要转给隧道的字节（非 CONNECT = 头部整段；CONNECT = 之后读到的第一块），
//     吐完就阻塞等连接关（不能让 ServeTunnelRW 以为用户关了——官方回程还要继续搬）
//   - Write 就是往用户连接写
//   - watch 读用户连接：CONNECT 的第一块塞进 in；之后读到的字节丢弃；读到 EOF 就收尾
type httpPeer struct {
	c    net.Conn
	in   chan []byte
	rest []byte
	done chan struct{}
	once sync.Once
}

func (p *httpPeer) close() { p.once.Do(func() { close(p.done) }) }

func (p *httpPeer) Read(b []byte) (int, error) {
	if len(p.rest) > 0 {
		n := copy(b, p.rest)
		p.rest = p.rest[n:]
		return n, nil
	}
	select {
	case pkt := <-p.in:
		n := copy(b, pkt)
		if n < len(pkt) {
			p.rest = pkt[n:]
		}
		return n, nil
	case <-p.done:
		return 0, io.EOF
	}
}

func (p *httpPeer) Write(b []byte) (int, error) { return p.c.Write(b) }

func (p *httpPeer) watch(first bool) {
	buf := make([]byte, 4096)
	for {
		n, err := p.c.Read(buf)
		if n > 0 && first {
			first = false
			d := make([]byte, n)
			copy(d, buf[:n])
			select {
			case p.in <- d:
			case <-p.done:
			}
		}
		if err != nil {
			break
		}
	}
	p.close()
}

// httpAuthOK 校验 Proxy-Authorization: Basic base64(user:pass)（头名大小写不敏感）。
func httpAuthOK(raw, user, pass string) bool {
	for _, ln := range strings.Split(raw, "\n") {
		k, v, ok := strings.Cut(ln, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "proxy-authorization") {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) < 6 || !strings.EqualFold(v[:6], "basic ") {
			return false
		}
		dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(v[6:]))
		if err != nil {
			return false
		}
		u, pw, ok := strings.Cut(string(dec), ":")
		return ok && u == user && pw == pass
	}
	return false
}
