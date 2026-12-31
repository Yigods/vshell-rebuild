package agent

// OSS 隧道客户端（对应服务端 oss_transport.go 的虚拟 PacketConn + KCP 监听）：
//   - 无本地监听端口，通过 config.server 指向的 HTTP 对象存储收发 KCP 报文。
//   - 对象命名：<md5hex(key)> + "w.jpg"（客户端→服务端）与 + "r.jpg"（服务端→客户端）；
//     key 是客户端自选的 "ip:port" 字符串（服务端握手时只校验 net.SplitHostPort 能解析）。
//   - 握手：PUT logo w.jpg = key；轮询 GET logo r.jpg，内容等于 key+"|sso|ok" 即完成
//     （服务端 ReadHandshakeLoop 启动时只 DeleteCache("logo") 一次，所以客户端周期性重发
//     PUT logo w.jpg 以覆盖启动竞态）。
//   - 数据：客户端把 KCP 输出帧 PUT 到自己的 w.jpg；轮询 GET 自己的 r.jpg 取服务端下发帧，
//     与上次内容相同视为对象未更新（服务端每次加密随机 nonce，重传密文必不同）。
//     服务端每 H*10ms 才轮询一次 w.jpg，因此发送端按约 H*10ms 的间隔逐帧 PUT，避免互相覆盖。
//   - KCP 层：AES-256(md5hex(salt))、无 FEC，stream=1、WndSize(1024,1024)、
//     NoDelay(0,10,0,1)、ACKNoDelay=1、WriteDelay=1、MTU 1400。

import (
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	ossHandshakeKey    = "logo"
	ossMaxBodySize     = 10 << 20
	ossPollGap         = 50 * time.Millisecond
	ossHandshakePutGap = 400 * time.Millisecond
	ossHandshakeWait   = 90 * time.Second
	ossQueueCap        = 4096
)

var errOSSClientClosed = errors.New("oss transport closed")

// ossAddr 是虚拟 PacketConn 的地址（String() 即对象 key）。
type ossAddr struct{ key string }

func (a ossAddr) Network() string { return "oss" }
func (a ossAddr) String() string  { return a.key }

// ossHTTP 是带 keep-alive 的对象存储 HTTP 客户端。
type ossHTTP struct {
	base string
	cli  *http.Client
}

func newOSSHTTP(server string) (*ossHTTP, error) {
	base := strings.TrimSpace(server)
	if base == "" {
		return nil, errors.New("oss: empty server")
	}
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("oss: bad server %q", server)
	}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		DisableCompression:    true,
	}
	return &ossHTTP{
		base: strings.TrimRight(base, "/"),
		cli:  &http.Client{Transport: tr, Timeout: 20 * time.Second},
	}, nil
}

func (c *ossHTTP) objectURL(key, suffix string) string {
	sum := md5.Sum([]byte(key))
	return c.base + "/" + hex.EncodeToString(sum[:]) + suffix
}

func (c *ossHTTP) get(key, suffix string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, c.objectURL(key, suffix), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "fasthttp")
	resp, err := c.cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("oss get: status %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, ossMaxBodySize+1))
	if err != nil {
		return nil, err
	}
	if len(body) > ossMaxBodySize {
		return nil, errors.New("oss get: body too large")
	}
	return body, nil
}

func (c *ossHTTP) put(key, suffix string, data []byte) error {
	req, err := http.NewRequest(http.MethodPut, c.objectURL(key, suffix), bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "fasthttp")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.ContentLength = int64(len(data))
	resp, err := c.cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("oss put: status %s", resp.Status)
	}
	return nil
}

func (c *ossHTTP) del(key, suffix string) {
	req, err := http.NewRequest(http.MethodDelete, c.objectURL(key, suffix), nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", "fasthttp")
	resp, err := c.cli.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
	}
}

// ossLocalKey 生成形如 "10.0.0.5:43211" 的会话 key（必须通过 net.SplitHostPort）。
func ossLocalKey(server string) string {
	host := "127.0.0.1"
	port := "80"
	if strings.Contains(server, "://") {
		if u, err := url.Parse(server); err == nil && u.Host != "" {
			server = u.Host
		}
	}
	if h, p, err := net.SplitHostPort(server); err == nil {
		host, port = h, p
	} else {
		host = strings.Trim(server, "[]")
		if host == "" {
			host = "127.0.0.1"
		}
	}
	dst := net.JoinHostPort(host, port)
	if conn, err := net.DialTimeout("udp", dst, 2*time.Second); err == nil {
		if la, ok := conn.LocalAddr().(*net.UDPAddr); ok && la.IP != nil && !la.IP.IsUnspecified() {
			host = la.IP.String()
		}
		_ = conn.Close()
	}
	var pb [2]byte
	_, _ = rand.Read(pb[:])
	p := 20000 + int(binary.BigEndian.Uint16(pb[:]))%40000
	return net.JoinHostPort(host, fmt.Sprintf("%d", p))
}

type ossPacketConn struct {
	key  string
	hc   *ossHTTP
	pace time.Duration

	in     chan []byte
	closed chan struct{}
	once   sync.Once

	mu    sync.Mutex
	queue [][]byte
	wake  chan struct{}

	lastMu   sync.Mutex
	lastRead []byte
}

func newOSSPacketConn(cfg *Config) (*ossPacketConn, error) {
	hc, err := newOSSHTTP(cfg.Server)
	if err != nil {
		return nil, err
	}
	pace := time.Duration(cfg.H*10)*time.Millisecond + 15*time.Millisecond
	if pace < 30*time.Millisecond {
		pace = 30 * time.Millisecond
	}
	if pace > 1500*time.Millisecond {
		pace = 1500 * time.Millisecond
	}
	return &ossPacketConn{
		key:    ossLocalKey(cfg.Server),
		hc:     hc,
		pace:   pace,
		in:     make(chan []byte, 1024),
		closed: make(chan struct{}),
		wake:   make(chan struct{}, 1),
	}, nil
}

// handshake 完成 logo 对象握手：PUT logow.jpg=key 并等待 logor.jpg == key+"|sso|ok"。
func (p *ossPacketConn) handshake() error {
	p.hc.del(p.key, "w.jpg")
	p.hc.del(p.key, "r.jpg")
	ack := p.key + "|sso|ok"
	deadline := time.Now().Add(ossHandshakeWait)
	var lastPut time.Time
	for {
		if time.Now().After(deadline) {
			return errors.New("oss handshake timeout")
		}
		if time.Since(lastPut) >= ossHandshakePutGap {
			if err := p.hc.put(ossHandshakeKey, "w.jpg", []byte(p.key)); err != nil {
				dbg("oss handshake put: %v", err)
			}
			lastPut = time.Now()
		}
		if body, err := p.hc.get(ossHandshakeKey, "r.jpg"); err == nil && string(body) == ack {
			dbg("oss handshake ok key=%s", p.key)
			return nil
		}
		select {
		case <-p.closed:
			return errOSSClientClosed
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (p *ossPacketConn) start() {
	go p.sender()
	go p.poller()
}

func (p *ossPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	select {
	case frame := <-p.in:
		n := copy(b, frame)
		return n, ossAddr{key: p.key}, nil
	case <-p.closed:
		return 0, nil, errOSSClientClosed
	}
}

func (p *ossPacketConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	select {
	case <-p.closed:
		return 0, errOSSClientClosed
	default:
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	p.mu.Lock()
	if len(p.queue) < ossQueueCap {
		p.queue = append(p.queue, cp)
	}
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return len(b), nil
}

func (p *ossPacketConn) Close() error {
	p.once.Do(func() {
		close(p.closed)
		go func() {
			p.hc.del(p.key, "w.jpg")
			p.hc.del(p.key, "r.jpg")
		}()
	})
	return nil
}

func (p *ossPacketConn) LocalAddr() net.Addr              { return ossAddr{key: p.key} }
func (p *ossPacketConn) SetDeadline(time.Time) error      { return nil }
func (p *ossPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (p *ossPacketConn) SetWriteDeadline(time.Time) error { return nil }

// sender 按服务端轮询节奏逐帧 PUT 队列中的 KCP 帧（空队列后的首帧立即可发）。
func (p *ossPacketConn) sender() {
	var nextSend time.Time
	for {
		select {
		case <-p.closed:
			return
		case <-p.wake:
		}
		for {
			p.mu.Lock()
			if len(p.queue) == 0 {
				p.queue = nil
				p.mu.Unlock()
				break
			}
			pkt := p.queue[0]
			p.queue = p.queue[1:]
			p.mu.Unlock()
			if wait := time.Until(nextSend); wait > 0 {
				select {
				case <-p.closed:
					return
				case <-time.After(wait):
				}
			}
			if err := p.hc.put(p.key, "w.jpg", pkt); err != nil {
				dbg("oss put: %v", err)
			}
			nextSend = time.Now().Add(p.pace)
		}
	}
}

// poller 周期 GET 自己的 r.jpg，内容变化才投递给 KCP（去重未更新的旧对象）。
func (p *ossPacketConn) poller() {
	t := time.NewTicker(ossPollGap)
	defer t.Stop()
	for {
		select {
		case <-p.closed:
			return
		case <-t.C:
		}
		body, err := p.hc.get(p.key, "r.jpg")
		if err != nil || len(body) == 0 {
			continue
		}
		p.lastMu.Lock()
		same := bytes.Equal(body, p.lastRead)
		if !same {
			p.lastRead = append([]byte(nil), body...)
		}
		p.lastMu.Unlock()
		if same {
			continue
		}
		select {
		case p.in <- body:
		default:
			// 队列满：KCP 会重传未确认帧，丢弃即可
		}
	}
}

// dialOSS 建立 OSS 隧道的 KCP 客户端会话（AES(md5hex(salt))、无 FEC，参数与服务端 ossAcceptLoop 对称）。
func dialOSS(cfg *Config) (streamConn, error) {
	pc, err := newOSSPacketConn(cfg)
	if err != nil {
		return nil, err
	}
	if err := pc.handshake(); err != nil {
		_ = pc.Close()
		return nil, err
	}
	pc.start()
	var cb [4]byte
	_, _ = rand.Read(cb[:])
	conv := binary.LittleEndian.Uint32(cb[:])
	if conv == 0 || conv == 0xffffffff {
		conv = 0x12345678
	}
	block, err := newKCPBlockCrypt([]byte(md5HexString(cfg.Salt)))
	if err != nil {
		_ = pc.Close()
		return nil, err
	}
	s := newKCPSession(conv, 0, 0, nil, pc, true, ossAddr{key: pc.key}, block)
	s.SetStreamMode(true)
	s.SetWindowSize(1024, 1024)
	s.SetNoDelay(0, 10, 0, 1)
	s.SetACKNoDelay(true)
	s.SetWriteDelay(true)
	s.mu.Lock()
	s.kcp.SetMtu(1400 - s.headerSize)
	s.mu.Unlock()
	return s, nil
}
