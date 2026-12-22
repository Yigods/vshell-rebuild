package core

import (
	"net"
	"testing"
	"time"
)

// UDP 隧道端口：同一用户地址的数据报复用同一条伪连接，不同地址各一条；
// 写回的数据报按来源地址发回。
func TestUDPListenerReuseAndRewrite(t *testing.T) {
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	l := newUDPListener(pc)
	defer l.Close()
	addr := l.Addr().(*net.UDPAddr)

	u1, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	defer u1.Close()
	u2, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	defer u2.Close()

	if _, err := u1.WriteToUDP([]byte("a1"), addr); err != nil {
		t.Fatal(err)
	}
	c1, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	n, err := c1.Read(buf)
	if err != nil || string(buf[:n]) != "a1" {
		t.Fatalf("c1 read: %q %v", buf[:n], err)
	}
	// 同一地址第二条数据报必须复用 c1，不再 Accept 新连接
	if _, err := u1.WriteToUDP([]byte("a2"), addr); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-l.conns:
		t.Fatalf("same addr should reuse conn, got new %v", c.RemoteAddr())
	default:
	}
	n, err = c1.Read(buf)
	if err != nil || string(buf[:n]) != "a2" {
		t.Fatalf("c1 read2: %q %v", buf[:n], err)
	}
	if _, err := c1.Write([]byte("r1")); err != nil {
		t.Fatal(err)
	}
	_ = u1.SetReadDeadline(time.Now().Add(time.Second))
	n, _, err = u1.ReadFromUDP(buf)
	if err != nil || string(buf[:n]) != "r1" {
		t.Fatalf("u1 got %q %v", buf[:n], err)
	}
	// 不同地址创建第二条连接
	if _, err := u2.WriteToUDP([]byte("b1"), addr); err != nil {
		t.Fatal(err)
	}
	c2, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	if c2.RemoteAddr().String() == c1.RemoteAddr().String() {
		t.Fatalf("different addr must get distinct conn: %s", c2.RemoteAddr())
	}
	if err := c1.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c2.Close(); err != nil {
		t.Fatal(err)
	}
}
