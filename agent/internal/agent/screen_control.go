package agent

// 屏幕监控控制消息（前端 ScreenTab 组件通过 screen raw 流下发的 JSON）：
//   {"type":"1","absX":..,"absY":..,"canvasWidth":..,"canvasHeight":..}  鼠标移动（画布坐标）
//   {"type":"2"}                                                         左键单击
//   {"type":"3","key":"a"}（兼容旧前端 {"type":"3","keyCode":"a"}）          普通按键
//   {"type":"4"}                                                         右键单击
//   {"type":"5"}                                                         左键按下（长按/拖拽开始）
//   {"type":"6"}                                                         左键抬起（拖拽结束）
//   {"type":"7","direction":"up|down","amount":N}                        滚轮
//   {"type":"8","key":"a","modifiers":{"ctrl":..,"alt":..,"shift":..,"meta":..}} 组合键
//   {"type":"10"}                                                        前端离开页面（立即释放按键并收尾）

import (
	"encoding/json"
	"io"
	"sync"
)

type screenModifiers struct {
	Ctrl  bool `json:"ctrl"`
	Alt   bool `json:"alt"`
	Shift bool `json:"shift"`
	Meta  bool `json:"meta"`
}

type screenControlMsg struct {
	Type         string          `json:"type"`
	AbsX         int             `json:"absX"`
	AbsY         int             `json:"absY"`
	CanvasWidth  int             `json:"canvasWidth"`
	CanvasHeight int             `json:"canvasHeight"`
	Key          string          `json:"key"`
	KeyCode      interface{}     `json:"keyCode"` // 兼容旧版前端普通按键传 keyCode 字段（值为字符串或 VK 数字）
	Modifiers    screenModifiers `json:"modifiers"`
	Direction    string          `json:"direction"`
	Amount       int             `json:"amount"`
}

// ---- 按下状态跟踪：屏幕流退出或异常断开时强制释放，防止左键卡死在按住状态 ----

var screenBtnState = struct {
	sync.Mutex
	held map[string]bool
}{held: make(map[string]bool)}

func noteButtonChange(button string, down bool) {
	screenBtnState.Lock()
	if down {
		screenBtnState.held[button] = true
	} else {
		delete(screenBtnState.held, button)
	}
	screenBtnState.Unlock()
}

// releaseHeldScreenInputs 释放所有仍处于按住状态的远程鼠标键，避免目标机左键被卡死暴露。
func releaseHeldScreenInputs() {
	screenBtnState.Lock()
	buttons := make([]string, 0, len(screenBtnState.held))
	for b := range screenBtnState.held {
		buttons = append(buttons, b)
	}
	screenBtnState.held = make(map[string]bool)
	screenBtnState.Unlock()
	for _, b := range buttons {
		screenInputButton(b, false)
	}
}

// extractKey 从 key 或 keyCode 中提取按键字符串。
func extractKey(m *screenControlMsg) string {
	if m.Key != "" {
		return m.Key
	}
	switch v := m.KeyCode.(type) {
	case string:
		return v
	case float64:
		return vkNameFromInt(int(v))
	default:
		return ""
	}
}

// vkNameFromInt 把常见 Windows 虚拟键码转成 winKeyFor 可识别的名称。
func vkNameFromInt(vk int) string {
	switch {
	case vk >= 0x41 && vk <= 0x5A:
		// 数字键码形式的 A-Z 默认小写输入（无 Shift 修饰）
		return string(rune('a' + (vk - 0x41)))
	case vk >= 0x30 && vk <= 0x39:
		return string(rune('0' + (vk - 0x30)))
	}
	switch vk {
	case 0x0D:
		return "Enter"
	case 0x08:
		return "Backspace"
	case 0x09:
		return "Tab"
	case 0x1B:
		return "Escape"
	case 0x20:
		return " "
	case 0x2E:
		return "Delete"
	}
	return ""
}

// muxRawReader 把 muxStream 的 raw 读适配成 io.Reader（按可用字节返回，不等待填满）。
type muxRawReader struct{ st *muxStream }

func (r *muxRawReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return r.st.readRaw(p)
}

func handleScreenControl(m *screenControlMsg) {
	switch m.Type {
	case "1":
		screenInputMove(m.AbsX, m.AbsY, m.CanvasWidth, m.CanvasHeight)
	case "2":
		// 若左键已处于按住拖拽状态，忽略尾随和意外重复的单击，避免拖拽被意外点击打断
		screenBtnState.Lock()
		isHeld := screenBtnState.held["left"]
		screenBtnState.Unlock()
		if !isHeld {
			screenInputClick("left")
		}
	case "3", "8":
		key := extractKey(m)
		if key != "" {
			screenInputKey(key, m.Modifiers)
		}
	case "4":
		screenInputClick("right")
	case "5":
		noteButtonChange("left", true)
		screenInputButton("left", true)
	case "6":
		noteButtonChange("left", false)
		screenInputButton("left", false)
	case "7":
		screenInputWheel(m.Direction, m.Amount)
	case "10":
		// 前端离开页面：立即释放所有按住的按键
		releaseHeldScreenInputs()
	}
}

// readScreenControls 持续从 screen raw 流读取控制 JSON。
// 对连续到达的高频鼠标移动（type=1）做最新坐标合并（coalescing），避免操作端快速划动后
// 目标机光标“慢动作回放轨迹”；遇到点击/按键等非移动消息时先落位最后一次移动再执行，防误点。
func readScreenControls(st *muxStream) error {
	msgCh := make(chan *screenControlMsg, 128)
	go func() {
		dec := json.NewDecoder(&muxRawReader{st: st})
		for {
			var m screenControlMsg
			if err := dec.Decode(&m); err != nil {
				close(msgCh)
				return
			}
			mc := m
			msgCh <- &mc
		}
	}()

	var pendingMove *screenControlMsg
	flushMove := func() {
		if pendingMove != nil {
			handleScreenControl(pendingMove)
			pendingMove = nil
		}
	}

	for {
		m, ok := <-msgCh
		if !ok {
			flushMove()
			return io.EOF
		}
		if m.Type != "1" {
			flushMove()
			handleScreenControl(m)
			if m.Type == "10" {
				return io.EOF
			}
			continue
		}

		// 当前为移动消息：非阻塞吸收紧随其后的连续移动，合并为最新坐标
		pendingMove = m
		closedInBurst := false
		for {
			select {
			case nxt, ok := <-msgCh:
				if !ok {
					closedInBurst = true
					break
				}
				if nxt.Type == "1" {
					pendingMove = nxt
					continue
				}
				flushMove()
				handleScreenControl(nxt)
				if nxt.Type == "10" {
					return io.EOF
				}
				goto nextMsg
			default:
				// 没有更多立即积压的消息：立即执行最新位置，保证实时跟手不拖尾
				flushMove()
				goto nextMsg
			}
			if closedInBurst {
				break
			}
		}
		flushMove()
		return io.EOF
	nextMsg:
	}
}
