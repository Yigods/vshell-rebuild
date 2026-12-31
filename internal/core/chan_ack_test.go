package core

import (
	"bytes"
	"io"
	"net"
	"testing"
	"time"
)

// testConn 只用于捕获 session 写出的原始字节。
type ackTestConn struct{ bytes.Buffer }

func (c *ackTestConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (c *ackTestConn) Write(p []byte) (int, error)      { return c.Buffer.Write(p) }
func (c *ackTestConn) Close() error                     { return nil }
func (c *ackTestConn) LocalAddr() net.Addr              { return ackTestAddr("local") }
func (c *ackTestConn) RemoteAddr() net.Addr             { return ackTestAddr("remote") }
func (c *ackTestConn) SetDeadline(time.Time) error      { return nil }
func (c *ackTestConn) SetReadDeadline(time.Time) error  { return nil }
func (c *ackTestConn) SetWriteDeadline(time.Time) error { return nil }

type ackTestAddr string

func (a ackTestAddr) Network() string { return "test" }
func (a ackTestAddr) String() string  { return string(a) }

// 05 帧载荷 = [u32 LE 本次消费增量 delta][u32 LE 窗口常量 0x2ebfc]。
// 屏幕流按这个口径回 ack 才能连续出帧；旧实现把低 32 位当累计值且窗口写成
// 191996，客户端第二帧会在中途停住。
func TestAckPayloadDeltaAndWindow(t *testing.T) {
	c := &ackTestConn{}
	s := &session{c: c, cd: newPlainCodec(), done: make(chan struct{})}
	if err := s.ack(7, 4085); err != nil {
		t.Fatal(err)
	}
	got := c.Bytes()
	want := []byte{
		0x05, 0x07, 0x00, 0x00, 0x00, // type=05, stream=7
		0xf5, 0x0f, 0x00, 0x00, // delta = 4085
		0xfc, 0xeb, 0x02, 0x00, // window = 0x2ebfc = 191484
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("ack payload mismatch\n got=% x\nwant=% x", got, want)
	}
}
