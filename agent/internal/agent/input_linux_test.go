//go:build linux

package agent

import (
	"encoding/binary"
	"io"
	"os"
	"testing"
	"time"
)

// TestX11InputInjection 在 Xvfb（DISPLAY 已设置）下验证屏幕控制注入：
//   - 鼠标移动后 QueryPointer 位置正确；
//   - 按键/组合键/鼠标键/滚轮请求不产生 X11 协议错误（后续 QueryPointer 回复类型仍为 1）。
func TestX11InputInjection(t *testing.T) {
	if os.Getenv("DISPLAY") == "" {
		t.Skip("no DISPLAY")
	}
	resetX11Input()
	defer resetX11Input()

	// 查询指针（兼作协议错误探针：若前面的 FakeInput 出错，先读到的是 Error 包 type=0）。
	checkPointer := func() (int16, int16) {
		t.Helper()
		x11Input.mu.Lock()
		defer x11Input.mu.Unlock()
		s := &x11Input
		if err := s.ensureLocked(); err != nil {
			t.Fatalf("ensure: %v", err)
		}
		if s.major == 0 {
			t.Fatal("XTEST major opcode 0")
		}
		var qp [8]byte
		qp[0] = 38
		binary.LittleEndian.PutUint16(qp[2:4], 2)
		binary.LittleEndian.PutUint32(qp[4:8], s.root)
		_ = s.conn.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := s.conn.Write(qp[:]); err != nil {
			t.Fatalf("query write: %v", err)
		}
		var r []byte
		for {
			r = make([]byte, 32)
			if _, err := io.ReadFull(s.conn, r); err != nil {
				t.Fatalf("query read: %v", err)
			}
			if r[0] == 0 {
				t.Fatalf("X11 error packet: code %d", r[1])
			}
			if r[0] == 1 {
				break
			}
			// 事件包（如启动时的 MappingNotify）跳过
		}
		_ = s.conn.SetDeadline(time.Time{})
		return int16(binary.LittleEndian.Uint16(r[16:18])), int16(binary.LittleEndian.Uint16(r[18:20]))
	}

	screenInputMove(300, 200, 640, 480)
	x11Input.mu.Lock()
	wantX, wantY := int16(300*x11Input.width/640), int16(200*x11Input.height/480)
	x11Input.mu.Unlock()
	x, y := checkPointer()
	if x != wantX || y != wantY {
		t.Fatalf("pointer = (%d,%d), want (%d,%d)", x, y, wantX, wantY)
	}
	screenInputKey("a", screenModifiers{})
	checkPointer()
	screenInputKey("A", screenModifiers{Shift: true})
	checkPointer()
	screenInputKey("Enter", screenModifiers{})
	checkPointer()
	screenInputKey("c", screenModifiers{Ctrl: true})
	checkPointer()
	screenInputButton("left", true)
	screenInputButton("left", false)
	checkPointer()
	screenInputClick("right")
	checkPointer()
	screenInputWheel("up", 120)
	screenInputWheel("down", 240)
	checkPointer()
}
