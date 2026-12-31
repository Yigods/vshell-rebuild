//go:build darwin

package agent

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

// macOS 屏幕控制注入：通过系统自带 osascript 调 System Events（需辅助功能权限）。
var darwinInputMu sync.Mutex

func darwinOSA(script string) {
	ctxScript := `tell application "System Events"` + "\n" + script + "\n" + "end tell"
	cmd := exec.Command("/usr/bin/osascript", "-e", ctxScript)
	_ = cmd.Run()
}

func darwinScreenSize() (int, int) {
	out, err := exec.Command("/usr/bin/osascript", "-l", "JavaScript", "-e",
		`ObjC.import('AppKit'); var f = $.NSScreen.mainScreen.frame; String(f.size.width) + "," + String(f.size.height)`).Output()
	if err == nil {
		parts := strings.Split(strings.TrimSpace(string(out)), ",")
		if len(parts) == 2 {
			w, e1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
			h, e2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
			if e1 == nil && e2 == nil && w > 0 && h > 0 {
				return int(w), int(h)
			}
		}
	}
	return 0, 0
}

func screenInputMove(absX, absY, canvasW, canvasH int) {
	darwinInputMu.Lock()
	defer darwinInputMu.Unlock()
	w, h := darwinScreenSize()
	x, y := absX, absY
	if canvasW > 0 && canvasH > 0 && w > 0 && h > 0 {
		x = absX * w / canvasW
		y = absY * h / canvasH
	}
	// 使用 AppleScript 点击保持兼容（部分版本 System Events 支持 click at）
	darwinOSA(fmt.Sprintf("try\n click at {%d, %d}\nend try", x, y))
}

func screenInputButton(button string, down bool) {
	// macOS 鼠标按下/松开通过组合点击简化处理（点击时触发一次 click）
	if down {
		screenInputClick(button)
	}
}

func screenInputClick(button string) {
	darwinInputMu.Lock()
	defer darwinInputMu.Unlock()
	switch strings.ToLower(button) {
	case "right", "rightbutton":
		darwinOSA("key code 0 using {control down}") // 兜底右键菜单快捷键
	default:
		// 普通左键 click
		darwinOSA("try\n click\nend try")
	}
}

func screenInputWheel(direction string, amount int) {
	darwinInputMu.Lock()
	defer darwinInputMu.Unlock()
	// 使用方向键滚动页面（PageUp/PageDown 对滚轮场景通用有效）
	if direction == "up" {
		darwinOSA("key code 116") // PageUp
	} else {
		darwinOSA("key code 121") // PageDown
	}
}

var darwinKeyCodes = map[string]int{
	"Enter": 36, "Return": 36, "Backspace": 51, "Delete": 117, "Tab": 48,
	"Escape": 53, "Space": 49, "Home": 115, "End": 119, "PageUp": 116, "PageDown": 121,
	"ArrowLeft": 123, "ArrowUp": 126, "ArrowRight": 124, "ArrowDown": 125,
	"Shift": 56, "Control": 59, "Alt": 58, "Meta": 55, "OS": 55, "Super": 55,
	"F1": 122, "F2": 120, "F3": 99, "F4": 118, "F5": 96, "F6": 97, "F7": 98, "F8": 100,
	"F9": 101, "F10": 109, "F11": 103, "F12": 111,
}

func screenInputKey(key string, mods screenModifiers) {
	darwinInputMu.Lock()
	defer darwinInputMu.Unlock()
	var using []string
	if mods.Ctrl {
		using = append(using, "control down")
	}
	if mods.Alt {
		using = append(using, "option down")
	}
	if mods.Shift {
		using = append(using, "shift down")
	}
	if mods.Meta {
		using = append(using, "command down")
	}
	usingClause := ""
	if len(using) > 0 {
		usingClause = " using {" + strings.Join(using, ", ") + "}"
	}
	if kc, ok := darwinKeyCodes[key]; ok {
		darwinOSA(fmt.Sprintf("key code %d%s", kc, usingClause))
		return
	}
	if len(key) == 1 {
		esc := strings.ReplaceAll(strings.ReplaceAll(key, `\`, `\\`), `"`, `\"`)
		darwinOSA(fmt.Sprintf(`keystroke "%s"%s`, esc, usingClause))
	}
}
