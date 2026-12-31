//go:build linux

package agent

// Linux 屏幕控制注入：纯 Go 直连 X11 协议。
//   - 鼠标移动：XWarpPointer（core 协议 request 41）。
//   - 按键/按键组合/鼠标键/滚轮：XTEST 扩展 FakeInput（QueryExtension 拿 major opcode，
//     36 字节请求，字段布局见 X11/extensions/xtestproto.h 的 xXTestFakeInputReq）。
//   - 浏览器 key 字符串 → X keysym → keycode（通过 GetKeyboardMapping 建表，shift 位按表判断）。

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"
	"unicode/utf8"
)

type x11KeyBinding struct {
	code  byte
	shift bool
}

type x11InputState struct {
	mu      sync.Mutex
	conn    net.Conn
	root    uint32
	width   int
	height  int
	major   byte
	keysyms map[uint32]x11KeyBinding
}

var x11Input x11InputState

var x11SpecialKeysyms = map[string]uint32{
	"Enter":       0xff0d,
	"Backspace":   0xff08,
	"Tab":         0xff09,
	"Escape":      0xff1b,
	"Delete":      0xffff,
	"Insert":      0xff63,
	"Home":        0xff50,
	"End":         0xff57,
	"PageUp":      0xff55,
	"PageDown":    0xff56,
	"ArrowLeft":   0xff51,
	"ArrowUp":     0xff52,
	"ArrowRight":  0xff53,
	"ArrowDown":   0xff54,
	"Shift":       0xffe1,
	"Control":     0xffe3,
	"Alt":         0xffe9,
	"Meta":        0xffeb,
	"OS":          0xffeb,
	"Super":       0xffeb,
	"CapsLock":    0xffe5,
	"ContextMenu": 0xff67,
	"PrintScreen": 0xff61,
	"ScrollLock":  0xff14,
	"Pause":       0xff13,
	"NumLock":     0xff7f,
	"F1":          0xffbe,
	"F2":          0xffbf,
	"F3":          0xffc0,
	"F4":          0xffc1,
	"F5":          0xffc2,
	"F6":          0xffc3,
	"F7":          0xffc4,
	"F8":          0xffc5,
	"F9":          0xffc6,
	"F10":         0xffc7,
	"F11":         0xffc8,
	"F12":         0xffc9,
}

func x11KeysymFor(key string) (uint32, bool) {
	if ks, ok := x11SpecialKeysyms[key]; ok {
		return ks, true
	}
	if key == " " {
		return 0x20, true
	}
	r, size := utf8.DecodeRuneInString(key)
	if size == 0 || size != len(key) {
		return 0, false
	}
	if r >= 0x20 && r <= 0x7e {
		return uint32(r), true
	}
	if r >= 0xa0 && r <= 0xff {
		return uint32(r), true
	}
	return 0x01000000 | uint32(r), true
}

func (s *x11InputState) closeLocked() {
	if s.conn != nil {
		_ = s.conn.Close()
	}
	s.conn = nil
	s.keysyms = nil
	s.root = 0
	s.major = 0
}

func (s *x11InputState) ensureLocked() error {
	if s.conn != nil {
		return nil
	}
	dpy := os.Getenv("DISPLAY")
	if dpy == "" {
		return errors.New("no DISPLAY")
	}
	host, dnum, err := parseDisplay(dpy)
	if err != nil {
		return err
	}
	conn, err := dialX11(host, dnum)
	if err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	body, err := x11Handshake(conn, dnum)
	if err != nil {
		_ = conn.Close()
		return err
	}
	scr, err := x11ParseSetup(body)
	if err != nil {
		_ = conn.Close()
		return err
	}
	if len(body) < 28 {
		_ = conn.Close()
		return errors.New("short X11 setup")
	}
	minKey := body[26]
	maxKey := body[27]

	// QueryExtension("XTEST")：16 字节请求（含 2 字节对齐 pad）。
	extReq := []byte{98, 0, 4, 0, 5, 0, 0, 0, 'X', 'T', 'E', 'S', 'T', 0, 0, 0}
	if _, err := conn.Write(extReq); err != nil {
		_ = conn.Close()
		return err
	}
	extRep := make([]byte, 32)
	if _, err := io.ReadFull(conn, extRep); err != nil {
		_ = conn.Close()
		return err
	}
	if extRep[0] != 1 || extRep[8] == 0 {
		_ = conn.Close()
		return errors.New("X11 XTEST extension unavailable")
	}
	major := extRep[9]

	// GetKeyboardMapping：建 keysym → keycode 表（先收无 shift 的列，再收 shift 列）。
	keysyms := map[uint32]x11KeyBinding{}
	if maxKey >= minKey {
		count := int(maxKey) - int(minKey) + 1
		req := []byte{101, 0, 2, 0, minKey, byte(count), 0, 0}
		if _, err := conn.Write(req); err != nil {
			_ = conn.Close()
			return err
		}
		hdr := make([]byte, 32)
		if _, err := io.ReadFull(conn, hdr); err != nil {
			_ = conn.Close()
			return err
		}
		if hdr[0] != 1 {
			_ = conn.Close()
			return errors.New("GetKeyboardMapping failed")
		}
		per := int(hdr[1])
		extra := int(binary.LittleEndian.Uint32(hdr[4:8])) * 4
		tbl := make([]byte, extra)
		if _, err := io.ReadFull(conn, tbl); err != nil {
			_ = conn.Close()
			return err
		}
		if per > 0 && extra >= count*per*4 {
			get := func(kc, idx int) uint32 {
				off := (kc*per + idx) * 4
				return binary.LittleEndian.Uint32(tbl[off : off+4])
			}
			for pass := 0; pass < 2; pass++ {
				for kc := 0; kc < count; kc++ {
					if pass >= per {
						break
					}
					ks := get(kc, pass)
					if ks == 0 {
						continue
					}
					if _, exists := keysyms[ks]; !exists {
						keysyms[ks] = x11KeyBinding{code: byte(int(minKey) + kc), shift: pass == 1}
					}
				}
			}
		}
	}
	_ = conn.SetDeadline(time.Time{})
	s.conn = conn
	s.root = scr.root
	s.width = scr.width
	s.height = scr.height
	s.major = major
	s.keysyms = keysyms
	return nil
}

func (s *x11InputState) writeLocked(req []byte) bool {
	if s.conn == nil {
		return false
	}
	if _, err := s.conn.Write(req); err != nil {
		s.closeLocked()
		return false
	}
	return true
}

// fakeInputLocked 发送一条 XTestFakeInput（36 字节）。
// typ: 2 KeyPress / 3 KeyRelease / 4 ButtonPress / 5 ButtonRelease / 6 MotionNotify。
func (s *x11InputState) fakeInputLocked(typ byte, detail byte, root uint32, x, y int16) bool {
	if s.conn == nil || s.major == 0 {
		return false
	}
	buf := make([]byte, 36)
	buf[0] = s.major
	buf[1] = 2 // X_XTestFakeInput
	binary.LittleEndian.PutUint16(buf[2:4], 9)
	buf[4] = typ
	buf[5] = detail
	binary.LittleEndian.PutUint32(buf[12:16], root)
	binary.LittleEndian.PutUint16(buf[24:26], uint16(x))
	binary.LittleEndian.PutUint16(buf[26:28], uint16(y))
	return s.writeLocked(buf)
}

func (s *x11InputState) keycodeLocked(keysym uint32) (x11KeyBinding, bool) {
	if s.keysyms == nil {
		return x11KeyBinding{}, false
	}
	b, ok := s.keysyms[keysym]
	return b, ok
}

func (s *x11InputState) tapKeyLocked(b x11KeyBinding) {
	if s.conn == nil {
		return
	}
	_ = s.fakeInputLocked(2, b.code, 0, 0, 0)
	_ = s.fakeInputLocked(3, b.code, 0, 0, 0)
}

func screenInputMove(absX, absY, canvasW, canvasH int) {
	x11Input.mu.Lock()
	defer x11Input.mu.Unlock()
	s := &x11Input
	if err := s.ensureLocked(); err != nil {
		dbg("x11 input: %v", err)
		return
	}
	x, y := absX, absY
	if canvasW > 0 && canvasH > 0 && s.width > 0 && s.height > 0 {
		x = absX * s.width / canvasW
		y = absY * s.height / canvasH
	}
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	if s.width > 0 && x >= s.width {
		x = s.width - 1
	}
	if s.height > 0 && y >= s.height {
		y = s.height - 1
	}
	if x > 0x7fff {
		x = 0x7fff
	}
	if y > 0x7fff {
		y = 0x7fff
	}
	// XWarpPointer：src=None, dst=root, dstX=x, dstY=y
	var buf [24]byte
	buf[0] = 41
	binary.LittleEndian.PutUint16(buf[2:4], 6)
	binary.LittleEndian.PutUint32(buf[4:8], 0)
	binary.LittleEndian.PutUint32(buf[8:12], s.root)
	binary.LittleEndian.PutUint16(buf[20:22], uint16(x))
	binary.LittleEndian.PutUint16(buf[22:24], uint16(y))
	s.writeLocked(buf[:])
}

func (s *x11InputState) buttonLocked(button byte, down bool) {
	if s.conn == nil {
		return
	}
	typ := byte(5)
	if down {
		typ = 4
	}
	_ = s.fakeInputLocked(typ, button, 0, 0, 0)
}

func screenInputButton(button string, down bool) {
	x11Input.mu.Lock()
	defer x11Input.mu.Unlock()
	s := &x11Input
	if err := s.ensureLocked(); err != nil {
		dbg("x11 input: %v", err)
		return
	}
	num := byte(1)
	if button == "right" {
		num = 3
	}
	s.buttonLocked(num, down)
}

func screenInputClick(button string) {
	screenInputButton(button, true)
	screenInputButton(button, false)
}

func screenInputWheel(direction string, amount int) {
	x11Input.mu.Lock()
	defer x11Input.mu.Unlock()
	s := &x11Input
	if err := s.ensureLocked(); err != nil {
		dbg("x11 input: %v", err)
		return
	}
	n := amount / 100
	if n < 1 {
		n = 1
	}
	if n > 5 {
		n = 5
	}
	btn := byte(4)
	if direction == "down" || direction == "Down" {
		btn = 5
	}
	for i := 0; i < n; i++ {
		s.buttonLocked(btn, true)
		s.buttonLocked(btn, false)
	}
}

func screenInputKey(key string, mods screenModifiers) {
	ks, ok := x11KeysymFor(key)
	if !ok {
		return
	}
	x11Input.mu.Lock()
	defer x11Input.mu.Unlock()
	s := &x11Input
	if err := s.ensureLocked(); err != nil {
		dbg("x11 input: %v", err)
		return
	}
	kb, ok := s.keycodeLocked(ks)
	if !ok {
		return
	}
	// 组装需要按住的修饰键（keysym）
	var modSyms []uint32
	if mods.Ctrl {
		modSyms = append(modSyms, 0xffe3)
	}
	if mods.Alt {
		modSyms = append(modSyms, 0xffe9)
	}
	if mods.Shift || kb.shift {
		modSyms = append(modSyms, 0xffe1)
	}
	if mods.Meta {
		modSyms = append(modSyms, 0xffeb)
	}
	// 若 key 本身是某个修饰键，避免同一键按两次
	filtered := modSyms[:0]
	for _, ms := range modSyms {
		if ms != ks {
			filtered = append(filtered, ms)
		}
	}
	modSyms = filtered
	var pressed []x11KeyBinding
	for _, ms := range modSyms {
		if mb, ok := s.keycodeLocked(ms); ok {
			if s.fakeInputLocked(2, mb.code, 0, 0, 0) {
				pressed = append(pressed, mb)
			}
		}
	}
	s.tapKeyLocked(kb)
	for i := len(pressed) - 1; i >= 0; i-- {
		_ = s.fakeInputLocked(3, pressed[i].code, 0, 0, 0)
	}
}

// resetX11Input 关闭并清空输入连接（测试/异常恢复用）。
func resetX11Input() {
	x11Input.mu.Lock()
	defer x11Input.mu.Unlock()
	x11Input.closeLocked()
}
