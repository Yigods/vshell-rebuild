package agent

// DNS 隧道客户端（dns / doh / dot 三种监听共用同一套 KCP over DNS 协议）：
//   - 虚拟 net.PacketConn：WriteTo 把 KCP 输出帧排入队列，发送协程把队列中帧打包成
//     [8B cid] + 记录序列（每条数据记录 = 1B 长度 + KCP 帧）并编码进 DNS 查询的 QNAME
//     （base32 小写无填充，按 <=63 切 label，后接 ".<DNSDomain>"）发往解析器；
//     应答为同一 question 的 TXT 记录，rdata = [1B charlen][(u16 BE len + KCP 帧)*]。
//   - 一个 poller 协程持续发空载查询（只有 cid），服务端最多挂起 1s 以捎带回包，
//     保证服务端下发的数据能及时到达（长轮询语义）。
//   - 三种模式的差异只在「怎么把 DNS 报文送到解析器」：
//       dns：UDP 发往 server（默认 53 端口）；
//       doh：HTTPS POST 到 server（application/dns-message）；
//       dot：TLS 连接 server（默认 853 端口），2B 大端长度前缀。
//   - KCP 层无加密、无 FEC（与服务器 dns/doh/dot 分支一致）：block=nil，dataShards=parityShards=0。

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	dnsClientInCap    = 512
	dnsClientPollGap  = 50 * time.Millisecond
	dnsUDPTimeout     = 5 * time.Second
	dnsHTTPTimeout    = 8 * time.Second
	dnsTLSHandTimeout = 6 * time.Second
)

// dnsClientAddr 是虚拟 PacketConn 两端共用的固定地址（KCP 只比较 String()）。
type dnsClientAddr struct{}

func (dnsClientAddr) Network() string { return "dns" }
func (dnsClientAddr) String() string  { return "dns" }

// dnsPacketConn 是 KCP 客户端用的虚拟报文连接：接收来自 TXT 应答的帧，发送时编码进 DNS 查询。
type dnsPacketConn struct {
	mode    string // dns / doh / dot
	server  string // 规范化后的服务地址（udp host:port / doh URL / dot host:port）
	domain  string // DNS 后缀（config.proxy）
	dotAddr string
	dotHost string
	cid     [8]byte
	maxPay  int // 单条查询解码后的 payload 上限（8B cid + 记录）
	mtu     int // 写入 KCP 会话的 MTU

	in     chan []byte
	closed chan struct{}
	once   sync.Once

	mu    sync.Mutex
	queue [][]byte
	wake  chan struct{}

	httpClient *http.Client

	dotMu   sync.Mutex
	dotConn net.Conn
}

// dnsMaxPayloadLen 计算某 DNS 后缀下单条查询 payload（解码后字节数）的最大长度：
// QNAME 线格式总长不得超过 255（root 1B + 各 label 1B 长度 + 内容之和）。
func dnsMaxPayloadLen(domain string) int {
	domWire := 1 // 末尾 root 的 0 字节
	for _, dl := range strings.Split(strings.Trim(strings.TrimSpace(domain), "."), ".") {
		if dl != "" {
			domWire += 1 + len(dl)
		}
	}
	best := 0
	for l := 9; l <= 190; l++ {
		chars := (l*8 + 4) / 5 // base32 无填充编码长度
		labels := (chars + 62) / 63
		if 1+chars+labels+(domWire-1) <= 255 {
			best = l
		}
	}
	return best
}

func newDNSPacketConn(cfg *Config) (*dnsPacketConn, error) {
	domain := strings.TrimSpace(cfg.Proxy)
	domain = strings.Trim(strings.TrimSuffix(domain, "."), " ")
	maxPay := dnsMaxPayloadLen(domain)
	if maxPay < 9+50 {
		return nil, fmt.Errorf("dns domain too long for query: %q", domain)
	}
	mtu := maxPay - 9
	if mtu > 128 {
		mtu = 128
	}
	p := &dnsPacketConn{
		mode:   cfg.Type,
		domain: domain,
		maxPay: maxPay,
		mtu:    mtu,
		in:     make(chan []byte, dnsClientInCap),
		closed: make(chan struct{}),
		wake:   make(chan struct{}, 1),
	}
	_, _ = rand.Read(p.cid[:])
	if p.cid == ([8]byte{}) {
		p.cid[0] = 1
	}
	server := strings.TrimSpace(cfg.Server)
	switch p.mode {
	case "dns":
		if server == "" {
			return nil, errors.New("dns: empty server")
		}
		if !strings.Contains(server, "://") {
			p.server = ensurePort(server, "53")
		} else {
			p.server = server
		}
	case "doh":
		if server == "" {
			return nil, errors.New("doh: empty server")
		}
		if !strings.Contains(server, "://") {
			// 原版行为：裸 host:port 默认走明文 HTTP DoH（仅显式 https:// 走 HTTPS）
			server = "http://" + server
		}
		p.server = server
		p.httpClient = &http.Client{
			Timeout: dnsHTTPTimeout,
			Transport: &http.Transport{
				Proxy:               nil,
				TLSHandshakeTimeout: dnsTLSHandTimeout,
				DisableKeepAlives:   false,
				ForceAttemptHTTP2:   false,
				TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
			},
		}
	case "dot":
		if server == "" {
			return nil, errors.New("dot: empty server")
		}
		addr := server
		if i := strings.Index(addr, "://"); i >= 0 {
			addr = addr[i+3:]
		}
		if j := strings.Index(addr, "/"); j >= 0 {
			addr = addr[:j]
		}
		addr = ensurePort(addr, "853")
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("dot: bad server %q: %v", server, err)
		}
		p.dotAddr = addr
		p.dotHost = host
	default:
		return nil, fmt.Errorf("unsupported dns mode %q", p.mode)
	}
	return p, nil
}

func ensurePort(addr, defPort string) string {
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	return net.JoinHostPort(strings.Trim(addr, "[]"), defPort)
}

func (p *dnsPacketConn) start() {
	go p.dataSender()
	go p.poller()
}

func (p *dnsPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	select {
	case frame := <-p.in:
		n := copy(b, frame)
		return n, dnsClientAddr{}, nil
	case <-p.closed:
		return 0, nil, errors.New("dns transport closed")
	}
}

func (p *dnsPacketConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	select {
	case <-p.closed:
		return 0, errors.New("dns transport closed")
	default:
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	p.mu.Lock()
	if len(p.queue) < 4096 {
		p.queue = append(p.queue, cp)
	}
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return len(b), nil
}

func (p *dnsPacketConn) Close() error {
	p.once.Do(func() { close(p.closed) })
	p.dotMu.Lock()
	if p.dotConn != nil {
		_ = p.dotConn.Close()
		p.dotConn = nil
	}
	p.dotMu.Unlock()
	return nil
}

func (p *dnsPacketConn) LocalAddr() net.Addr              { return dnsClientAddr{} }
func (p *dnsPacketConn) SetDeadline(time.Time) error      { return nil }
func (p *dnsPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (p *dnsPacketConn) SetWriteDeadline(time.Time) error { return nil }

// nextBatch 取出一批队列中的 KCP 帧编成查询 payload（[8B cid]+记录）；队列为空返回 nil,false。
func (p *dnsPacketConn) nextBatch() ([]byte, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.queue) == 0 {
		return nil, false
	}
	payload := make([]byte, 8, p.maxPay)
	copy(payload, p.cid[:])
	for len(p.queue) > 0 {
		pkt := p.queue[0]
		if len(pkt) == 0 || len(pkt) > 0xdf || len(payload)+1+len(pkt) > p.maxPay {
			break
		}
		payload = append(payload, byte(len(pkt)))
		payload = append(payload, pkt...)
		p.queue = p.queue[1:]
	}
	if len(payload) == 8 {
		// 队首帧放不下（MTU 计算正常情况下不会发生）：丢弃，避免堵死队列
		p.queue = p.queue[1:]
	}
	if len(p.queue) == 0 {
		p.queue = nil
	}
	return payload, true
}

func (p *dnsPacketConn) dataSender() {
	for {
		select {
		case <-p.closed:
			return
		case <-p.wake:
		}
		for {
			payload, ok := p.nextBatch()
			if !ok {
				break
			}
			p.exchange(payload)
			select {
			case <-p.closed:
				return
			default:
			}
		}
	}
}

func (p *dnsPacketConn) poller() {
	for {
		select {
		case <-p.closed:
			return
		default:
		}
		payload := make([]byte, 8)
		copy(payload, p.cid[:])
		p.exchange(payload)
		select {
		case <-p.closed:
			return
		case <-time.After(dnsClientPollGap):
		}
	}
}

// exchange 发送一条 DNS 查询（payload 已含 cid）并解析 TXT 应答里的 KCP 帧。
func (p *dnsPacketConn) exchange(payload []byte) {
	var idb [2]byte
	_, _ = rand.Read(idb[:])
	id := binary.BigEndian.Uint16(idb[:])
	query := buildDNSQuery(id, payload, p.domain)
	var resp []byte
	var err error
	switch p.mode {
	case "dns":
		resp, err = p.doUDP(query)
	case "doh":
		resp, err = p.doDoH(query)
	case "dot":
		resp, err = p.doDoT(query)
	default:
		return
	}
	if err != nil {
		dbg("dns[%s] exchange: %v", p.mode, err)
		return
	}
	frames, err := parseDNSReply(resp, id)
	if err != nil {
		dbg("dns[%s] parse reply: %v", p.mode, err)
		return
	}
	for _, f := range frames {
		select {
		case p.in <- f:
		case <-p.closed:
			return
		}
	}
}

func (p *dnsPacketConn) doUDP(query []byte) ([]byte, error) {
	conn, err := net.DialTimeout("udp", p.server, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(dnsUDPTimeout))
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), buf[:n]...), nil
}

func (p *dnsPacketConn) doDoH(query []byte) ([]byte, error) {
	req, err := http.NewRequest("POST", p.server, bytes.NewReader(query))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/dns-message")
	req.Header.Set("Accept", "application/dns-message")
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("doh http status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 65536))
	if err != nil {
		return nil, err
	}
	return body, nil
}

// doDoT 在常驻 TLS 长连接上收发单条 DoT 帧（原版为单连接多帧循环，而非每帧重连）。
// 并发 poller/dataSender 由 dotMu 串行化，避免同一 TLS 流内帧交错；连接异常时关闭并在下一次调用重连。
func (p *dnsPacketConn) doDoT(query []byte) ([]byte, error) {
	p.dotMu.Lock()
	defer p.dotMu.Unlock()
	buf := make([]byte, 2+len(query))
	binary.BigEndian.PutUint16(buf[:2], uint16(len(query)))
	copy(buf[2:], query)

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if p.dotConn == nil {
			d := &net.Dialer{Timeout: 5 * time.Second}
			conn, err := tls.DialWithDialer(d, "tcp", p.dotAddr, &tls.Config{ServerName: p.dotHost, InsecureSkipVerify: true})
			if err != nil {
				lastErr = err
				continue
			}
			p.dotConn = conn
		}
		conn := p.dotConn
		_ = conn.SetDeadline(time.Now().Add(6 * time.Second))
		if _, err := conn.Write(buf); err != nil {
			_ = conn.Close()
			p.dotConn = nil
			lastErr = err
			continue
		}
		var hdr [2]byte
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			_ = conn.Close()
			p.dotConn = nil
			lastErr = err
			continue
		}
		n := int(binary.BigEndian.Uint16(hdr[:]))
		if n < 12 || n > 65535 {
			_ = conn.Close()
			p.dotConn = nil
			lastErr = fmt.Errorf("dot bad reply length %d", n)
			continue
		}
		resp := make([]byte, n)
		if _, err := io.ReadFull(conn, resp); err != nil {
			_ = conn.Close()
			p.dotConn = nil
			lastErr = err
			continue
		}
		return resp, nil
	}
	return nil, lastErr
}

// buildDNSQuery 构造标准查询：QNAME = base32下payload（<=63 label）+ 后缀 domain，QTYPE=TXT。
func buildDNSQuery(id uint16, payload []byte, domain string) []byte {
	enc := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(payload)
	enc = strings.ToLower(enc)
	var labels []string
	for len(enc) > 63 {
		labels = append(labels, enc[:63])
		enc = enc[63:]
	}
	if len(enc) > 0 {
		labels = append(labels, enc)
	}
	if dom := strings.Trim(strings.TrimSpace(domain), "."); dom != "" {
		for _, dl := range strings.Split(dom, ".") {
			if dl != "" {
				labels = append(labels, strings.ToLower(dl))
			}
		}
	}
	msg := make([]byte, 12, 64+len(labels)*20)
	binary.BigEndian.PutUint16(msg[0:2], id)
	binary.BigEndian.PutUint16(msg[2:4], 0x0100) // RD
	binary.BigEndian.PutUint16(msg[4:6], 1)      // QDCOUNT
	for _, l := range labels {
		msg = append(msg, byte(len(l)))
		msg = append(msg, l...)
	}
	msg = append(msg, 0)     // root
	msg = append(msg, 0, 16) // QTYPE TXT
	msg = append(msg, 0, 1)  // QCLASS IN
	return msg
}

// skipDNSName 跳过（可能压缩的）域名，返回下一个字段偏移。
func skipDNSName(msg []byte, off int) (int, bool) {
	for {
		if off >= len(msg) {
			return 0, false
		}
		l := int(msg[off])
		if l == 0 {
			return off + 1, true
		}
		if l&0xc0 == 0xc0 {
			if off+2 > len(msg) {
				return 0, false
			}
			return off + 2, true
		}
		if l&0xc0 != 0 || off+1+l > len(msg) {
			return 0, false
		}
		off += 1 + l
	}
}

// parseDNSReply 解析应答：跳过问题区，逐个 Answer 找 TXT（type 16），
// 拼接 character-string 后按 [u16 BE len][frame] 还原 KCP 帧。
func parseDNSReply(msg []byte, wantID uint16) ([][]byte, error) {
	if len(msg) < 12 {
		return nil, errors.New("short dns reply")
	}
	if binary.BigEndian.Uint16(msg[0:2]) != wantID {
		return nil, errors.New("dns id mismatch")
	}
	if msg[2]&0x80 == 0 {
		return nil, errors.New("not a dns response")
	}
	qd := int(binary.BigEndian.Uint16(msg[4:6]))
	an := int(binary.BigEndian.Uint16(msg[6:8]))
	off := 12
	for i := 0; i < qd; i++ {
		nx, ok := skipDNSName(msg, off)
		if !ok || nx+4 > len(msg) {
			return nil, errors.New("bad dns question")
		}
		off = nx + 4
	}
	var frames [][]byte
	for i := 0; i < an; i++ {
		nx, ok := skipDNSName(msg, off)
		if !ok || nx+10 > len(msg) {
			return nil, errors.New("bad dns answer")
		}
		typ := binary.BigEndian.Uint16(msg[nx : nx+2])
		rdlen := int(binary.BigEndian.Uint16(msg[nx+8 : nx+10]))
		off = nx + 10
		if off+rdlen > len(msg) {
			return nil, errors.New("bad dns rdata")
		}
		rdata := msg[off : off+rdlen]
		off += rdlen
		if typ != 16 {
			continue
		}
		// TXT rdata = 若干 character-string（1B 长度 + 内容），拼成 content
		var content []byte
		for j := 0; j < len(rdata); {
			cl := int(rdata[j])
			j++
			if j+cl > len(rdata) {
				break
			}
			content = append(content, rdata[j:j+cl]...)
			j += cl
		}
		// content = 重复的 [u16 BE 帧长][帧]；空应答为 0 字节
		for k := 0; k+2 <= len(content); {
			ln := int(binary.BigEndian.Uint16(content[k : k+2]))
			k += 2
			if ln == 0 || k+ln > len(content) {
				break
			}
			frames = append(frames, append([]byte(nil), content[k:k+ln]...))
			k += ln
		}
	}
	return frames, nil
}

// dialDNS 建立 dns/doh/dot 传输的 KCP 客户端会话（无加密、无 FEC，参数与服务器 dnsAcceptLoop 对称）。
func dialDNS(cfg *Config) (streamConn, error) {
	pc, err := newDNSPacketConn(cfg)
	if err != nil {
		return nil, err
	}
	pc.start()
	var cb [4]byte
	_, _ = rand.Read(cb[:])
	conv := binary.LittleEndian.Uint32(cb[:])
	if conv == 0 || conv == 0xffffffff {
		conv = 0x12345678
	}
	s := newKCPSession(conv, 0, 0, nil, pc, true, dnsClientAddr{}, nil)
	s.SetStreamMode(true)
	s.SetWindowSize(64, 64)
	s.SetNoDelay(0, 10, 0, 1)
	s.SetACKNoDelay(true)
	s.SetWriteDelay(true)
	s.SetMtu(pc.mtu)
	return s, nil
}
