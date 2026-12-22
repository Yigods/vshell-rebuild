package core

// OSS 隧道（Mode = oss）—— 第 82 轮真客户端抓包还原。
//
// 原程序把「虚连接协议」（和 kcp/dns 完全同一套：ShortLen("4.9.3")×2 → 32B
// md5hex("4.9.3") → 客户端密钥 → "sucs" → role）跑在一个对象存储的 HTTP
// 信箱上。服务端不绑任何本地端口，只当 HTTP 客户端去轮询对象存储：
//
//	公告频道固定名字 "logo"：
//	  GET  <base>/md5("logo")w.jpg          轮询客户端公告（body 是 "<ip:port>"）
//	  PUT  <base>/md5("logo")r.jpg          body = "<公告>|sso|ok"（回执）
//	每个公告过的 name（比如 "127.0.0.1:57210"）就是一个独立的虚连接频道：
//	  服务端 GET  <base>/md5(name)w.jpg     收客户端发的包
//	  服务端 PUT  <base>/md5(name)r.jpg     发服务端包
//	  （客户端反过来：PUT w.jpg 发、GET r.jpg 收）
//
// 每个对象里一次只放一个包，线上格式（实测解密后）：
//
//	[16B 随机 IV][AES-256-CFB 密文]
//	key = md5hex(EncryptSalt)（32 个 ascii 十六进制字符当 32 字节 AES 密钥），
//	IV 就是前面那 16 个随机字节；密文里的明文是：
//	  [u32 crc32(其后全部明文)][消息]...
//	  消息 = [u32 cid][u16 typ][u16 f2][u32 a][u32 c][u32 d][u32 len][len B]
//	  typ 0x51 数据 / 0x52 ack；f2 数据 0x400 / ack 0x3ff
//	  a = 消息 id（每次重发换新值）、c = 发送序号、d = 已收到的数据消息数
//	一个对象里可以拼多条消息（官方常把 ack+数据 合进同一次 PUT），
//	所以明文开头只有一个 4B crc32 前缀，之后是 24B 头 + data 的消息序列。
//	（与 dns 隧道同一套 chan 可靠层，只是没有 8B 会话 id / 1B cmd。）

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"vshell/rebuild/internal/logx"
	"vshell/rebuild/internal/model"
)

const (
	ossLogoName = "logo"
	ossTypeData = 0x51
	ossTypeAck  = 0x52
	ossF2Data   = 0x400
	ossF2Ack    = 0x3ff
	ossMsgHdr   = 24 // cid4 + typ2 + f2 2 + a4 + c4 + d4 + len4
	ossPrefix   = 4  // crc32(其后全部明文)，小端
	ossPoll     = 300 * time.Millisecond
	ossRetrans  = 250 * time.Millisecond
	ossChunk    = 1024
	ossZombie   = 15 * time.Second
	ossIdle     = 90 * time.Second
)

type ossStrAddr string

func (a ossStrAddr) Network() string { return "oss" }
func (a ossStrAddr) String() string  { return string(a) }

// ossMsg 是隧道层的一条消息（数据 / ack）。
type ossMsg struct {
	typ  uint16
	f2   uint16
	a    uint32
	c    uint32
	d    uint32
	data []byte
	at   time.Time
}

// encodeOSSPacket 把若干条消息编成一包明文（[crc32][消息]...）。
func encodeOSSPacket(cid uint32, msgs []ossMsg) []byte {
	n := 0
	for _, m := range msgs {
		n += ossMsgHdr + len(m.data)
	}
	pt := make([]byte, ossPrefix+n)
	body := pt[ossPrefix:]
	for _, m := range msgs {
		binary.LittleEndian.PutUint32(body[0:4], cid)
		binary.LittleEndian.PutUint16(body[4:6], m.typ)
		binary.LittleEndian.PutUint16(body[6:8], m.f2)
		binary.LittleEndian.PutUint32(body[8:12], m.a)
		binary.LittleEndian.PutUint32(body[12:16], m.c)
		binary.LittleEndian.PutUint32(body[16:20], m.d)
		binary.LittleEndian.PutUint32(body[20:24], uint32(len(m.data)))
		copy(body[24:], m.data)
		body = body[ossMsgHdr+len(m.data):]
	}
	binary.LittleEndian.PutUint32(pt[0:4], crc32.ChecksumIEEE(pt[ossPrefix:]))
	return pt
}

type ossTunnel struct {
	mgr  *Manager
	ln   *model.Listener
	base string
	key  []byte
	hc   *http.Client

	mu     sync.Mutex
	conns  map[string]*ossConn
	closed bool
	stop   chan struct{}
}

func ossStart(m *Manager, l *model.Listener) (io.Closer, error) {
	base := strings.TrimRight(strings.TrimSpace(l.OssUrl), "/")
	t := &ossTunnel{
		mgr:   m,
		ln:    l,
		base:  base,
		key:   []byte(md5hex(l.EncryptSalt)),
		hc:    &http.Client{Timeout: 5 * time.Second},
		conns: map[string]*ossConn{},
		stop:  make(chan struct{}),
	}
	go t.loop()
	logx.Debugf("listener %d oss 启动 base=%s", l.Id, base)
	return t, nil
}

func (t *ossTunnel) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	close(t.stop)
	cs := make([]*ossConn, 0, len(t.conns))
	for _, c := range t.conns {
		cs = append(cs, c)
	}
	t.conns = map[string]*ossConn{}
	t.mu.Unlock()
	for _, c := range cs {
		_ = c.Close()
	}
	return nil
}

// ---- HTTP 对象读写 ----

func (t *ossTunnel) objPath(name, ext string) string {
	return t.base + "/" + md5hex(name) + ext
}

func (t *ossTunnel) get(name, ext string) ([]byte, bool) {
	req, err := http.NewRequest("GET", t.objPath(name, ext), nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("User-Agent", "fasthttp")
	resp, err := t.hc.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, false
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil || len(b) == 0 {
		return nil, false
	}
	return b, true
}

func (t *ossTunnel) put(name, ext string, data []byte) {
	req, err := http.NewRequest("PUT", t.objPath(name, ext), bytes.NewReader(data))
	if err != nil {
		return
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("User-Agent", "fasthttp")
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := t.hc.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}

// ---- 封包 / 解包（AES-256-CFB，key = md5hex(salt)，IV 前缀 16B 随机） ----

func (t *ossTunnel) seal(pt []byte) []byte {
	b := make([]byte, 16+len(pt))
	if _, err := randRead(b[:16]); err != nil {
		return nil
	}
	blk, err := aes.NewCipher(t.key)
	if err != nil {
		return nil
	}
	cipher.NewCFBEncrypter(blk, b[:16]).XORKeyStream(b[16:], pt)
	return b
}

func (t *ossTunnel) open(ct []byte) ([]byte, bool) {
	if len(ct) < 16+ossPrefix+ossMsgHdr {
		return nil, false
	}
	blk, err := aes.NewCipher(t.key)
	if err != nil {
		return nil, false
	}
	out := make([]byte, len(ct)-16)
	cipher.NewCFBDecrypter(blk, ct[:16]).XORKeyStream(out, ct[16:])
	if binary.LittleEndian.Uint32(out[0:4]) != crc32.ChecksumIEEE(out[4:]) {
		return nil, false
	}
	return out, true
}

// ---- 轮询 ----

func (t *ossTunnel) loop() {
	tk := time.NewTicker(ossPoll)
	defer tk.Stop()
	for {
		select {
		case <-t.stop:
			return
		case <-tk.C:
		}
		t.tick()
	}
}

func ossValidPeer(name string) bool {
	host, port, err := net.SplitHostPort(name)
	if err != nil || host == "" || port == "" {
		return false
	}
	return true
}

func (t *ossTunnel) tick() {
	// 1) 公告频道：读 "logo" 的 w.jpg，回 "<公告>|sso|ok" 到 r.jpg
	if body, ok := t.get(ossLogoName, "w.jpg"); ok {
		if name := string(body); ossValidPeer(name) {
			t.addPeer(name)
			reply := make([]byte, 0, len(body)+7)
			reply = append(reply, body...)
			reply = append(reply, "|sso|ok"...)
			t.put(ossLogoName, "r.jpg", reply)
		}
	}
	// 2) 各频道：读 w.jpg → 喂给连接；再把待发的推出去
	t.mu.Lock()
	cs := make([]*ossConn, 0, len(t.conns))
	for _, c := range t.conns {
		cs = append(cs, c)
	}
	t.mu.Unlock()
	for _, c := range cs {
		if body, ok := t.get(c.name, "w.jpg"); ok {
			c.onPacket(body)
		}
		c.flush()
		c.reap()
	}
}

func (t *ossTunnel) addPeer(name string) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	if _, ok := t.conns[name]; ok {
		if c := t.conns[name]; c != nil {
			c.mu.Lock()
			c.lastIn = time.Now()
			c.mu.Unlock()
		}
		t.mu.Unlock()
		return
	}
	c := &ossConn{tun: t, name: name, wake: make(chan struct{}), lastIn: time.Now()}
	t.conns[name] = c
	t.mu.Unlock()
	logx.Debugf("listener %d oss 新节点 %s", t.ln.Id, name)
	t.mgr.track(t.ln.Id, c, true)
	go func() {
		t.mgr.srv.serve(t.ln, c)
		t.mgr.track(t.ln.Id, c, false)
		c.Close()
	}()
}

func (t *ossTunnel) delPeer(c *ossConn) {
	t.mu.Lock()
	if t.conns[c.name] == c {
		delete(t.conns, c.name)
	}
	t.mu.Unlock()
}

// ---- ossConn：一条虚连接，实现 net.Conn ----

type ossConn struct {
	tun  *ossTunnel
	name string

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
	acks     []ossMsg

	out      []byte
	sendC    uint32
	unacked  []*ossMsg
	lastIn   time.Time
	closedAt time.Time
}

func (c *ossConn) notifyLocked() {
	close(c.wake)
	c.wake = make(chan struct{})
}

func (c *ossConn) Read(p []byte) (int, error) {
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

func (c *ossConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, io.ErrClosedPipe
	}
	c.out = append(c.out, p...)
	return len(p), nil
}

// Close 只做逻辑关闭；留 15s 僵尸期把尾巴（01+VerifyKey）冲出去。
func (c *ossConn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.closedAt = time.Now()
	c.notifyLocked()
	c.mu.Unlock()
	time.AfterFunc(ossZombie, func() {
		c.tun.mu.Lock()
		if c.tun.conns[c.name] == c {
			delete(c.tun.conns, c.name)
		}
		c.tun.mu.Unlock()
	})
	return nil
}

func (c *ossConn) LocalAddr() net.Addr  { return ossStrAddr("oss") }
func (c *ossConn) RemoteAddr() net.Addr { return ossStrAddr(c.name) }

func (c *ossConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.rdl, c.wdl = t, t
	c.notifyLocked()
	c.mu.Unlock()
	return nil
}

func (c *ossConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.rdl = t
	c.notifyLocked()
	c.mu.Unlock()
	return nil
}

func (c *ossConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.wdl = t
	c.mu.Unlock()
	return nil
}

// reap 把很久没动静的频道删掉。
func (c *ossConn) reap() {
	c.mu.Lock()
	idle := time.Since(c.lastIn) > ossIdle
	closed := c.closed && time.Since(c.closedAt) > ossZombie
	c.mu.Unlock()
	if idle || closed {
		c.tun.delPeer(c)
	}
}

// onPacket 处理一个从对象里读到的包（密文，可能含多条消息）。
func (c *ossConn) onPacket(ct []byte) {
	pt, ok := c.tun.open(ct)
	if !ok {
		return
	}
	body := pt[ossPrefix:]
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(body) >= ossMsgHdr {
		cid := binary.LittleEndian.Uint32(body[0:4])
		typ := binary.LittleEndian.Uint16(body[4:6])
		a := binary.LittleEndian.Uint32(body[8:12])
		cs := binary.LittleEndian.Uint32(body[12:16])
		d := binary.LittleEndian.Uint32(body[16:20])
		ln := binary.LittleEndian.Uint32(body[20:24])
		if ln > 1<<20 || ossMsgHdr+int(ln) > len(body) {
			return
		}
		data := body[ossMsgHdr : ossMsgHdr+ln]
		body = body[ossMsgHdr+ln:]
		if c.cid == 0 {
			c.cid = cid
		}
		c.lastIn = time.Now()
		c.dropAckedLocked(d)
		switch typ {
		case ossTypeData:
			c.acceptLocked(cs, data)
			c.acks = append(c.acks, ossMsg{typ: ossTypeAck, f2: ossF2Ack, a: a, c: cs, d: c.recvCnt})
		case ossTypeAck:
			c.ackOneLocked(a, cs)
		}
	}
}

// acceptLocked 按 c 序号收数据（乱序缓存 + 去重）。
func (c *ossConn) acceptLocked(cs uint32, data []byte) {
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
	}
}

func (c *ossConn) dropAckedLocked(d uint32) {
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

func (c *ossConn) ackOneLocked(a, cs uint32) {
	for i, m := range c.unacked {
		if m.c == cs && (a == 0 || m.a == a) {
			c.unacked = append(c.unacked[:i], c.unacked[i+1:]...)
			return
		}
	}
}

// collectLocked 组装这次要推出去的包：ack → 重传 → 新数据。
func (c *ossConn) collectLocked() []ossMsg {
	if c.cid == 0 {
		return nil
	}
	var out []ossMsg
	for len(c.acks) > 0 {
		out = append(out, c.acks[0])
		c.acks = c.acks[1:]
	}
	now := time.Now()
	for _, m := range c.unacked {
		if now.Sub(m.at) < ossRetrans {
			continue
		}
		m.at = now
		out = append(out, *m)
	}
	for len(c.out) > 0 {
		n := len(c.out)
		if n > ossChunk {
			n = ossChunk
		}
		m := &ossMsg{typ: ossTypeData, f2: ossF2Data, a: nextOSSMsgID(), c: c.sendC,
			d: c.recvCnt, data: append([]byte(nil), c.out[:n]...), at: now}
		c.sendC++
		c.out = c.out[n:]
		c.unacked = append(c.unacked, m)
		out = append(out, *m)
	}
	return out
}

// flush 把待发消息打包成一次 PUT 推到 r.jpg。
func (c *ossConn) flush() {
	c.mu.Lock()
	cid := c.cid
	msgs := c.collectLocked()
	c.mu.Unlock()
	if cid == 0 || len(msgs) == 0 {
		return
	}
	pt := encodeOSSPacket(cid, msgs)
	ct := c.tun.seal(pt)
	if ct == nil {
		return
	}
	c.tun.put(c.name, "r.jpg", ct)
}

// nextOSSMsgID 生成单调递增的消息 id（原版是 time 毫秒量级的递增数）。
var (
	ossMsgMu   sync.Mutex
	ossMsgLast uint32
	ossStartAt = time.Now().Add(-30 * time.Minute)
)

func nextOSSMsgID() uint32 {
	ossMsgMu.Lock()
	defer ossMsgMu.Unlock()
	n := uint32(time.Since(ossStartAt).Milliseconds()) + 1
	if n <= ossMsgLast {
		n = ossMsgLast + 1
	}
	ossMsgLast = n
	return n
}
