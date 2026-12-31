package agent

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

const (
	muxFrameChunk = 0xff5
	muxCtrlStream = 0xffffffff
	muxReadMax    = 256 << 20
	muxWindowHigh = 0x2ebfc
)

type muxSession struct {
	conn streamConn
	br   *bufio.Reader

	wmu sync.Mutex

	mu       sync.Mutex
	streams  map[uint32]*muxStream
	closed   bool
	done     chan struct{}
	lastRx   int64 // unix nano，最近一次收到任何对端字节的时间
	idleTime int64 // ns，0 表示不做应用层空闲断开
}

func newMuxSession(conn streamConn, br *bufio.Reader) *muxSession {
	return &muxSession{
		conn: conn, br: br, streams: map[uint32]*muxStream{},
		done: make(chan struct{}), lastRx: time.Now().UnixNano(),
	}
}

// setIdleTimeout 设置 mux 会话无对端帧的超时时间（基于心跳间隔与超时次数语义）。
func (s *muxSession) setIdleTimeout(d time.Duration) {
	if d > 0 {
		atomic.StoreInt64(&s.idleTime, int64(d))
	}
}

func (s *muxSession) writeRaw(b []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_, err := s.conn.Write(b)
	return err
}

func (s *muxSession) sendSmall(typ byte, sid uint32) error {
	var b [5]byte
	b[0] = typ
	binary.LittleEndian.PutUint32(b[1:], sid)
	return s.writeRaw(b[:])
}

func (s *muxSession) sendData(typ byte, sid uint32, payload []byte) error {
	buf := make([]byte, 7+len(payload))
	buf[0] = typ
	binary.LittleEndian.PutUint32(buf[1:5], sid)
	binary.LittleEndian.PutUint16(buf[5:7], uint16(len(payload)))
	copy(buf[7:], payload)
	return s.writeRaw(buf)
}

// sendWindow 回 type 5 消费确认帧（与原版/fake_agent 一致：高 32 位 0x2ebfc，低 32 位已消费增量）。
func (s *muxSession) sendWindow(sid uint32, delta uint32) error {
	var b [13]byte
	b[0] = 5
	binary.LittleEndian.PutUint32(b[1:5], sid)
	binary.LittleEndian.PutUint64(b[5:13], uint64(muxWindowHigh)<<32|uint64(delta))
	return s.writeRaw(b[:])
}

func (s *muxSession) getStream(sid uint32) *muxStream {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streams[sid]
}

func (s *muxSession) removeStream(sid uint32) {
	s.mu.Lock()
	delete(s.streams, sid)
	s.mu.Unlock()
}

func (s *muxSession) shutdown() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	streams := make([]*muxStream, 0, len(s.streams))
	for _, st := range s.streams {
		streams = append(streams, st)
	}
	s.streams = map[uint32]*muxStream{}
	close(s.done)
	s.mu.Unlock()
	for _, st := range streams {
		st.markEOF()
	}
	_ = s.conn.Close()
}

func (s *muxSession) pingLoop() {
	send := func() error {
		// 原版 mux 心跳：UTC RFC3339Nano，连接后立即发一次，此后每 5 秒一次。
		ts := []byte(time.Now().UTC().Format(time.RFC3339Nano))
		return s.sendData(0, muxCtrlStream, ts)
	}
	if err := send(); err != nil {
		return
	}
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			if err := send(); err != nil {
				return
			}
		}
	}
}

func (s *muxSession) idleWatchdog() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			idle := time.Duration(atomic.LoadInt64(&s.idleTime))
			if idle <= 0 {
				continue
			}
			last := time.Unix(0, atomic.LoadInt64(&s.lastRx))
			if time.Since(last) > idle {
				s.shutdown()
				return
			}
		}
	}
}

// readRawLenContent 从控制字节流读取 [u32 LE 长度][内容]（用于 chan 流内 interleaved 的 udpc 控制块）。
func readRawLenContent(r io.Reader) ([]byte, error) {
	var lh [4]byte
	if _, err := io.ReadFull(r, lh[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(lh[:])
	if n > 16<<20 {
		return nil, fmt.Errorf("lencontent too large: %d", n)
	}
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return b, err
}

func (s *muxSession) serve() error {
	defer s.shutdown()
	go s.pingLoop()
	go s.idleWatchdog()
	for {
		// 服务端下行 4 字节 ASCII 控制字（裸写插入在 mux 流上）：
		//   "clse" 优雅关闭本连接；"udpc" + LenContent(addr) + LenContent(key32) P2P 信令。
		if peek, perr := s.br.Peek(4); perr == nil {
			switch string(peek) {
			case "clse":
				_, _ = s.br.Discard(4)
				return io.EOF
			case "udpc":
				_, _ = s.br.Discard(4)
				addrB, err1 := readRawLenContent(s.br)
				keyB, err2 := readRawLenContent(s.br)
				if err1 != nil || err2 != nil {
					return io.EOF
				}
				atomic.StoreInt64(&s.lastRx, time.Now().UnixNano())
				go handleUDPCNotify(string(addrB), keyB)
				continue
			}
		}
		var hdr [5]byte
		if _, err := io.ReadFull(s.br, hdr[:]); err != nil {
			return err
		}
		atomic.StoreInt64(&s.lastRx, time.Now().UnixNano())
		typ := hdr[0]
		sid := binary.LittleEndian.Uint32(hdr[1:5])
		switch typ {
		case 0, 3, 4, 8:
			var l [2]byte
			if _, err := io.ReadFull(s.br, l[:]); err != nil {
				return err
			}
			n := int(binary.LittleEndian.Uint16(l[:]))
			payload := make([]byte, n)
			if _, err := io.ReadFull(s.br, payload); err != nil {
				return err
			}
			switch typ {
			case 0: // PING -> PONG
				if err := s.sendData(8, sid, payload); err != nil {
					return err
				}
			case 3, 4:
				if st := s.getStream(sid); st != nil {
					st.appendData(payload)
					_ = s.sendWindow(sid, uint32(n))
				}
			}
		case 1, 2:
			// ACK / reserved
		case 5:
			var v [8]byte
			if _, err := io.ReadFull(s.br, v[:]); err != nil {
				return err
			}
		case 6: // server opens stream
			s.mu.Lock()
			_, exists := s.streams[sid]
			var st *muxStream
			if !exists {
				st = newMuxStream(s, sid)
				s.streams[sid] = st
			}
			s.mu.Unlock()
			if exists {
				continue
			}
			if err := s.sendSmall(1, sid); err != nil {
				return err
			}
			go handleAgentStream(st)
		case 7: // FIN
			if st := s.getStream(sid); st != nil {
				st.markEOF()
				s.removeStream(sid)
			}
		default:
			return fmt.Errorf("unknown mux frame type %d", typ)
		}
	}
}

// muxStream 内部按帧块队列保存收到的数据，既支持按字节流读取，也支持按原始帧块读取（UDP 数据报边界）。
type muxStream struct {
	s  *muxSession
	id uint32

	mu    sync.Mutex
	cond  *sync.Cond
	parts [][]byte
	eof   bool
}

func newMuxStream(s *muxSession, sid uint32) *muxStream {
	st := &muxStream{s: s, id: sid}
	st.cond = sync.NewCond(&st.mu)
	return st
}

func (st *muxStream) appendData(b []byte) {
	if len(b) == 0 {
		return
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	st.mu.Lock()
	st.parts = append(st.parts, cp)
	st.cond.Broadcast()
	st.mu.Unlock()
}

func (st *muxStream) markEOF() {
	st.mu.Lock()
	st.eof = true
	st.cond.Broadcast()
	st.mu.Unlock()
}

func (st *muxStream) availLocked() int {
	n := 0
	for _, p := range st.parts {
		n += len(p)
	}
	return n
}

// consumeLocked 消费最多 n 字节，返回实际消费字节数（拼接进 dst）。
func (st *muxStream) consumeLocked(dst []byte, n int) int {
	written := 0
	for written < n && len(st.parts) > 0 {
		p := st.parts[0]
		need := n - written
		if need > len(p) {
			need = len(p)
		}
		written += copy(dst[written:], p[:need])
		if need == len(p) {
			st.parts = st.parts[1:]
		} else {
			st.parts[0] = p[need:]
		}
	}
	if len(st.parts) == 0 {
		st.parts = nil
	}
	return written
}

func (st *muxStream) readFull(n int) ([]byte, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for st.availLocked() < n {
		if st.eof {
			return nil, io.EOF
		}
		st.cond.Wait()
	}
	out := make([]byte, n)
	st.consumeLocked(out, n)
	return out, nil
}

func (st *muxStream) readMessage() ([]byte, error) {
	h, err := st.readFull(4)
	if err != nil {
		return nil, err
	}
	n := int(binary.LittleEndian.Uint32(h))
	if n < 0 || n > muxReadMax {
		return nil, fmt.Errorf("message too large: %d", n)
	}
	return st.readFull(n)
}

// readRaw 读任意可用原始字节（流语义；流结束前排空剩余缓冲）。
func (st *muxStream) readRaw(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for len(st.parts) == 0 {
		if st.eof {
			return 0, io.EOF
		}
		st.cond.Wait()
	}
	// 最多拼满 p
	return st.consumeLocked(p, len(p)), nil
}

// readRawChunk 读取下一个原始帧块（最多 maxn；UDP 数据报按帧块边界返回）。
func (st *muxStream) readRawChunk(maxn int) ([]byte, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for len(st.parts) == 0 {
		if st.eof {
			return nil, io.EOF
		}
		st.cond.Wait()
	}
	p := st.parts[0]
	if len(p) <= maxn {
		st.parts = st.parts[1:]
		if len(st.parts) == 0 {
			st.parts = nil
		}
		return p, nil
	}
	out := make([]byte, maxn)
	copy(out, p[:maxn])
	st.parts[0] = p[maxn:]
	return out, nil
}

func (st *muxStream) writeMessage(body []byte) error {
	msg := make([]byte, 4+len(body))
	binary.LittleEndian.PutUint32(msg, uint32(len(body)))
	copy(msg[4:], body)
	return st.writeRawStream(msg)
}

// writeRawStream 发送原始字节（≤4085 分块，末块 type3、其余 type4）。
func (st *muxStream) writeRawStream(data []byte) error {
	for off := 0; off < len(data); {
		n := len(data) - off
		if n > muxFrameChunk {
			n = muxFrameChunk
		}
		typ := byte(4)
		if off+n == len(data) {
			typ = 3
		}
		if err := st.s.sendData(typ, st.id, data[off:off+n]); err != nil {
			return err
		}
		off += n
	}
	return nil
}

func (st *muxStream) sendFIN() {
	_ = st.s.sendSmall(7, st.id)
}

var errExitRequested = errors.New("exit requested")
