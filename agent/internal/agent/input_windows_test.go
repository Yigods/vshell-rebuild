//go:build windows

package agent

import (
	"syscall"
	"testing"
	"unsafe"
)

type winPoint struct{ X, Y int32 }

// TestWindowsInputCursor 验证鼠标坐标缩放与 SetCursorPos 生效（测试后恢复原位置）。
func TestWindowsInputCursor(t *testing.T) {
	procGetCursorPos := user32.NewProc("GetCursorPos")
	get := func() (int, int) {
		var p winPoint
		_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&p)))
		return int(p.X), int(p.Y)
	}
	ox, oy := get()
	defer func() { _, _, _ = procSetCursorPos.Call(uintptr(ox), uintptr(oy)) }()
	sw, _, _ := procGetSystemMetrics.Call(smCxScreen)
	sh, _, _ := procGetSystemMetrics.Call(smCyScreen)
	if int(sw) <= 0 || int(sh) <= 0 {
		t.Skip("no screen metrics")
	}
	screenInputMove(500, 500, 1000, 1000)
	x, y := get()
	wx, wy := int(sw)/2, int(sh)/2
	if x < wx-2 || x > wx+2 || y < wy-2 || y > wy+2 {
		t.Fatalf("cursor=(%d,%d) want ~(%d,%d)", x, y, wx, wy)
	}
}

func TestWindowsKeyMapping(t *testing.T) {
	cases := map[string]uint8{
		"a": 0x41, "A": 0x41, "1": 0x31, "Enter": 0x0D, " ": 0x20,
		"ArrowLeft": 0x25, "F5": 0x74, "-": 0xBD, "/": 0xBF,
	}
	for k, want := range cases {
		spec, ok := winKeyFor(k)
		if !ok || spec.vk != want {
			t.Fatalf("winKeyFor(%q) = %+v ok=%v, want vk=%#x", k, spec, ok, want)
		}
	}
	if spec, ok := winKeyFor("!"); !ok || spec.vk != '1' || !spec.shift {
		t.Fatalf("winKeyFor(!) = %+v", spec)
	}
	if _, ok := winKeyFor("NoSuchKey"); ok {
		t.Fatal("unexpected mapping for NoSuchKey")
	}
	if syscall.Errno(0) != 0 { // keep syscall import used on all toolchains
		t.Fatal()
	}
}
