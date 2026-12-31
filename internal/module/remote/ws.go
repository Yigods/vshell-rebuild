package remote

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"vshell/rebuild/internal/core"
	"vshell/rebuild/internal/httpx"
)

// wsPipe 把 WebSocket 消息流适配成 io.ReadWriter（终端/屏幕桥接用）。
type wsPipe struct {
	ws     *httpx.WS
	buf    bytes.Buffer
	binary bool // 屏幕流必须发 binary 帧（浏览器按 ArrayBuffer + pako 解压 JPEG）

	// Windows 终端流做自适应 GBK/UTF-8 转码（浏览器 Text 帧要求严格 UTF-8）。
	windows bool
	mu      sync.Mutex
	dec     termOutputDecoder
}

func (p *wsPipe) Read(b []byte) (int, error) {
	if p.buf.Len() == 0 {
		op, data, err := p.ws.ReadMessage()
		if err != nil {
			return 0, err
		}
		if op == 0x8 {
			return 0, io.EOF
		}
		if p.windows && op == 0x1 {
			p.mu.Lock()
			gbkMode := p.dec.Mode() == 2
			p.mu.Unlock()
			if gbkMode {
				data = encodeGBK(string(data))
			}
		}
		p.buf.Write(data)
	}
	return p.buf.Read(b)
}

func (p *wsPipe) Write(b []byte) (int, error) {
	op := byte(0x1)
	if p.binary {
		op = 0x2
	}
	if p.windows {
		p.mu.Lock()
		s := p.dec.Decode(b)
		p.mu.Unlock()
		if s == "" {
			return len(b), nil
		}
		b = []byte(s)
	}
	if err := p.ws.WriteMessage(op, b); err != nil {
		return 0, err
	}
	return len(b), nil
}

// serveWS 是终端/屏幕 WebSocket 的公共实现：鉴权 → 升级 → 在 chan 上开一条流
// → 双向裸数据泵。
func (m *Module) serveWS(w http.ResponseWriter, r *http.Request, mode string) {
	if !m.au.Check(w, r) {
		return
	}
	id, _ := strconv.Atoi(r.URL.Query().Get("id"))
	// 实测：两个控制器在**升级前**就判客户端，文案还不一样：
	//   terminal/ws → 客户端不在线 "client is close"
	//   screen/ws   → 客户端查不到 "未找到客户端"
	if !m.run.HasClient(id) {
		if mode == "screen" {
			httpx.Fail(w, "未找到客户端")
			return
		}
		httpx.Fail(w, "client is close")
		return
	}
	cl := m.run.ClientMeta(id)
	if mode == "screen" && cl != nil {
		// 官方：dns/doh/dot/oss 隧道不支持屏幕流，升级前直接报错。
		if screenUnsupportedTp(cl.Tp) {
			httpx.Fail(w, "not support dns,doh,dot,oss")
			return
		}
	}
	ws, err := httpx.Upgrade(w, r)
	if err != nil {
		// Upgrade 失败时自己已经把官方的 400/405 文案写完了（第 103 轮），这里再
		// 塞一个 JSON 会被 Go 当成超写 Content-Length → 连接被关（官方是 keep-alive）。
		return
	}
	defer ws.Close()

	cfg := core.StreamCfg{
		ConnType:   mode,
		Host:       "v",
		RemoteAddr: "v",
		Pass:       "v",
		Type:       mode,
		Z1:         mode,
	}
	if mode == "screen" {
		// 屏幕的参数帧 Host 是空串（终端是 "v"），抓包实录。
		cfg.Host = ""
	}
	win := cl != nil && (cl.OsName == "windows_amd64" || cl.OsName == "windows_386")
	m.run.ServeStream(id, cfg, &wsPipe{ws: ws, binary: mode == "screen", windows: mode == "terminal" && win})
}

// terminalShell 对应 /terminal/shell（Type=M）：返回客户端执行命令的输出。
func (m *Module) terminalShell(w http.ResponseWriter, r *http.Request) {
	// 第 117 轮实测：官方这里看的是「库里有没有这个客户端」，不是在线——
	// 存在的（离线也行）走发请求那步 → 发不出去时回 "connection error"；
	// 库里根本没有这条（id=0/999/3/5…）才回 "client is close"。
	id := paramID(r)
	if !m.run.ClientExists(id) {
		httpx.Fail(w, "client is close")
		return
	}
	// 反汇编：`TerminalController.Shell` 读 `id`(JsonGetInt) 和 **`command`**(JsonGetStr, 7 字节)，
	// 类型码是 0x143A9B9 处的单字节 = 'M'；命令放在 Req.Z1（信封里紧随 ConnType 之后）。
	cmd := param(r, "command")
	body, err := m.run.Request(id, envelope("M", cmd), nil)
	if err != nil {
		// 第 71 轮实测（官方 8083）：客户端**在线**但这次请求发不出去（没 chan）
		// 时官方回 "connection error"；只有"不在线"（id=999/0）才是 "client is close"。
		httpx.Fail(w, ErrOffline)
		return
	}
	win := false
	if cl := m.run.ClientMeta(id); cl != nil {
		win = cl.OsName == "windows_amd64" || cl.OsName == "windows_386"
	}
	raw := string(body)
	raw = strings.TrimSuffix(strings.TrimPrefix(raw, "->|"), "|<-")
	if strings.HasPrefix(raw, "ERROR://") {
		msg := strings.TrimPrefix(raw, "ERROR://")
		if win {
			var dec termOutputDecoder
			msg = dec.Decode([]byte(msg))
		}
		httpx.Fail(w, msg)
		return
	}
	res := raw
	if win {
		var dec termOutputDecoder
		res = dec.Decode([]byte(raw))
	}
	httpx.OK(w, res)
}

// screenUnsupportedTp 返回该监听/传输模式是否不支持屏幕流（官方行为）。
func screenUnsupportedTp(tp string) bool {
	switch tp {
	case "dns", "doh", "dot", "oss":
		return true
	}
	return false
}

// terminalWs / screenWs 是两条 WebSocket 桥。
func (m *Module) terminalWs(w http.ResponseWriter, r *http.Request) { m.serveWS(w, r, "terminal") }
func (m *Module) screenWs(w http.ResponseWriter, r *http.Request)   { m.serveWS(w, r, "screen") }
