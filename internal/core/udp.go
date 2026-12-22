package core

import (
	"errors"
	"net"
	"sync"
	"time"
)

// UDP 隧道端口（隧道 Mode=udp）。
//
// 官方行为（第 75 轮实测，fakeclient 打官方 8083）：往 udp 隧道端口发一个数据报，
// 服务端就开一条 `ConnType=udp` 的流（参数帧 JSON 与 tcp 同形，Host=隧道 Target），
// 把数据报原样发过去；客户端回的数据报再原路发回该用户地址。同一个用户地址后续的
// 数据报**复用同一条流**（不再开新流）。
//
// 实现：udpListener 把 UDP 端口包成 net.Listener，每个"用户地址"一条 udpConn
// （Accept 返回它），之后和 tcp 隧道走完全同一套 ServeTunnel/ServeStream。

type udpListener struct {
	pc     *net.UDPConn
	conns  chan net.Conn
	mu     sync.Mutex
	m      map[string]*udpConn
	closed chan struct{}
	once   sync.Once
}

func newUDPListener(pc *net.UDPConn) *udpListener {
	l := &udpListener{pc: pc, conns: make(chan net.Conn, 64), m: map[string]*udpConn{},
		closed: make(chan struct{})}
	go l.loop()
	return l
}

func (l *udpListener) loop() {
	buf := make([]byte, 64<<10)
	for {
		n, addr, err := l.pc.ReadFromUDP(buf)
		if err != nil {
			return
		}
		key := addr.String()
		l.mu.Lock()
		c := l.m[key]
		if c == nil {
			c = &udpConn{l: l, addr: addr, in: make(chan []byte, 64), done: make(chan struct{})}
			l.m[key] = c
			select {
			case l.conns <- c:
			default:
			}
		}
		l.mu.Unlock()
		pkt := make([]byte, n)
		copy(pkt, buf[:n])
		select {
		case c.in <- pkt:
		default:
		}
	}
}

func (l *udpListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, errors.New("udp listener closed")
	}
}

func (l *udpListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.pc.Close()
}

func (l *udpListener) Addr() net.Addr { return l.pc.LocalAddr() }

// udpConn 是一个"用户地址 ↔ 服务端"的连接适配。
type udpConn struct {
	l    *udpListener
	addr *net.UDPAddr
	in   chan []byte
	rest []byte
	dl   time.Time
	done chan struct{}
	once sync.Once
}

func (c *udpConn) Read(b []byte) (int, error) {
	if len(c.rest) > 0 {
		n := copy(b, c.rest)
		c.rest = c.rest[n:]
		return n, nil
	}
	var timer *time.Timer
	var tc <-chan time.Time
	if !c.dl.IsZero() {
		d := time.Until(c.dl)
		if d <= 0 {
			return 0, errUDPTimeout{}
		}
		timer = time.NewTimer(d)
		tc = timer.C
	}
	select {
	case pkt := <-c.in:
		if timer != nil {
			timer.Stop()
		}
		n := copy(b, pkt)
		if n < len(pkt) {
			c.rest = pkt[n:]
		}
		return n, nil
	case <-tc:
		return 0, errUDPTimeout{}
	case <-c.done:
		return 0, errors.New("udp conn closed")
	case <-c.l.closed:
		return 0, errors.New("udp listener closed")
	}
}

func (c *udpConn) Write(b []byte) (int, error) { return c.l.pc.WriteToUDP(b, c.addr) }

func (c *udpConn) Close() error {
	c.once.Do(func() {
		close(c.done)
		c.l.mu.Lock()
		delete(c.l.m, c.addr.String())
		c.l.mu.Unlock()
	})
	return nil
}

func (c *udpConn) LocalAddr() net.Addr { return c.l.pc.LocalAddr() }

func (c *udpConn) RemoteAddr() net.Addr { return c.addr }

func (c *udpConn) SetDeadline(t time.Time) error {
	c.dl = t
	return nil
}

func (c *udpConn) SetReadDeadline(t time.Time) error { c.dl = t; return nil }

func (c *udpConn) SetWriteDeadline(time.Time) error { return nil }

// errUDPTimeout 要满足 net.Error 的 Timeout()（ServeStream 的读循环靠它判断超时）。
type errUDPTimeout struct{}

func (errUDPTimeout) Error() string   { return "i/o timeout" }
func (errUDPTimeout) Timeout() bool   { return true }
func (errUDPTimeout) Temporary() bool { return true }
