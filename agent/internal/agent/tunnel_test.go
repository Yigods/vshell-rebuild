package agent

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

type testMuxPeer struct {
	conn    net.Conn
	br      *bufio.Reader
	mu      sync.Mutex
	wmu     sync.Mutex
	streams map[uint32]chan []byte
}

func (p *testMuxPeer) write(b []byte) error {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	_, err := p.conn.Write(b)
	return err
}

func (p *testMuxPeer) openStream(sid uint32) error {
	p.mu.Lock()
	p.streams[sid] = make(chan []byte, 128)
	p.mu.Unlock()
	var b [5]byte
	b[0] = 6
	binary.LittleEndian.PutUint32(b[1:], sid)
	return p.write(b[:])
}

func (p *testMuxPeer) sendData(sid uint32, b []byte) error {
	for off := 0; off < len(b) || off == 0; {
		n := len(b) - off
		if n > 3000 {
			n = 3000
		}
		var hdr [7]byte
		hdr[0] = 3
		binary.LittleEndian.PutUint32(hdr[1:], sid)
		binary.LittleEndian.PutUint16(hdr[5:], uint16(n))
		frame := append(hdr[:], b[off:off+n]...)
		if err := p.write(frame); err != nil {
			return err
		}
		off += n
	}
	return nil
}

func (p *testMuxPeer) readLoop() {
	for {
		var hdr [5]byte
		if _, err := io.ReadFull(p.br, hdr[:]); err != nil {
			return
		}
		typ := hdr[0]
		sid := binary.LittleEndian.Uint32(hdr[1:])
		switch typ {
		case 0, 3, 4, 8:
			var lb [2]byte
			io.ReadFull(p.br, lb[:])
			n := int(binary.LittleEndian.Uint16(lb[:]))
			pl := make([]byte, n)
			if _, err := io.ReadFull(p.br, pl); err != nil {
				return
			}
			if typ == 3 || typ == 4 {
				p.mu.Lock()
				ch := p.streams[sid]
				p.mu.Unlock()
				if ch != nil {
					ch <- pl
				}
			}
		case 5:
			v := make([]byte, 8)
			io.ReadFull(p.br, v)
		case 1, 2, 6, 7:
			// ACK/FIN 等无需测试驱动消费
		}
	}
}

func (p *testMuxPeer) collect(sid uint32, want int, timeout time.Duration) []byte {
	p.mu.Lock()
	ch := p.streams[sid]
	p.mu.Unlock()
	var out []byte
	deadline := time.After(timeout)
	for len(out) < want {
		select {
		case b := <-ch:
			out = append(out, b...)
		case <-deadline:
			return out
		}
	}
	return out[:want]
}

func startMuxAgentPeer(t *testing.T) (*testMuxPeer, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		ln.Close()
		t.Fatal(err)
	}
	c2, err := ln.Accept()
	ln.Close()
	if err != nil {
		c1.Close()
		t.Fatal(err)
	}
	agentSess := newMuxSession(c2, bufio.NewReaderSize(c2, 65536))
	go func() { _ = agentSess.serve() }()
	peer := &testMuxPeer{conn: c1, br: bufio.NewReaderSize(c1, 65536), streams: map[uint32]chan []byte{}}
	go peer.readLoop()
	return peer, func() {
		agentSess.shutdown()
		c1.Close()
	}
}

func TestTCPTunnelStreamOverMux(t *testing.T) {
	tln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tln.Close()
	go func() {
		for {
			c, err := tln.Accept()
			if err != nil {
				return
			}
			go func(cc net.Conn) { defer cc.Close(); io.Copy(cc, cc) }(c)
		}
	}()

	peer, cleanup := startMuxAgentPeer(t)
	defer cleanup()
	sid := uint32(7)
	if err := peer.openStream(sid); err != nil {
		t.Fatal(err)
	}
	env, _ := json.Marshal(map[string]any{
		"ConnType": "tcp", "Host": tln.Addr().String(), "LocalProxy": false, "RemoteAddr": "127.0.0.1:1",
		"Req": map[string]any{"Type": ""}, "Option": map[string]any{"Timeout": 2000000000},
	})
	msg := make([]byte, 4+len(env))
	binary.LittleEndian.PutUint32(msg, uint32(len(env)))
	copy(msg[4:], env)
	peer.sendData(sid, msg)
	time.Sleep(80 * time.Millisecond)
	want := "HELLO-TUNNEL"
	peer.sendData(sid, []byte(want))
	got := peer.collect(sid, len(want), 3*time.Second)
	if string(got) != want {
		t.Fatalf("tcp tunnel echo got %q want %q", string(got), want)
	}
}

func TestUDPTunnelDatagramOverMux(t *testing.T) {
	uc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer uc.Close()
	go func() {
		buf := make([]byte, 65536)
		for {
			n, addr, err := uc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			uc.WriteToUDP(buf[:n], addr)
		}
	}()

	peer, cleanup := startMuxAgentPeer(t)
	defer cleanup()
	sid := uint32(9)
	if err := peer.openStream(sid); err != nil {
		t.Fatal(err)
	}
	env, _ := json.Marshal(map[string]any{
		"ConnType": "udp", "Host": uc.LocalAddr().String(), "LocalProxy": false, "RemoteAddr": "127.0.0.1:1",
		"Req": map[string]any{"Type": ""}, "Option": map[string]any{"Timeout": 2000000000},
	})
	msg := make([]byte, 4+len(env))
	binary.LittleEndian.PutUint32(msg, uint32(len(env)))
	copy(msg[4:], env)
	peer.sendData(sid, msg)
	time.Sleep(80 * time.Millisecond)
	want := "UDP-DATAGRAM-1"
	peer.sendData(sid, []byte(want))
	got := peer.collect(sid, len(want), 3*time.Second)
	if string(got) != want {
		t.Fatalf("udp tunnel got %q want %q", string(got), want)
	}
}
