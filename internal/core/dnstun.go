package core

// DNS 隧道（Mode = dns / doh / dot）—— 第 81 轮真客户端抓包还原。
//
// 原版把「虚连接协议」（和 kcp 完全同一套：ShortLen("4.9.3")×2 → 32B md5hex("4.9.3")
// → 客户端密钥 → "sucs" → role）跑在 DNS TXT 查询/应答之上。三种模式在服务端都是
// 同一个 UDP 上的 DNS 服务器（实测 ss：dns/doh/dot 都绑 UDP），差异只在客户端
// 怎么把查询送出去（直连 UDP / DoH / DoT）。
//
// 线上的格式（真客户端 + 官方监听器，UDP 中继抓包）：
//
//	查询  QNAME = base32(小写, 无 padding)(消息) 按 ≤63 切 label + DNSDomain，qtype=TXT
//	应答  1 条 TXT RR（TTL 60），rdata 单字符串 = 若干 [u16 len][记录] 拼接，
//	      flags 0x8400（QR|RA），附加段回显查询里的 OPT 记录
//	非隧道查询：flags 0x8403（NXDOMAIN），question 原样回显，an=0、ar=0
//
// 查询消息：
//
//	[8B 会话id][1B cmd: 0xe3 数据 / 0xe8 轮询][4B 随机]
//	[u32 cid][u16 typ: 0x51 数据 / 0x52 ack][u16 f2][u32 a][u32 c][u32 d][u32 len][len B]
//
// 应答记录：
//
//	[u16 len][u32 cid][u16 typ][u16 f2][u32 a][u32 c][u32 d][u32 len][len B]
//
// 字段语义（从官方往来包看出来）：a = 消息 id（ack 里是被确认方的 id），
// c = 发送序号（0 起；ack 里是被确认的序号），d = 已收到的数据消息数（累计），
// f2：数据消息恒 64，ack 63（偶发 62/31，照官方给 63 即可）。

import (
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vshell/rebuild/internal/logx"
	"vshell/rebuild/internal/model"
)

const (
	dnsCmdData   = 0xe3
	dnsCmdPoll   = 0xe8
	dnsTypeData  = 0x51
	dnsTypeAck   = 0x52
	dnsF2Data    = 64
	dnsF2Ack     = 63
	dnsChunk     = 116 // 单条数据消息最多带的字节数（客户端同款）
	dnsTTL       = 60
	dnsMaxTXT    = 250 // TXT 单字符串上限
	dnsRetrans   = 250 * time.Millisecond
	dnsZombieTTL = 15 * time.Second
)

var dnsB32 = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

var dnsProcStart = time.Now()
var dnsMsgSeq atomic.Uint32

func nextDNSMsgID() uint32 {
	n := uint32(time.Since(dnsProcStart).Milliseconds()) + 1
	if v := dnsMsgSeq.Load(); n <= v {
		n = v + 1
	}
	dnsMsgSeq.Store(n)
	return n
}

// dnsMsg 是隧道层的一条消息（数据 / ack）。
type dnsMsg struct {
	typ  uint16
	f2   uint16
	a    uint32
	c    uint32
	d    uint32
	data []byte
	at   time.Time
}

func encodeDNSRecord(cid uint32, m dnsMsg) []byte {
	b := make([]byte, 26+len(m.data))
	binary.BigEndian.PutUint16(b[0:2], uint16(24+len(m.data)))
	binary.LittleEndian.PutUint32(b[2:6], cid)
	binary.LittleEndian.PutUint16(b[6:8], m.typ)
	binary.LittleEndian.PutUint16(b[8:10], m.f2)
	binary.LittleEndian.PutUint32(b[10:14], m.a)
	binary.LittleEndian.PutUint32(b[14:18], m.c)
	binary.LittleEndian.PutUint32(b[18:22], m.d)
	binary.LittleEndian.PutUint32(b[22:26], uint32(len(m.data)))
	copy(b[26:], m.data)
	return b
}

// ---- DNS 报文解析 ----

// dnsParsed 是一条 DNS 线格式报文的解析结果。
//
// 第 92 轮（拿畸形报文逐条对拍官方）才把官方的边界量出来：官方是按 header 里的
// **counts 把整条报文走完**的，走不齐就一个字都不回；而且：
//   - QR=1（是应答不是查询）→ 不回
//   - QDCOUNT != 1（0 条、2 条…）→ 回 FORMERR（flags 0x8001、qd 原样、只回显问题段）
//   - OPCODE != 0 → 回 NOTIMP（flags 0x8404、问题段原样回显）
//   - 附加段里带 OPT（EDNS0）→ 正常应答并把 OPT 原样回显；其它类型的附加记录 → 不回
type dnsParsed struct {
	labels [][]byte
	qEnd   int // 问题段结束偏移
	qtype  uint16
	opt    []byte // 附加段里的 OPT 原始字节（只有 type 41 才认）
	qd     int
	opcode int
	qr     bool
	ok     bool
}

// skipDNSName 跳过一个域名，返回新的偏移。压缩指针（0xc0）算 2 字节。
func skipDNSName(pkt []byte, off int) (int, bool) {
	for {
		if off >= len(pkt) {
			return 0, false
		}
		n := int(pkt[off])
		if n == 0 {
			return off + 1, true
		}
		if n&0xc0 == 0xc0 {
			if off+2 > len(pkt) {
				return 0, false
			}
			return off + 2, true
		}
		if n&0xc0 != 0 || off+1+n > len(pkt) {
			return 0, false
		}
		off += 1 + n
	}
}

// parseDNSQuery 解析整条报文：问题段（第一条的 labels / qtype / qEnd）、
// answer / authority / additional 各段（按 counts 走完，附加段里挑出 OPT）。
func parseDNSQuery(pkt []byte) dnsParsed {
	var r dnsParsed
	if len(pkt) < 12 {
		return r
	}
	r.qd = int(binary.BigEndian.Uint16(pkt[4:6]))
	an := int(binary.BigEndian.Uint16(pkt[6:8]))
	ns := int(binary.BigEndian.Uint16(pkt[8:10]))
	ar := int(binary.BigEndian.Uint16(pkt[10:12]))
	flags := binary.BigEndian.Uint16(pkt[2:4])
	r.qr = flags&0x8000 != 0
	r.opcode = int(flags>>11) & 0xf

	off := 12
	for i := 0; i < r.qd; i++ {
		start := off
		labels, off2, ok := parseQName(pkt, off)
		if !ok || off2+4 > len(pkt) {
			return r
		}
		if i == 0 {
			r.labels = labels
			r.qtype = binary.BigEndian.Uint16(pkt[off2 : off2+2])
		}
		off = off2 + 4
		if i == r.qd-1 {
			// 记下"第一条问题结束"的位置（qEnd 用于回显：官方回显的是**整段**
			// 问题段，这里给调用方的是第一条问题的结束偏移——只在 qd==1 时用）
			r.qEnd = off
		}
		_ = start
	}
	// answer + authority：照样走完（内容不看）
	skipRR := func(n int, collectOpt bool) bool {
		for i := 0; i < n; i++ {
			start := off
			o, ok := skipDNSName(pkt, off)
			if !ok || o+10 > len(pkt) {
				return false
			}
			rtype := binary.BigEndian.Uint16(pkt[o : o+2])
			rdlen := int(binary.BigEndian.Uint16(pkt[o+8 : o+10]))
			o += 10 + rdlen
			if o > len(pkt) {
				return false
			}
			off = o
			if collectOpt && rtype == 41 && r.opt == nil {
				r.opt = pkt[start:off]
			}
		}
		return true
	}
	if !skipRR(an, false) || !skipRR(ns, false) || !skipRR(ar, true) {
		return r
	}
	if off != len(pkt) {
		// header 的 counts 和实际字节数对不上 → 官方一个字都不回
		return r
	}
	r.ok = true
	return r
}

// parseQName 读一个（未压缩的）域名，返回 labels 和下一个偏移。
func parseQName(pkt []byte, off int) ([][]byte, int, bool) {
	var labels [][]byte
	for {
		if off >= len(pkt) {
			return nil, 0, false
		}
		n := int(pkt[off])
		if n == 0 {
			return labels, off + 1, true
		}
		if n&0xc0 != 0 || off+1+n > len(pkt) {
			return nil, 0, false
		}
		labels = append(labels, pkt[off+1:off+1+n])
		off += 1 + n
	}
}

// appendNameCompressed 把 labels 写进 out，写过/出现过的后缀用 2 字节指针指回去
// （pos 是"小写后缀 → 报文里的绝对偏移"）。
func appendNameCompressed(out []byte, labels [][]byte, pos map[string]int) []byte {
	for i := 0; i < len(labels); i++ {
		key := strings.ToLower(strings.Join(byteStrs(labels[i:]), "."))
		if off, ok := pos[key]; ok && off < 0x4000 {
			return append(out, byte(0xc0|off>>8), byte(off))
		}
		pos[key] = len(out)
		out = append(out, byte(len(labels[i])))
		out = append(out, labels[i]...)
	}
	return append(out, 0)
}

func byteStrs(ls [][]byte) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = string(l)
	}
	return out
}

// dnsBuildErr 造错误应答（FORMERR / NOTIMP）：qd 原样、an=ns=0、回显问题段，
// 有 OPT 就一并回显。
func dnsBuildErr(pkt []byte, qd, qEnd int, opt []byte, flags uint16) []byte {
	out := make([]byte, 0, 512)
	out = append(out, pkt[0], pkt[1])
	out = append(out, byte(flags>>8), byte(flags))
	out = append(out, byte(qd>>8), byte(qd))
	out = append(out, 0, 0, 0, 0) // an=0 ns=0
	if opt != nil {
		out = append(out, 0, 1)
	} else {
		out = append(out, 0, 0)
	}
	// 问题段回显：官方**会做名字压缩**（第 92 轮：qd=2 时第二条的 "vs" 后缀写成了
	// 指向第一条的 c00e 指针，30 字节；直接原样抄是 32 字节）。这里按后缀表压一遍。
	pos := map[string]int{}
	off := 12
	for i := 0; i < qd; i++ {
		labels, no, ok := parseQName(pkt, off)
		if !ok || no+4 > len(pkt) || no+4 > qEnd {
			break
		}
		out = appendNameCompressed(out, labels, pos)
		out = append(out, pkt[no:no+4]...)
		off = no + 4
	}
	if opt != nil {
		out = append(out, opt...)
	}
	return out
}

// dnsBuildReply 造应答。ans=true 时带 1 条 TXT 记录（records 为空就是"空
// 字符串"记录 rdlen=1/rdata=00，官方 nothing-to-send 就是这个形态）；
// ans=false 时 an=0（NXDOMAIN）：flags 0x8403、question 回显、OPT 也回显。
func dnsBuildReply(pkt []byte, qEnd int, opt []byte, flags uint16, records []byte, ans bool) []byte {
	out := make([]byte, 0, 512)
	out = append(out, pkt[0], pkt[1])
	out = append(out, byte(flags>>8), byte(flags))
	out = append(out, 0, 1) // qd
	if ans {
		out = append(out, 0, 1)
	} else {
		out = append(out, 0, 0)
	}
	out = append(out, 0, 0) // ns
	if opt != nil {
		out = append(out, 0, 1)
	} else {
		out = append(out, 0, 0)
	}
	out = append(out, pkt[12:qEnd]...)
	if ans {
		out = append(out, 0xc0, 0x0c, 0x00, 0x10, 0x00, 0x01)
		out = append(out, 0, 0, 0, dnsTTL)
		// rdata：若干 character-string（每条 ≤255）
		var rdata []byte
		for i := 0; i < len(records); i += 255 {
			j := i + 255
			if j > len(records) {
				j = len(records)
			}
			rdata = append(rdata, byte(j-i))
			rdata = append(rdata, records[i:j]...)
		}
		if len(records) == 0 {
			rdata = []byte{0} // 空字符串
		}
		out = append(out, byte(len(rdata)>>8), byte(len(rdata)))
		out = append(out, rdata...)
	}
	if opt != nil {
		out = append(out, opt...)
	}
	return out
}

// ---- 隧道 ----

type dnsTunnel struct {
	mgr *Manager
	ln  *model.Listener
	pc  net.PacketConn
	dom []string // DNSDomain 的 label（小写）

	mu     sync.Mutex
	conns  map[string]*dnsConn
	closed bool
}

func dnsStart(m *Manager, l *model.Listener, addr string) (io.Closer, error) {
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	t := &dnsTunnel{mgr: m, ln: l, pc: pc, conns: map[string]*dnsConn{}}
	dom := strings.TrimSuffix(strings.TrimSpace(l.DNSDomain), ".")
	for _, p := range strings.Split(dom, ".") {
		if p != "" {
			t.dom = append(t.dom, strings.ToLower(p))
		}
	}
	go t.loop()
	// 第 112 轮：官方的 doh/dot 监听器**只绑 UDP**（实测 TCP connect 直接被拒：
	// `sh /tmp/dohbind.py` 三个模式全是 udp=bound / tcp=ConnectionRefused）。
	// 真客户端用 doh 时 PublicDNS 指向的是公网 DoH 解析器（HTTPS），解析器再把
	// 查询用普通 UDP DNS 打到监听器上 —— 所以服务端自己不需要 TLS。
	// 原来这里另开过一个同端口 TLS 监听（自加的），去掉以对齐官方。
	logx.Debugf("listener %d %s 监听 %s domain=%q", l.Id, l.Mode, addr, connStr(t.dom))
	return t, nil
}

func connStr(a []string) string { return strings.Join(a, ".") }

func (t *dnsTunnel) Close() error {
	t.mu.Lock()
	t.closed = true
	cs := make([]*dnsConn, 0, len(t.conns))
	for _, c := range t.conns {
		cs = append(cs, c)
	}
	t.conns = map[string]*dnsConn{}
	t.mu.Unlock()
	for _, c := range cs {
		_ = c.Close()
	}
	return t.pc.Close()
}

func (t *dnsTunnel) loop() {
	buf := make([]byte, 4096)
	for {
		n, from, err := t.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		pkt := make([]byte, n)
		copy(pkt, buf[:n])
		t.handle(pkt, from)
	}
}

// subdomain 取出后缀 DNSDomain 之前的部分（base32 字符串），不是本域名的查询返回 nil。
func (t *dnsTunnel) subdomain(labels [][]byte) (sub []byte, ours bool) {
	if len(t.dom) == 0 {
		var b []byte
		for _, l := range labels {
			b = append(b, l...)
		}
		return b, true
	}
	if len(labels) < len(t.dom) {
		return nil, false
	}
	for i, d := range t.dom {
		l := labels[len(labels)-len(t.dom)+i]
		if !strings.EqualFold(string(l), d) {
			return nil, false
		}
	}
	var b []byte
	for _, l := range labels[:len(labels)-len(t.dom)] {
		b = append(b, l...)
	}
	return b, true
}

func (t *dnsTunnel) handle(pkt []byte, from net.Addr) {
	resp := t.process(pkt, from)
	if resp == nil {
		return
	}
	if _, err := t.pc.WriteTo(resp, from); err != nil {
		logx.Debugf("listener %d %s 回包失败: %v", t.ln.Id, t.ln.Mode, err)
	}
}

// process 处理一个 DNS 线格式报文，返回应答报文（不认识的包返回 nil）。
// UDP / DoH / DoT 三种入口共用它。
func (t *dnsTunnel) process(pkt []byte, from net.Addr) []byte {
	pr := parseDNSQuery(pkt)
	if !pr.ok || pr.qr {
		return nil
	}
	if pr.qd != 1 {
		return dnsBuildErr(pkt, pr.qd, pr.qEnd, pr.opt, 0x8001)
	}
	if pr.opcode != 0 {
		return dnsBuildErr(pkt, pr.qd, pr.qEnd, pr.opt, 0x8404)
	}
	labels, qEnd, qtype, opt := pr.labels, pr.qEnd, pr.qtype, pr.opt
	sub, ours := t.subdomain(labels)
	if !ours {
		// 不是本域名的查询：官方回 NXDOMAIN 但 **AA=0**（flags 0x8003，
		// 第 92 轮对拍：other.com → 0x8003，而本域名（含"就是 t.vs 本身"）
		// 但 qtype 不对 → 0x8403）。
		return dnsBuildReply(pkt, qEnd, opt, 0x8003, nil, false)
	}
	if qtype != 16 {
		return dnsBuildReply(pkt, qEnd, opt, 0x8403, nil, false)
	}
	up := strings.ToUpper(string(sub))
	if pad := (8 - len(up)%8) % 8; pad > 0 {
		up += strings.Repeat("=", pad)
	}
	payload, err := base32.StdEncoding.DecodeString(up)
	if err != nil || len(payload) < 13 {
		return dnsBuildReply(pkt, qEnd, opt, 0x8403, nil, false)
	}
	sid := string(payload[:8])
	cmd := payload[8]
	body := payload[13:]
	c := t.getConn(sid, from, cmd == dnsCmdData)
	if c == nil {
		// 不认识的会话 + 轮询（或未支持的命令）：官方回一条空 TXT（an=1、空串）
		if cmd == dnsCmdPoll || cmd == dnsCmdData {
			return dnsBuildReply(pkt, qEnd, opt, 0x8400, nil, true)
		}
		return dnsBuildReply(pkt, qEnd, opt, 0x8403, nil, false)
	}
	var recs []byte
	switch cmd {
	case dnsCmdData:
		recs = c.onData(body)
	case dnsCmdPoll:
		recs = c.onPoll()
	default:
		return dnsBuildReply(pkt, qEnd, opt, 0x8403, nil, false)
	}
	return dnsBuildReply(pkt, qEnd, opt, 0x8400, recs, true)
}

func (t *dnsTunnel) getConn(sid string, from net.Addr, create bool) *dnsConn {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	if c, ok := t.conns[sid]; ok {
		c.mu.Lock()
		if c.raddr == nil || c.raddr.String() != from.String() {
			c.raddr = from
		}
		c.mu.Unlock()
		t.mu.Unlock()
		return c
	}
	if !create {
		t.mu.Unlock()
		return nil
	}
	c := &dnsConn{tun: t, sid: sid, raddr: from, wake: make(chan struct{})}
	t.conns[sid] = c
	t.mu.Unlock()
	logx.Debugf("listener %d dns 新会话 %x from %v", t.ln.Id, sid, from)
	t.mgr.track(t.ln.Id, c, true)
	go func() {
		t.mgr.srv.serve(t.ln, c)
		t.mgr.track(t.ln.Id, c, false)
		c.Close()
	}()
	return c
}

// ---- dnsConn：一条虚连接，实现 net.Conn ----

type dnsConn struct {
	tun   *dnsTunnel
	sid   string
	raddr net.Addr

	mu     sync.Mutex
	cid    uint32
	in     []byte
	closed bool
	rdl    time.Time
	wdl    time.Time
	wake   chan struct{}

	recvNext uint32
	recvCnt  uint32
	ooo      map[uint32][]byte
	acks     []dnsMsg

	out     []byte
	sendC   uint32
	unacked []*dnsMsg
	lastIn  time.Time
}

func (c *dnsConn) notifyLocked() {
	close(c.wake)
	c.wake = make(chan struct{})
}

func (c *dnsConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	for {
		if len(c.in) > 0 {
			n := copy(p, c.in)
			c.in = c.in[n:]
			c.mu.Unlock()
			return n, nil
		}
		if c.closed {
			c.mu.Unlock()
			return 0, io.EOF
		}
		if !c.rdl.IsZero() && !time.Now().Before(c.rdl) {
			c.mu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		ch := c.wake
		dl := c.rdl
		c.mu.Unlock()
		if dl.IsZero() {
			<-ch
		} else {
			tm := time.NewTimer(time.Until(dl))
			select {
			case <-ch:
				tm.Stop()
			case <-tm.C:
			}
		}
		c.mu.Lock()
	}
}

func (c *dnsConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, io.ErrClosedPipe
	}
	c.out = append(c.out, p...)
	return len(p), nil
}

// Close 只把连接标成"逻辑关闭"（Read 立刻 EOF，会话协程退出），但**不**从
// tunnel 表里删——原版在写完 01+key 之后 2ms 就关连接，而 DNS 上数据要等客户端
// 下一次轮询才带出去；立刻删表会让客户端再也拿不到那 17 字节。这里留个
// 「僵尸期」：过期或者被别的会话顶掉时再删。
func (c *dnsConn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.notifyLocked()
	c.mu.Unlock()
	time.AfterFunc(dnsZombieTTL, func() {
		t := c.tun
		t.mu.Lock()
		if t.conns[c.sid] == c {
			delete(t.conns, c.sid)
		}
		t.mu.Unlock()
	})
	return nil
}

func (c *dnsConn) LocalAddr() net.Addr { return c.tun.pc.LocalAddr() }

// dnsVirtualAddr 是 DNS 虚连接的对端地址：官方把 8 字节会话 id 的 16 位小写 hex
// 当作 RemoteAddr（真客户端 dns/doh/dot 对拍 /client/list Addr 实测为 16 位 hex，
// 第 135 轮）。底层 UDP 的 raddr 只用于回包，不再暴露成 Addr。
type dnsVirtualAddr string

func (a dnsVirtualAddr) Network() string { return "dns" }
func (a dnsVirtualAddr) String() string  { return string(a) }

func (c *dnsConn) RemoteAddr() net.Addr {
	return dnsVirtualAddr(hex.EncodeToString([]byte(c.sid)))
}

func (c *dnsConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.rdl, c.wdl = t, t
	c.notifyLocked()
	c.mu.Unlock()
	return nil
}

func (c *dnsConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.rdl = t
	c.notifyLocked()
	c.mu.Unlock()
	return nil
}

func (c *dnsConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.wdl = t
	c.mu.Unlock()
	return nil
}

// onPoll 处理轮询（cmd 0xe8）：把待发的东西冲出去。
func (c *dnsConn) onPoll() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.collectLocked()
}

// onData 处理查询里的消息。
func (c *dnsConn) onData(body []byte) []byte {
	if len(body) < 24 {
		return nil
	}
	cid := binary.LittleEndian.Uint32(body[0:4])
	typ := binary.LittleEndian.Uint16(body[4:6])
	a := binary.LittleEndian.Uint32(body[8:12])
	cs := binary.LittleEndian.Uint32(body[12:16])
	d := binary.LittleEndian.Uint32(body[16:20])
	ln := binary.LittleEndian.Uint32(body[20:24])
	if ln > 1<<20 || 24+int(ln) > len(body) {
		return nil
	}
	data := body[24 : 24+ln]

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cid == 0 {
		c.cid = cid
	}
	c.lastIn = time.Now()
	c.dropAckedLocked(d)
	switch typ {
	case dnsTypeData:
		c.acceptLocked(cs, data)
		f2 := uint16(dnsF2Ack)
		if c.recvCnt <= 1 {
			f2 = 31 // 官方每条连接的第一条 ack 里 f2=0x1f
		}
		c.acks = append(c.acks, dnsMsg{typ: dnsTypeAck, f2: f2, a: a, c: cs, d: c.recvCnt})
	case dnsTypeAck:
		c.ackOneLocked(a, cs)
	}
	return c.collectLocked()
}

// acceptLocked 按 c 序号收数据（支持乱序缓存与重复）。
func (c *dnsConn) acceptLocked(cs uint32, data []byte) {
	switch {
	case cs == c.recvNext:
		c.in = append(c.in, data...)
		c.recvNext++
		c.recvCnt++
		c.notifyLocked()
		for {
			b, ok := c.ooo[c.recvNext]
			if !ok {
				break
			}
			delete(c.ooo, c.recvNext)
			c.in = append(c.in, b...)
			c.recvNext++
			c.recvCnt++
		}
	case cs > c.recvNext:
		if c.ooo == nil {
			c.ooo = map[uint32][]byte{}
		}
		if _, ok := c.ooo[cs]; !ok {
			c.ooo[cs] = append([]byte(nil), data...)
		}
	default:
		// 重复包：只重发 ack，不重复入流
	}
}

// dropAckedLocked 用对方的累计 d 把已经确认的消息丢掉。
func (c *dnsConn) dropAckedLocked(d uint32) {
	if d == 0 || len(c.unacked) == 0 {
		return
	}
	k := 0
	for _, m := range c.unacked {
		if m.c >= d {
			c.unacked[k] = m
			k++
		}
	}
	c.unacked = c.unacked[:k]
}

func (c *dnsConn) ackOneLocked(a, cs uint32) {
	for i, m := range c.unacked {
		if m.c == cs && (a == 0 || m.a == a) {
			c.unacked = append(c.unacked[:i], c.unacked[i+1:]...)
			return
		}
	}
}

// collectLocked 组装这次应答要带的所有记录：ack → 重传 → 新数据。
func (c *dnsConn) collectLocked() []byte {
	if c.cid == 0 {
		return nil
	}
	var buf []byte
	budget := dnsMaxTXT
	add := func(m dnsMsg) bool {
		rec := encodeDNSRecord(c.cid, m)
		if len(buf) > 0 && len(buf)+len(rec) > budget {
			return false
		}
		buf = append(buf, rec...)
		return true
	}
	// 1) ack
	for len(c.acks) > 0 {
		if !add(c.acks[0]) {
			break
		}
		c.acks = c.acks[1:]
	}
	// 2) 重传超时未确认的
	now := time.Now()
	for _, m := range c.unacked {
		if now.Sub(m.at) < dnsRetrans {
			continue
		}
		if !add(*m) {
			break
		}
		m.at = now
	}
	// 3) 新数据
	for len(c.out) > 0 {
		n := len(c.out)
		if n > dnsChunk {
			n = dnsChunk
		}
		m := &dnsMsg{typ: dnsTypeData, f2: dnsF2Data, a: nextDNSMsgID(), c: c.sendC, d: c.recvCnt,
			data: append([]byte(nil), c.out[:n]...), at: now}
		c.sendC++
		c.out = c.out[n:]
		c.unacked = append(c.unacked, m)
		if !add(*m) {
			break
		}
	}
	return buf
}
