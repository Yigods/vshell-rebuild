package agent

// KCP 传输层（对应原版内嵌的 github.com/xtaci/kcp-go/v5；解码器按 v5.6.30 shardHeap 版移植，编码器保留原版不清尾行为，仅用标准库）：
//   - 报文：UDP 载荷 = [16B nonce][4B LE CRC32(密文体内)] + AES-256 CBC 链式加密（初始向量为 kcp-go 固定
//     initialVector，尾部不足 16B 的部分用当前 tbl 前缀 XOR）；明文 = FEC 头(8B: seqid LE32 + type LE16 + size LE16)
//     + KCP 段。
//   - 加密 key = md5hex(Listener.EncryptSalt) 的 32 字节 ASCII（原版 OjUITH14_B: OALJw12472(vkey) → NewAESBlockCrypt）。
//   - FEC：dataShards=150 / parityShards=3（原版 Mz4OzXIM3(...,0x96,3) 即 ListenWithOptions(laddr, block, 150, 3)）。
//   - 会话级参数（原版 Gtbv6RP9J.IE0U6FJ，accept 后设置）：stream=1、WndSize(1024,1024)、NoDelay(1,10,2,1)、
//     ACKNoDelay=1、WriteDelay=0。

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	kcpNonceSize          = 16
	kcpCrcSize            = 4
	kcpCryptHeaderSize    = kcpNonceSize + kcpCrcSize
	kcpMTULimit           = 1500
	kcpAcceptBacklog      = 128
	kcpMaxFECEncLatency   = 500
	kcpRemoteDiagShards   = 150 // 原版 ListenWithOptions 第三参 0x96
	kcpRemoteParityShards = 3   // 原版 ListenWithOptions 第四参 3
)

var kcpInitialVector = []byte{167, 115, 79, 156, 18, 172, 27, 1, 164, 21, 242, 193, 252, 120, 230, 107}

const kcpDebug = false

var kcpRecoveredDump = map[uint32][]byte{}

const kcpNoFec = false

var (
	errKCPTimeout  = errors.New("timeout")
	errKCPClosed   = io.ErrClosedPipe
	errKCPNotOwner = errors.New("invalid operation")
)

// ---- BlockCrypt 抽象（kcp-go BlockCrypt：AES CFB / Salsa20）----
//
// 原版 kcp-go v5.6.16 的 BlockCrypt 只有 Encrypt/Decrypt 两个方法；头部布局固定为
// [16B random nonce][4B LE CRC32]（AES 走 CFB，key=salt 的 md5hex 的 32 字节 ASCII；
// Salsa20 只消费前 8 字节 nonce，XORKeyStream(dst[8:], src[8:], src[:8])，同样占用 20B 头）。
// Client.Add tp=kcp 实测原版走的是 Salsa20，且 key = salt 原文零补齐（不是 md5hex）——见 client_dial.go。

type kcpBlockCryptIface interface {
	Encrypt(dst, src []byte)
	Decrypt(dst, src []byte)
}

type kcpBlockCrypt struct {
	block  cipher.Block
	encbuf [aes.BlockSize]byte
	decbuf [2 * aes.BlockSize]byte
}

func newKCPBlockCrypt(key []byte) (*kcpBlockCrypt, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return &kcpBlockCrypt{block: block}, nil
}

func (c *kcpBlockCrypt) Encrypt(dst, src []byte) {
	tbl := c.encbuf[:aes.BlockSize]
	c.block.Encrypt(tbl, kcpInitialVector)
	n := len(src) / aes.BlockSize
	base := 0
	for i := 0; i < n; i++ {
		d := dst[base : base+aes.BlockSize]
		s := src[base : base+aes.BlockSize]
		for k := 0; k < aes.BlockSize; k++ {
			d[k] = s[k] ^ tbl[k]
		}
		c.block.Encrypt(tbl, d)
		base += aes.BlockSize
	}
	for k := 0; base+k < len(src); k++ {
		dst[base+k] = src[base+k] ^ tbl[k]
	}
}

func (c *kcpBlockCrypt) Decrypt(dst, src []byte) {
	tbl := c.decbuf[aes.BlockSize : 2*aes.BlockSize]
	c.block.Encrypt(tbl, kcpInitialVector)
	var cbuf [aes.BlockSize]byte
	n := len(src) / aes.BlockSize
	base := 0
	for i := 0; i < n; i++ {
		copy(cbuf[:], src[base:base+aes.BlockSize])
		for k := 0; k < aes.BlockSize; k++ {
			dst[base+k] = cbuf[k] ^ tbl[k]
		}
		c.block.Encrypt(tbl, cbuf[:])
		base += aes.BlockSize
	}
	for k := 0; base+k < len(src); k++ {
		dst[base+k] = src[base+k] ^ tbl[k]
	}
}

// kcpSalsa20BlockCrypt 对应 kcp-go salsa20BlockCrypt：dst[0:8] 为随机 nonce（不加密），
// dst[8:] 用 Salsa20（8 字节 nonce、32 字节 key）流 XOR；对称，Encrypt == Decrypt。
type kcpSalsa20BlockCrypt struct {
	key [32]byte
}

// newKCPSalsa20Crypt：key 少于 32 字节时零补齐（kcp-go NewSalsa20BlockCrypt 的 copy 行为）。
func newKCPSalsa20Crypt(key []byte) *kcpSalsa20BlockCrypt {
	c := new(kcpSalsa20BlockCrypt)
	copy(c.key[:], key)
	return c
}

func (c *kcpSalsa20BlockCrypt) Encrypt(dst, src []byte) {
	if len(src) < 8 {
		return
	}
	salsa20XORKeyStream(c.key[:], dst[8:], src[8:], src[:8])
	if &dst[0] != &src[0] {
		copy(dst[:8], src[:8])
	}
}

func (c *kcpSalsa20BlockCrypt) Decrypt(dst, src []byte) { c.Encrypt(dst, src) }

// salsa20XORKeyStream 是 golang.org/x/crypto/salsa20.XORKeyStream（key 32 字节、nonce 8 字节）的纯标准库实现：
// Salsa20/20 核心，state 布局 = [const0,k0,k1,k2,k3,const1,nonce0,nonce1,counter0,counter1,const2,k4,k5,k6,k7,const3]。
func salsa20XORKeyStream(key, out, in, nonce []byte) {
	const (
		sigma0 = 0x61707865
		sigma1 = 0x3320646e
		sigma2 = 0x79622d32
		sigma3 = 0x6b206574
	)
	var s [16]uint32
	s[0] = sigma0
	s[1] = binary.LittleEndian.Uint32(key[0:])
	s[2] = binary.LittleEndian.Uint32(key[4:])
	s[3] = binary.LittleEndian.Uint32(key[8:])
	s[4] = binary.LittleEndian.Uint32(key[12:])
	s[5] = sigma1
	s[6] = binary.LittleEndian.Uint32(nonce[0:])
	s[7] = binary.LittleEndian.Uint32(nonce[4:])
	s[10] = sigma2
	s[11] = binary.LittleEndian.Uint32(key[16:])
	s[12] = binary.LittleEndian.Uint32(key[20:])
	s[13] = binary.LittleEndian.Uint32(key[24:])
	s[14] = binary.LittleEndian.Uint32(key[28:])
	s[15] = sigma3

	rotl := func(v uint32, n uint) uint32 { return (v << n) | (v >> (32 - n)) }
	var blk [64]byte
	var ctr uint64
	for off := 0; off < len(out) && off < len(in); off += 64 {
		s[8] = uint32(ctr)
		s[9] = uint32(ctr >> 32)
		ctr++
		x := s
		for i := 0; i < 10; i++ {
			x[4] ^= rotl(x[0]+x[12], 7)
			x[8] ^= rotl(x[4]+x[0], 9)
			x[12] ^= rotl(x[8]+x[4], 13)
			x[0] ^= rotl(x[12]+x[8], 18)
			x[9] ^= rotl(x[5]+x[1], 7)
			x[13] ^= rotl(x[9]+x[5], 9)
			x[1] ^= rotl(x[13]+x[9], 13)
			x[5] ^= rotl(x[1]+x[13], 18)
			x[14] ^= rotl(x[10]+x[6], 7)
			x[2] ^= rotl(x[14]+x[10], 9)
			x[6] ^= rotl(x[2]+x[14], 13)
			x[10] ^= rotl(x[6]+x[2], 18)
			x[3] ^= rotl(x[15]+x[11], 7)
			x[7] ^= rotl(x[3]+x[15], 9)
			x[11] ^= rotl(x[7]+x[3], 13)
			x[15] ^= rotl(x[11]+x[7], 18)
			x[1] ^= rotl(x[0]+x[3], 7)
			x[2] ^= rotl(x[1]+x[0], 9)
			x[3] ^= rotl(x[2]+x[1], 13)
			x[0] ^= rotl(x[3]+x[2], 18)
			x[6] ^= rotl(x[5]+x[4], 7)
			x[7] ^= rotl(x[6]+x[5], 9)
			x[4] ^= rotl(x[7]+x[6], 13)
			x[5] ^= rotl(x[4]+x[7], 18)
			x[11] ^= rotl(x[10]+x[9], 7)
			x[8] ^= rotl(x[11]+x[10], 9)
			x[9] ^= rotl(x[8]+x[11], 13)
			x[10] ^= rotl(x[9]+x[8], 18)
			x[12] ^= rotl(x[15]+x[14], 7)
			x[13] ^= rotl(x[12]+x[15], 9)
			x[14] ^= rotl(x[13]+x[12], 13)
			x[15] ^= rotl(x[14]+x[13], 18)
		}
		for i := 0; i < 16; i++ {
			binary.LittleEndian.PutUint32(blk[i*4:], x[i]+s[i])
		}
		for i := 0; i < 64 && off+i < len(out) && off+i < len(in); i++ {
			out[off+i] = in[off+i] ^ blk[i]
		}
	}
}

// ---- nonce 生成（kcp-go entropy.go nonceAES128）----

type kcpNonce struct {
	seed  [aes.BlockSize]byte
	block cipher.Block
}

func newKCPNonce() *kcpNonce {
	n := new(kcpNonce)
	var key [aes.BlockSize]byte
	_, _ = io.ReadFull(rand.Reader, key[:])
	_, _ = io.ReadFull(rand.Reader, n.seed[:])
	block, _ := aes.NewCipher(key[:])
	n.block = block
	return n
}

func (n *kcpNonce) Fill(nonce []byte) {
	if n.seed[0] == 0 {
		_, _ = io.ReadFull(rand.Reader, n.seed[:])
	}
	n.block.Encrypt(n.seed[:], n.seed[:])
	copy(nonce, n.seed[:])
}

// ---- Listener ----

type kcpListener struct {
	block        kcpBlockCryptIface
	dataShards   int
	parityShards int
	conn         net.PacketConn

	mu       sync.RWMutex
	sessions map[string]*kcpSession

	chAccepts chan *kcpSession
	die       chan struct{}
	dieOnce   sync.Once
	rd        time.Time
}

func newKCPListener(laddr string, block kcpBlockCryptIface, dataShards, parityShards int) (*kcpListener, error) {
	udpaddr, err := net.ResolveUDPAddr("udp", laddr)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp", udpaddr)
	if err != nil {
		return nil, err
	}
	return newKCPListenerWithConn(conn, block, dataShards, parityShards), nil
}

// newKCPListenerWithConn 对应原版 0x1211ec0：ListenWithOptions 接受任意 net.PacketConn
// （kcp 模式是 UDP 套接字；dns/doh/dot 是虚拟 DNS 连接 L4yy9Fzhnz.TleTSaVhZ；oss 是 AakYNEjw55）。
// block 为 nil 时不做 AES 加密；dataShards/parityShards <= 0 时不启用 FEC（dns/doh/dot 即此形态）。
func newKCPListenerWithConn(conn net.PacketConn, block kcpBlockCryptIface, dataShards, parityShards int) *kcpListener {
	l := &kcpListener{
		block:        block,
		dataShards:   dataShards,
		parityShards: parityShards,
		conn:         conn,
		sessions:     make(map[string]*kcpSession),
		chAccepts:    make(chan *kcpSession, kcpAcceptBacklog),
		die:          make(chan struct{}),
	}
	go l.monitor()
	return l
}

func (l *kcpListener) monitor() {
	buf := make([]byte, kcpMTULimit)
	for {
		n, from, err := l.conn.ReadFrom(buf)
		if err != nil {
			if kcpDebug {
				log.Printf("kcp dbg: monitor read err: %v", err)
			}
			return
		}
		if kcpDebug {
			log.Printf("kcp dbg: monitor got %d from %s", n, from)
		}
		l.packetInput(buf[:n], from)
	}
}

func (l *kcpListener) packetInput(data []byte, addr net.Addr) {
	decrypted := false
	if l.block != nil && len(data) >= kcpCryptHeaderSize {
		l.block.Decrypt(data, data)
		data = data[kcpNonceSize:]
		if _, ok := l.block.(*kcpSalsa20BlockCrypt); ok {
			data = data[kcpCrcSize:]
			decrypted = true
		} else {
			checksum := crc32.ChecksumIEEE(data[kcpCrcSize:])
			if checksum == binary.LittleEndian.Uint32(data) {
				data = data[kcpCrcSize:]
				decrypted = true
			} else {
				atomic.AddUint64(&DefaultSnmp.InCsumErrors, 1)
				if kcpDebug {
					log.Printf("kcp dbg: listener crc fail len=%d", len(data)+kcpNonceSize)
				}
			}
		}
	} else if l.block == nil {
		decrypted = true
	}
	if kcpDebug {
		log.Printf("kcp dbg: listener pkt decrypted=%v len=%d", decrypted, len(data))
	}
	if !decrypted || len(data) < IKCP_OVERHEAD {
		return
	}
	l.mu.RLock()
	s, ok := l.sessions[addr.String()]
	l.mu.RUnlock()
	var conv, sn uint32
	convRecovered := false
	fecFlag := binary.LittleEndian.Uint16(data[4:])
	if fecFlag == typeData || fecFlag == typeParity {
		if fecFlag == typeData && len(data) >= fecHeaderSizePlus2+IKCP_OVERHEAD {
			conv = binary.LittleEndian.Uint32(data[fecHeaderSizePlus2:])
			sn = binary.LittleEndian.Uint32(data[fecHeaderSizePlus2+IKCP_SN_OFFSET:])
			convRecovered = true
		}
	} else {
		conv = binary.LittleEndian.Uint32(data)
		sn = binary.LittleEndian.Uint32(data[IKCP_SN_OFFSET:])
		convRecovered = true
	}
	if ok {
		if !convRecovered || conv == s.kcp.conv {
			s.kcpInput(data)
		} else if sn == 0 {
			_ = s.Close()
			s = nil
		}
	}
	if s == nil && convRecovered {
		if len(l.chAccepts) < cap(l.chAccepts) {
			ns := newKCPSession(conv, l.dataShards, l.parityShards, l, l.conn, false, addr, l.block)
			ns.kcpInput(data)
			l.mu.Lock()
			l.sessions[addr.String()] = ns
			l.mu.Unlock()
			l.chAccepts <- ns
		}
	}
}

func (l *kcpListener) closeSession(remote net.Addr) {
	l.mu.Lock()
	delete(l.sessions, remote.String())
	l.mu.Unlock()
}

func (l *kcpListener) AcceptKCP() (*kcpSession, error) {
	select {
	case c := <-l.chAccepts:
		return c, nil
	case <-l.die:
		return nil, errKCPClosed
	}
}

// SetDeadline 对应 kcp-go Listener.SetReadDeadline（仅支持 Accept 超时）。
func (l *kcpListener) SetDeadline(t time.Time) {
	l.mu.Lock()
	l.rd = t
	l.mu.Unlock()
}

func (l *kcpListener) Close() error {
	var once bool
	l.dieOnce.Do(func() {
		close(l.die)
		once = true
	})
	if once {
		return l.conn.Close()
	}
	return errKCPClosed
}

func (l *kcpListener) Addr() net.Addr { return l.conn.LocalAddr() }

// ---- Session ----

type kcpSession struct {
	conn    net.PacketConn
	ownConn bool
	remote  net.Addr
	kcp     *KCP
	l       *kcpListener
	block   kcpBlockCryptIface

	recvbuf []byte
	bufptr  []byte

	fecDecoder *fecDecoder
	fecEncoder *fecEncoder

	rd         time.Time
	wd         time.Time
	headerSize int
	ackNoDelay bool
	writeDelay bool
	dup        int

	die          chan struct{}
	dieOnce      sync.Once
	chReadEvent  chan struct{}
	chWriteEvent chan struct{}

	nonce *kcpNonce

	chPost chan []byte

	mu sync.Mutex
}

func newKCPSession(conv uint32, dataShards, parityShards int, l *kcpListener, conn net.PacketConn, ownConn bool, remote net.Addr, block kcpBlockCryptIface) *kcpSession {
	s := new(kcpSession)
	s.die = make(chan struct{})
	s.nonce = newKCPNonce()
	s.chReadEvent = make(chan struct{}, 1)
	s.chWriteEvent = make(chan struct{}, 1)
	s.chPost = make(chan []byte, kcpAcceptBacklog)
	s.remote = remote
	s.conn = conn
	s.ownConn = ownConn
	s.l = l
	s.block = block
	s.recvbuf = make([]byte, kcpMTULimit)

	s.fecDecoder = newFECDecoder(dataShards, parityShards)
	offset := 0
	if s.block != nil {
		offset = kcpCryptHeaderSize // kcp-go v5.6.16: FEC 头偏移固定 20（AES/Salsa20 共用 [8/16 nonce][4 crc]）
	}
	s.fecEncoder = newFECEncoder(dataShards, parityShards, offset)
	if s.block != nil {
		s.headerSize += kcpCryptHeaderSize
	}
	if s.fecEncoder != nil {
		s.headerSize += fecHeaderSizePlus2
	}

	s.kcp = NewKCP(conv, func(buf []byte, size int) {
		if size >= IKCP_OVERHEAD {
			bts := xmitBuf.Get().([]byte)[:size+s.headerSize]
			copy(bts[s.headerSize:], buf)
			select {
			case s.chPost <- bts:
			case <-s.die:
			}
		}
	})

	go s.postProcess()
	if s.l == nil {
		go s.readLoop()
		atomic.AddUint64(&DefaultSnmp.ActiveOpens, 1)
	} else {
		atomic.AddUint64(&DefaultSnmp.PassiveOpens, 1)
	}
	go s.updateLoop()
	return s
}

func (s *kcpSession) readLoop() {
	buf := make([]byte, kcpMTULimit)
	var src string
	for {
		n, addr, err := s.conn.ReadFrom(buf)
		if err != nil {
			s.notifyReadEvent()
			return
		}
		if src == "" {
			src = addr.String()
		} else if addr.String() != src {
			continue
		}
		if kcpDebug {
			log.Printf("kcp dbg: client rx %d from %s", n, addr)
		}
		s.packetInput(buf[:n])
	}
}

func (s *kcpSession) packetInput(data []byte) {
	decrypted := false
	if s.block != nil && len(data) >= kcpCryptHeaderSize {
		s.block.Decrypt(data, data)
		data = data[kcpNonceSize:]
		if _, ok := s.block.(*kcpSalsa20BlockCrypt); ok {
			// Salsa20 模式无 CRC 校验（kcp-go 同样不校验）
			data = data[kcpCrcSize:]
			decrypted = true
		} else {
			checksum := crc32.ChecksumIEEE(data[kcpCrcSize:])
			if checksum == binary.LittleEndian.Uint32(data) {
				data = data[kcpCrcSize:]
				decrypted = true
			}
		}
	} else if s.block == nil {
		decrypted = true
	}
	if decrypted && len(data) >= IKCP_OVERHEAD {
		s.kcpInput(data)
	}
}

func (s *kcpSession) kcpInput(data []byte) {
	fecFlag := binary.LittleEndian.Uint16(data[4:])
	if fecFlag == typeData || fecFlag == typeParity {
		if len(data) >= fecHeaderSizePlus2 {
			f := fecPacket(data)
			s.mu.Lock()
			if s.fecDecoder == nil {
				s.fecDecoder = newFECDecoder(1, 1)
			}
			recovers := s.fecDecoder.decode(f)
			if kcpNoFec {
				recovers = nil
			}
			if kcpDebug && f.flag() == typeData && len(data) >= fecHeaderSizePlus2+24 {
				sz := int(binary.LittleEndian.Uint16(data[fecHeaderSizePlus2-2:]))
				if sz >= 24 && fecHeaderSizePlus2+sz <= len(data) {
					seg := data[fecHeaderSizePlus2 : fecHeaderSizePlus2+sz]
					sn := binary.LittleEndian.Uint32(seg[12:16])
					if rec, ok := kcpRecoveredDump[sn]; ok {
						if len(rec) == len(seg) && string(rec) == string(seg) {
							log.Printf("kcp dbg: recovered sn=%d verified OK len=%d", sn, len(seg))
						} else {
							diff := -1
							for i := 0; i < len(seg) && i < len(rec); i++ {
								if seg[i] != rec[i] {
									diff = i
									break
								}
							}
							log.Printf("kcp dbg: recovered sn=%d MISMATCH got(last)=%d orig=%d len %d/%d firstdiff=%d", sn, len(rec), len(seg), len(rec), len(seg), diff)
							if diff >= 0 {
								log.Printf("kcp dbg:  rec[%d:]=%x", diff, rec[diff:kcpMinInt(len(rec), diff+24)])
								log.Printf("kcp dbg:  org[%d:]=%x", diff, seg[diff:kcpMinInt(len(seg), diff+24)])
							}
						}
						delete(kcpRecoveredDump, sn)
					}
				}
			}
			if f.flag() == typeData {
				if ret := s.kcp.Input(data[fecHeaderSizePlus2:], true, s.ackNoDelay); ret != 0 {
					atomic.AddUint64(&DefaultSnmp.KCPInErrors, 1)
					if kcpDebug {
						log.Printf("kcp dbg: kcp input err ret=%d len=%d", ret, len(data))
					}
				}
			}
			if kcpDebug && len(recovers) > 0 {
				log.Printf("kcp dbg: fec recovered %d shards, shardSets=%d", len(recovers), len(s.fecDecoder.shardSet))
			}
			for _, r := range recovers {
				// 仅采信恢复出的 PUSH 数据分片；控制/ACK 分片若恢复值有偏差会破坏 KCP 发送状态，
				// 少一个 ACK 由 KCP 重传/再确认即可，风险更低。
				if len(r) >= 2 {
					sz := int(binary.LittleEndian.Uint16(r))
					if sz <= len(r) && sz >= 26 && r[2+4] == IKCP_CMD_PUSH {
						if ret := s.kcp.Input(r[2:sz], false, s.ackNoDelay); ret != 0 {
							atomic.AddUint64(&DefaultSnmp.KCPInErrors, 1)
						}
					}
				}
				xmitBuf.Put(r)
			}
			if n := s.kcp.PeekSize(); n > 0 {
				s.notifyReadEvent()
			}
			waitsnd := s.kcp.WaitSnd()
			if waitsnd < int(s.kcp.snd_wnd) && waitsnd < int(s.kcp.rmt_wnd) {
				s.notifyWriteEvent()
			}
			s.mu.Unlock()
		}
	} else {
		s.mu.Lock()
		if ret := s.kcp.Input(data, true, s.ackNoDelay); ret != 0 {
			atomic.AddUint64(&DefaultSnmp.KCPInErrors, 1)
		}
		if n := s.kcp.PeekSize(); n > 0 {
			s.notifyReadEvent()
		}
		waitsnd := s.kcp.WaitSnd()
		if waitsnd < int(s.kcp.snd_wnd) && waitsnd < int(s.kcp.rmt_wnd) {
			s.notifyWriteEvent()
		}
		s.mu.Unlock()
	}
	atomic.AddUint64(&DefaultSnmp.InPkts, 1)
	atomic.AddUint64(&DefaultSnmp.InBytes, uint64(len(data)))
}

func (s *kcpSession) postProcess() {
	for {
		select {
		case buf := <-s.chPost:
			s.txPacket(buf)
		case <-s.die:
			for {
				select {
				case buf := <-s.chPost:
					s.txPacket(buf)
				default:
					return
				}
			}
		}
	}
}

func (s *kcpSession) txPacket(buf []byte) {
	var ecc [][]byte
	if s.fecEncoder != nil {
		ecc = s.fecEncoder.encode(buf, kcpMaxFECEncLatency)
	}
	if s.block != nil {
		s.nonce.Fill(buf[:kcpNonceSize])
		checksum := crc32.ChecksumIEEE(buf[kcpCryptHeaderSize:])
		binary.LittleEndian.PutUint32(buf[kcpNonceSize:], checksum)
		s.block.Encrypt(buf, buf)
		for k := range ecc {
			s.nonce.Fill(ecc[k][:kcpNonceSize])
			checksum := crc32.ChecksumIEEE(ecc[k][kcpCryptHeaderSize:])
			binary.LittleEndian.PutUint32(ecc[k][kcpNonceSize:], checksum)
			s.block.Encrypt(ecc[k], ecc[k])
		}
	}
	if kcpDebug {
		log.Printf("kcp dbg: tx %d bytes to %s ecc=%d", len(buf), s.remote, len(ecc))
	}
	if n, err := s.conn.WriteTo(buf, s.remote); err != nil {
		if kcpDebug {
			log.Printf("kcp dbg: txbuf err n=%d %v", n, err)
		}
	}
	for k := range ecc {
		if _, err := s.conn.WriteTo(ecc[k], s.remote); kcpDebug && err != nil {
			log.Printf("kcp dbg: txecc err %v", err)
		}
	}
	xmitBuf.Put(buf)
}

func (s *kcpSession) updateLoop() {
	for {
		select {
		case <-s.die:
			return
		default:
		}
		s.mu.Lock()
		interval := s.kcp.flush(false)
		waitsnd := s.kcp.WaitSnd()
		if waitsnd < int(s.kcp.snd_wnd) && waitsnd < int(s.kcp.rmt_wnd) {
			s.notifyWriteEvent()
		}
		s.mu.Unlock()
		d := time.Duration(interval) * time.Millisecond
		if d <= 0 {
			d = time.Millisecond
		}
		t := time.NewTimer(d)
		select {
		case <-t.C:
		case <-s.die:
			t.Stop()
			return
		}
	}
}

func (s *kcpSession) notifyReadEvent() {
	select {
	case s.chReadEvent <- struct{}{}:
	default:
	}
}

func (s *kcpSession) notifyWriteEvent() {
	select {
	case s.chWriteEvent <- struct{}{}:
	default:
	}
}

func (s *kcpSession) Read(b []byte) (n int, err error) {
RESET_TIMER:
	var timeout *time.Timer
	var c <-chan time.Time
	s.mu.Lock()
	rd := s.rd
	s.mu.Unlock()
	if !rd.IsZero() {
		delay := time.Until(rd)
		if delay < 0 {
			delay = 0
		}
		timeout = time.NewTimer(delay)
		c = timeout.C
		defer timeout.Stop()
	}
	for {
		s.mu.Lock()
		if len(s.bufptr) > 0 {
			n = copy(b, s.bufptr)
			s.bufptr = s.bufptr[n:]
			s.mu.Unlock()
			atomic.AddUint64(&DefaultSnmp.BytesReceived, uint64(n))
			return n, nil
		}
		if size := s.kcp.PeekSize(); size > 0 {
			if len(b) >= size {
				s.kcp.Recv(b)
				s.mu.Unlock()
				atomic.AddUint64(&DefaultSnmp.BytesReceived, uint64(size))
				return size, nil
			}
			if cap(s.recvbuf) < size {
				s.recvbuf = make([]byte, size)
			}
			s.recvbuf = s.recvbuf[:size]
			s.kcp.Recv(s.recvbuf)
			n = copy(b, s.recvbuf)
			s.bufptr = s.recvbuf[n:]
			s.mu.Unlock()
			atomic.AddUint64(&DefaultSnmp.BytesReceived, uint64(n))
			return n, nil
		}
		s.mu.Unlock()
		select {
		case <-s.chReadEvent:
			if timeout != nil {
				timeout.Stop()
				goto RESET_TIMER
			}
		case <-c:
			return 0, errKCPTimeout
		case <-s.die:
			return 0, errKCPClosed
		}
	}
}

func (s *kcpSession) Write(b []byte) (n int, err error) {
	return s.WriteBuffers([][]byte{b})
}

func (s *kcpSession) WriteBuffers(v [][]byte) (n int, err error) {
RESET_TIMER:
	var timeout *time.Timer
	var c <-chan time.Time
	s.mu.Lock()
	wd := s.wd
	s.mu.Unlock()
	if !wd.IsZero() {
		delay := time.Until(wd)
		if delay < 0 {
			delay = 0
		}
		timeout = time.NewTimer(delay)
		c = timeout.C
		defer timeout.Stop()
	}
	for {
		select {
		case <-s.die:
			return 0, errKCPClosed
		default:
		}
		s.mu.Lock()
		waitsnd := s.kcp.WaitSnd()
		if waitsnd < int(s.kcp.snd_wnd) && waitsnd < int(s.kcp.rmt_wnd) {
			for _, b := range v {
				n += len(b)
				for {
					if len(b) <= int(s.kcp.mss) {
						s.kcp.Send(b)
						break
					}
					s.kcp.Send(b[:s.kcp.mss])
					b = b[s.kcp.mss:]
				}
			}
			waitsnd = s.kcp.WaitSnd()
			if waitsnd >= int(s.kcp.snd_wnd) || waitsnd >= int(s.kcp.rmt_wnd) || !s.writeDelay {
				s.kcp.flush(false)
			}
			s.mu.Unlock()
			atomic.AddUint64(&DefaultSnmp.BytesSent, uint64(n))
			return n, nil
		}
		s.mu.Unlock()
		select {
		case <-s.chWriteEvent:
			if timeout != nil {
				timeout.Stop()
				goto RESET_TIMER
			}
		case <-c:
			return 0, errKCPTimeout
		case <-s.die:
			return 0, errKCPClosed
		}
	}
}

// waitSndDrained 等 KCP 所有已发送分片被对端 ACK 或超时（Client.Add conf 写回 VerifyKey 后立即
// 关闭连接时，确保 key 已发出/送达——原版 pcap 里 key 发出并收到 ACK 后才开下一轮）。
func (s *kcpSession) waitSndDrained(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for {
		s.mu.Lock()
		w := s.kcp.WaitSnd()
		s.mu.Unlock()
		if w == 0 || time.Now().After(deadline) {
			return
		}
		select {
		case <-s.die:
			return
		case <-time.After(2 * time.Millisecond):
		}
	}
}

func (s *kcpSession) Close() error {
	var once bool
	s.dieOnce.Do(func() {
		close(s.die)
		once = true
	})
	if !once {
		return errKCPClosed
	}
	atomic.AddUint64(&DefaultSnmp.CurrEstab, ^uint64(0))
	s.mu.Lock()
	s.kcp.flush(false)
	s.kcp.ReleaseTX()
	if s.fecDecoder != nil {
		s.fecDecoder.release()
	}
	s.mu.Unlock()
	if s.l != nil {
		s.l.closeSession(s.remote)
		return nil
	}
	if s.ownConn {
		return s.conn.Close()
	}
	return nil
}

func (s *kcpSession) LocalAddr() net.Addr  { return s.conn.LocalAddr() }
func (s *kcpSession) RemoteAddr() net.Addr { return s.remote }

func (s *kcpSession) SetDeadline(t time.Time) error {
	s.mu.Lock()
	s.rd = t
	s.wd = t
	s.mu.Unlock()
	s.notifyReadEvent()
	s.notifyWriteEvent()
	return nil
}

func (s *kcpSession) SetReadDeadline(t time.Time) error {
	s.mu.Lock()
	s.rd = t
	s.mu.Unlock()
	s.notifyReadEvent()
	return nil
}

func (s *kcpSession) SetWriteDeadline(t time.Time) error {
	s.mu.Lock()
	s.wd = t
	s.mu.Unlock()
	s.notifyWriteEvent()
	return nil
}

// ---- 参数设置（对应原版 IE0U6FJ 调用的 UDPSession 方法）----

func (s *kcpSession) SetWriteDelay(delay bool) {
	s.mu.Lock()
	s.writeDelay = delay
	s.mu.Unlock()
}

func (s *kcpSession) SetWindowSize(sndwnd, rcvwnd int) {
	s.mu.Lock()
	s.kcp.WndSize(sndwnd, rcvwnd)
	s.mu.Unlock()
}

func (s *kcpSession) SetMtu(mtu int) bool {
	if mtu > kcpMTULimit {
		return false
	}
	s.mu.Lock()
	s.kcp.SetMtu(mtu)
	s.mu.Unlock()
	return true
}

func (s *kcpSession) SetStreamMode(enable bool) {
	s.mu.Lock()
	if enable {
		s.kcp.stream = 1
	} else {
		s.kcp.stream = 0
	}
	s.mu.Unlock()
}

func (s *kcpSession) SetACKNoDelay(nodelay bool) {
	s.mu.Lock()
	s.ackNoDelay = nodelay
	s.mu.Unlock()
}

func (s *kcpSession) SetDUP(dup int) {
	s.mu.Lock()
	s.dup = dup
	s.mu.Unlock()
}

func (s *kcpSession) SetNoDelay(nodelay, interval, resend, nc int) {
	s.mu.Lock()
	s.kcp.NoDelay(nodelay, interval, resend, nc)
	s.mu.Unlock()
}

func (s *kcpSession) GetConv() uint32 { return s.kcp.conv }

// kcpMinInt 兼容 Go 1.20（未内置 min 函数）。
func kcpMinInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
