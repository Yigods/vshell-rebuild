//go:build windows

package agent

// Windows 屏幕控制注入：SetCursorPos + mouse_event + keybd_event（user32）。

import (
	"strings"
	"time"
)

var (
	procSetCursorPos = user32.NewProc("SetCursorPos")
	procMouseEvent   = user32.NewProc("mouse_event")
	procKeybdEvent   = user32.NewProc("keybd_event")
)

const (
	mouseEventLeftDown  = 0x0002
	mouseEventLeftUp    = 0x0004
	mouseEventRightDown = 0x0008
	mouseEventRightUp   = 0x0010
	mouseEventWheel     = 0x0800
	keyEventExtended    = 0x0001
	keyEventKeyUp       = 0x0002
)

type winKeySpec struct {
	vk    uint8
	shift bool
	ext   bool
}

func winKeyEvent(vk uint8, up, ext bool) {
	var flags uint32
	if ext {
		flags |= keyEventExtended
	}
	if up {
		flags |= keyEventKeyUp
	}
	_, _, _ = procKeybdEvent.Call(uintptr(vk), 0, uintptr(flags), 0)
}

var winSpecialKeys = map[string]winKeySpec{
	"Enter":       {0x0D, false, false},
	"Backspace":   {0x08, false, false},
	"Tab":         {0x09, false, false},
	"Escape":      {0x1B, false, false},
	" ":           {0x20, false, false},
	"Delete":      {0x2E, false, true},
	"Insert":      {0x2D, false, true},
	"Home":        {0x24, false, true},
	"End":         {0x23, false, true},
	"PageUp":      {0x21, false, true},
	"PageDown":    {0x22, false, true},
	"ArrowLeft":   {0x25, false, true},
	"ArrowUp":     {0x26, false, true},
	"ArrowRight":  {0x27, false, true},
	"ArrowDown":   {0x28, false, true},
	"Shift":       {0x10, false, false},
	"Control":     {0x11, false, false},
	"Alt":         {0x12, false, false},
	"Meta":        {0x5B, false, true},
	"OS":          {0x5B, false, true},
	"CapsLock":    {0x14, false, false},
	"ContextMenu": {0x5D, false, true},
	"PrintScreen": {0x2C, false, true},
	"ScrollLock":  {0x91, false, false},
	"Pause":       {0x13, false, false},
	"NumLock":     {0x90, false, false},
	"F1":          {0x70, false, false},
	"F2":          {0x71, false, false},
	"F3":          {0x72, false, false},
	"F4":          {0x73, false, false},
	"F5":          {0x74, false, false},
	"F6":          {0x75, false, false},
	"F7":          {0x76, false, false},
	"F8":          {0x77, false, false},
	"F9":          {0x78, false, false},
	"F10":         {0x79, false, false},
	"F11":         {0x7A, false, false},
	"F12":         {0x7B, false, false},
}

var winShiftedPunct = map[byte]byte{
	'~': '`', '!': '1', '@': '2', '#': '3', '$': '4', '%': '5', '^': '6', '&': '7', '*': '8',
	'(': '9', ')': '0', '_': '-', '+': '=', '{': '[', '}': ']', '|': '\\', ':': ';', '"': '\'',
	'<': ',', '>': '.', '?': '/',
}

func winKeyFor(key string) (winKeySpec, bool) {
	if spec, ok := winSpecialKeys[key]; ok {
		return spec, true
	}
	if len(key) != 1 {
		return winKeySpec{}, false
	}
	c := key[0]
	switch {
	case c >= 'a' && c <= 'z':
		return winKeySpec{vk: c - 'a' + 'A'}, true
	case c >= 'A' && c <= 'Z':
		return winKeySpec{vk: c, shift: true}, true
	case c >= '0' && c <= '9':
		return winKeySpec{vk: c}, true
	}
	if base, ok := winShiftedPunct[c]; ok {
		spec, _ := winKeyFor(string(base))
		spec.shift = true
		return spec, true
	}
	switch c {
	case '-':
		return winKeySpec{vk: 0xBD}, true
	case '=':
		return winKeySpec{vk: 0xBB}, true
	case '[':
		return winKeySpec{vk: 0xDB}, true
	case ']':
		return winKeySpec{vk: 0xDD}, true
	case '\\':
		return winKeySpec{vk: 0xDC}, true
	case ';':
		return winKeySpec{vk: 0xBA}, true
	case '\'':
		return winKeySpec{vk: 0xDE}, true
	case ',':
		return winKeySpec{vk: 0xBC}, true
	case '.':
		return winKeySpec{vk: 0xBE}, true
	case '/':
		return winKeySpec{vk: 0xBF}, true
	case '`':
		return winKeySpec{vk: 0xC0}, true
	}
	return winKeySpec{}, false
}

func screenInputMove(absX, absY, canvasW, canvasH int) {
	ensureDPIAware()
	sw, _, _ := procGetSystemMetrics.Call(smCxScreen)
	sh, _, _ := procGetSystemMetrics.Call(smCyScreen)
	w, h := int(sw), int(sh)
	if w <= 0 || h <= 0 {
		return
	}
	x, y := absX, absY
	if canvasW > 0 && canvasH > 0 {
		x = absX * w / canvasW
		y = absY * h / canvasH
	}
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	if x >= w {
		x = w - 1
	}
	if y >= h {
		y = h - 1
	}
	_, _, _ = procSetCursorPos.Call(uintptr(x), uintptr(y))
}

func screenInputButton(button string, down bool) {
	var flag uintptr
	if button == "right" {
		if down {
			flag = mouseEventRightDown
		} else {
			flag = mouseEventRightUp
		}
	} else {
		if down {
			flag = mouseEventLeftDown
		} else {
			flag = mouseEventLeftUp
		}
	}
	_, _, _ = procMouseEvent.Call(flag, 0, 0, 0, 0)
}

func screenInputClick(button string) {
	screenInputButton(button, true)
	// 按下与抬起之间保留 20ms，避免目标程序消息泵在同一周期合并事件导致漏点
	time.Sleep(20 * time.Millisecond)
	screenInputButton(button, false)
}

func screenInputWheel(direction string, amount int) {
	n := amount / 100
	if n < 1 {
		n = 1
	}
	if n > 5 {
		n = 5
	}
	delta := int32(120 * n)
	if strings.EqualFold(strings.TrimSpace(direction), "down") {
		delta = -delta
	}
	_, _, _ = procMouseEvent.Call(mouseEventWheel, 0, 0, uintptr(uint32(delta)), 0)
}

func screenInputKey(key string, mods screenModifiers) {
	spec, ok := winKeyFor(key)
	if !ok {
		return
	}
	needShift := spec.shift || mods.Shift
	var held []uint8
	isMod := func(vk uint8) bool { return vk == 0x10 || vk == 0x11 || vk == 0x12 || vk == 0x5B }
	addMod := func(vk uint8) {
		for _, h := range held {
			if h == vk {
				return
			}
		}
		held = append(held, vk)
		winKeyEvent(vk, false, vk == 0x5B)
	}
	if mods.Ctrl {
		addMod(0x11)
	}
	if mods.Alt {
		addMod(0x12)
	}
	if needShift {
		addMod(0x10)
	}
	if mods.Meta {
		addMod(0x5B)
	}
	if isMod(spec.vk) {
		// 按键本身是修饰键：只做一次按下抬起，避免与已按下的同名修饰键冲突
		winKeyEvent(spec.vk, false, spec.ext)
		winKeyEvent(spec.vk, true, spec.ext)
	} else {
		winKeyEvent(spec.vk, false, spec.ext)
		time.Sleep(8 * time.Millisecond)
		winKeyEvent(spec.vk, true, spec.ext)
	}
	for i := len(held) - 1; i >= 0; i-- {
		vk := held[i]
		winKeyEvent(vk, true, vk == 0x5B)
	}
}
