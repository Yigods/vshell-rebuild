// Package tunnel 隧道代理模块（socks5 / http / tcp / udp 端口转发）。
//
// 表单字段（取自前端 schema）：Id / ClientId / Mode / Remark / Port / Target /
// Username / Password。原程序 socks5 的隧道端口由 Port 指定，Target 只在 tcp/udp 用。
package tunnel

import (
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"

	"vshell/rebuild/internal/core"
	"vshell/rebuild/internal/httpx"
	"vshell/rebuild/internal/logx"
	"vshell/rebuild/internal/model"
	"vshell/rebuild/internal/store"
)

// Module 隧道管理。
type Module struct {
	st  *store.Store
	au  *httpx.Auth
	run *core.Manager
	// 多目标轮询的下标（按隧道 Id 记在内存里；官方是隧道对象上的 nowIndex）。
	rotMu  sync.Mutex
	rotIdx map[int]int
	// targets 是「官方只存内存、不落库」的 Target（第 119 轮实测：官方 add/edit
	// 之后 tunnels.TargetAddr 列恒为空串，而 /tunnel/list 的 Target 能回出来；
	// 重启进程后内存没了 → list 的 Target 变空）。key 是隧道 Id。
	tgtMu   sync.Mutex
	targets map[int]string
}

// New 构造模块。
func New(st *store.Store, au *httpx.Auth, run *core.Manager) *Module {
	return &Module{st: st, au: au, run: run, rotIdx: map[int]int{}, targets: map[int]string{}}
}

// setTarget / targetOf 维护「只存在内存里」的 Target。
func (m *Module) setTarget(id int, v string) {
	m.tgtMu.Lock()
	m.targets[id] = v
	m.tgtMu.Unlock()
}

func (m *Module) targetOf(id int) (string, bool) {
	m.tgtMu.Lock()
	v, ok := m.targets[id]
	m.tgtMu.Unlock()
	return v, ok
}

func (m *Module) dropTarget(id int) {
	m.tgtMu.Lock()
	delete(m.targets, id)
	m.tgtMu.Unlock()
}

// startTask 起一条隧道任务（第 129 轮实测对齐官方 4.9.3 的行为与日志）：
//
//	① 先打 "tunnel task <remark> start mode：<mode> port <port>"（全角冒号）；
//	② 按 ServerIp 绑端口（空 = 所有网卡）；绑失败只再打一行
//	   "clientId <cid> taskId <id> start error <err>"，**不影响接口返回**。
func (m *Module) startTask(t *model.Tunnel) {
	logx.Infof("tunnel task %s start mode：%s port %d", t.Remark, t.Mode, t.Port)
	onConn := func(clientID int, c net.Conn) {
		cur, err := m.st.Tunnel(t.Id)
		if err != nil || cur == nil {
			_ = c.Close()
			return
		}
		if strings.EqualFold(cur.Mode, "udp") {
			logx.Debugf("New udp connection,client %d,remote address %s", cur.ClientId, c.RemoteAddr().String())
		}
		m.serveProxied(cur.ClientId, cur.Mode, m.targetFor(cur), cur.Username, cur.Password, c)
	}
	if _, err := m.run.OpenPortModeHost(t.Id, t.ServerIp, t.Port, t.Mode, onConn); err != nil {
		logx.Errorf("clientId %d taskId %d start error %v", t.ClientId, t.Id, err)
	}
}

// Register 注册路由。
// Init 注册端口处理器：任何方式打开的隧道端口，接入的用户连接都走 ServeTunnel。
func (m *Module) Init() {
	m.run.SetPortHandler(func(id int, c net.Conn) {
		cur, err := m.st.Tunnel(id)
		if err != nil || cur == nil {
			_ = c.Close()
			return
		}
		m.serveProxied(cur.ClientId, cur.Mode, m.targetFor(cur), cur.Username, cur.Password, c)
	})
}

// tunnelTarget 取隧道的转发目标。
//
// 第 74 轮实测（fakeclient 抓参数帧）：官方的隧道参数帧里 `Host` 就是隧道配置的
// Target（`{"ConnType":"tcp","Host":"127.0.0.1:1",...}`，201 字节）；我们原来用
// `cur.Target.TargetStr`，但 store 只把 TargetAddr 读出来、从不填 TargetStr，
// 于是 `Host` 恒为空串（帧只有 190 字节），真客户端拿不到目标、隧道连不通。
func (m *Module) targetFor(t *model.Tunnel) string {
	// 第 119 轮：Target 只在内存里（DB 的 TargetAddr 恒空），所以先看内存，
	// 再看库里旧值兜底（重启前写进库的老数据 / 测试里的手工数据）。
	raw, ok := m.targetOf(t.Id)
	if !ok {
		raw = t.TargetAddr
		if raw == "" {
			raw = t.Target.TargetStr
		}
	}
	// 第 116 轮实测（官方）：Target 里用 **换行** 分隔多个目标时会轮询
	// （逗号 / JSON 数组都不行，直接当字符串）。轮询顺序是「先 +1 再取模」：
	// 3 个目标 [A,B,C] 实测 B,C,A,B,C,A（nowIndex 初值 0 → 第一个用下标 1）。
	parts := make([]string, 0, 2)
	for _, ln := range strings.Split(raw, "\n") {
		if v := strings.TrimSpace(ln); v != "" {
			parts = append(parts, v)
		}
	}
	if len(parts) <= 1 {
		return raw
	}
	// 每次接入都是重新从库里读的隧道行（NowIndex 永远是 0），计数器放内存里按
	// 隧道 Id 记，才能像官方那样接着轮。
	m.rotMu.Lock()
	m.rotIdx[t.Id]++
	i := m.rotIdx[t.Id] % len(parts)
	m.rotMu.Unlock()
	return parts[i]
}

func (m *Module) Register(mux *http.ServeMux) {
	g := m.au.Guard
	mux.HandleFunc("/api/tunnel/list", g(m.list))
	mux.HandleFunc("/api/tunnel/add", g(m.add))
	mux.HandleFunc("/api/tunnel/edit", g(m.edit))
	mux.HandleFunc("/api/tunnel/del", g(m.del))
	mux.HandleFunc("/api/tunnel/dellist", g(m.del))
	mux.HandleFunc("/api/tunnel/editremark", g(m.remark))
	mux.HandleFunc("/api/tunnel/start", g(m.start))
	mux.HandleFunc("/api/tunnel/stop", g(m.stop))
}

// view 是 /tunnel/list 的返回形态（比存储模型小，字段与前端表格一一对应）。
type view struct {
	Id        int    `json:"Id"`
	ClientId  int    `json:"ClientId"`
	Mode      string `json:"Mode"`
	Port      int    `json:"Port"`
	Target    string `json:"Target"`
	Username  string `json:"Username"`
	Password  string `json:"Password"`
	Remark    string `json:"Remark"`
	RunStatus bool   `json:"RunStatus"`
	IsConnect bool   `json:"IsConnect"`
}

func (m *Module) list(w http.ResponseWriter, r *http.Request) {
	page, size := httpx.Paging(r)
	items, total, err := m.st.Tunnels(page, size, httpx.BodyString(r, "search"))
	if err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	online := map[int]bool{}
	if m.run != nil {
		online = m.run.OnlineIDs()
	}
	// 空库时官方返回 items: null，所以不要初始化成空切片
	var out []view
	for _, t := range items {
		tgt, ok := m.targetOf(t.Id)
		if !ok {
			tgt = t.TargetAddr
		}
		// 第 119 轮实测：list 的 RunStatus 是**运行态**（端口此刻有没有开着）——DB 里
		// RunStatus 列官方恒为 0：add 成功但模式不合法/端口没起来时 list 也是 false。
		out = append(out, view{
			Id: t.Id, ClientId: t.ClientId, Mode: t.Mode, Port: t.Port, Target: tgt,
			Username: t.Username, Password: t.Password, Remark: t.Remark,
			RunStatus: m.run.RunningPort(t.Id), IsConnect: online[t.ClientId],
		})
	}
	httpx.OKSorted(w, map[string]any{"items": out, "total": total})
}

// req 是 /tunnel/add|edit 的入参（字段名与前端 schema 一致，Target 是字符串）。
//
// 第 119 轮实测：官方这几个字段全部是**大小写敏感的精确键**（gjson 风格）：
// `{"clientId":2}` → ClientId 0（未找到客户端）、`{"mode":"socks5"}` → Mode ""、
// edit 的 `{"id":1}` → not found；且任意 JSON 值都按「原始文本」当字符串/数字用
// （`"ClientId":"2"`、`"Port":"9602"`、`"Port":3.7`→3、`"Port":true`→1、
// `"Target":["a", "b"]` → 原文 `["a", "b"]`）。所以不用结构体解码，逐字段取。
type req struct {
	Id        int
	ClientId  int
	Mode      string
	Port      int
	Target    string
	Username  string
	Password  string
	Remark    string
	LocalPath string
	StripPre  string
	ServerIp  string
}

func parseReq(r *http.Request) req {
	return req{
		Id:        httpx.BodyID(r, "Id"),
		ClientId:  httpx.BodyID(r, "ClientId"),
		Mode:      httpx.BodyStr(r, "Mode"),
		Port:      httpx.BodyID(r, "Port"),
		Target:    httpx.BodyStr(r, "Target"),
		Username:  httpx.BodyStr(r, "Username"),
		Password:  httpx.BodyStr(r, "Password"),
		Remark:    httpx.BodyStr(r, "Remark"),
		LocalPath: httpx.BodyStr(r, "LocalPath"),
		StripPre:  httpx.BodyStr(r, "StripPre"),
		ServerIp:  httpx.BodyStr(r, "ServerIp"),
	}
}

// validMode 是官方 tunnel/add 认的模式集合（第 119 轮实测：tcp/udp/socks5/http；
// 其它（含空串、大写、带空格）一律 "the mode is not correct"）。
func validMode(s string) bool {
	switch s {
	case "tcp", "udp", "socks5", "http":
		return true
	}
	return false
}

// errPortBusy 是原程序"端口起不来"的原文案。
const errPortBusy = "The port cannot be opened because it may has been occupied or is no longer allowed."

func (m *Module) add(w http.ResponseWriter, r *http.Request) {
	in := parseReq(r)
	// 先校验端口能否监听（原程序顺序：端口 → 客户端 → 模式）。
	// 注意 DB 里存的是原始 Port（传 0 就存 0，监听由系统分配）。
	if _, err := m.run.OpenPort(0, in.Port); err != nil {
		httpx.Fail(w, errPortBusy)
		return
	}
	if in.ClientId == 0 {
		m.run.ClosePort(0)
		httpx.Fail(w, "未找到客户端")
		return
	}
	if _, err := m.st.Client(in.ClientId); err != nil {
		m.run.ClosePort(0)
		httpx.Fail(w, "未找到客户端")
		return
	}
	// 第 119 轮实测：官方在「端口检查 → 客户端存在」之后**先插库**，再判模式——
	// 模式不合法时虽然回 "the mode is not correct"，但库里那行**留着**（后面的
	// add 的 Id 会跳号就是这么来的）。
	// 另外：DB 里 Status=1 / RunStatus=0，Target 只在内存里（TargetAddr 列恒空串）。
	t := model.Tunnel{
		ClientId: in.ClientId, Mode: in.Mode, Port: in.Port,
		LocalPath: in.LocalPath, StripPre: in.StripPre, ServerIp: in.ServerIp,
		Username: in.Username, Password: in.Password, Remark: in.Remark,
		Status: true, RunStatus: false,
	}
	id, err := m.st.AddTunnel(&t)
	if err != nil {
		m.run.ClosePort(0)
		httpx.Fail(w, err.Error())
		return
	}
	m.setTarget(id, in.Target)
	if !validMode(in.Mode) {
		m.run.ClosePort(0)
		httpx.Fail(w, "the mode is not correct")
		return
	}
	m.run.ClosePort(0)
	t.Id = id
	m.startTask(&t)
	httpx.OKMsg(w, "add success")
}

func (m *Module) edit(w http.ResponseWriter, r *http.Request) {
	in := parseReq(r)
	cur, err := m.st.Tunnel(in.Id)
	if err != nil {
		httpx.Fail(w, "not found")
		return
	}
	// 第 119 轮实测（官方 edit 的判定顺序与覆盖语义）：
	//   1. Id 不存在（含大小写不对的 `id`）→ "not found"
	//   2. 请求里的 ClientId 在库里不存在（缺 → 0）→ "modified error,the client is not exist"
	//   3. Port != 0 时先试绑端口，绑不上 → 端口占用文案
	//   4. 整行覆盖：没传的字段（Mode/Port/ClientId/Username/Password/Remark/
	//      LocalPath/StripPre/ServerIp）会被清成零值；Status 恒置 1、RunStatus 恒置 0
	//      （编辑后隧道停掉）；Target 不落库、只更新内存（`Target` 传什么 List 就回什么）
	if _, err := m.st.Client(in.ClientId); err != nil {
		httpx.Fail(w, "modified error,the client is not exist")
		return
	}
	// 端口检查：同端口改（且这条隧道正在跑）放行 —— 官方此时不会报占用；
	// 其它情况先试着绑一下 :port，失败就回占用文案（旧隧道原样不动，实测）。
	if in.Port != 0 && !(in.Port == cur.Port && m.run.RunningPort(cur.Id)) {
		if _, err := m.run.OpenPort(0, in.Port); err != nil {
			httpx.Fail(w, errPortBusy)
			return
		}
		m.run.ClosePort(0)
	}
	if m.run.RunningPort(cur.Id) {
		m.run.ClosePort(cur.Id)
		logx.Infof("stop server id %d", cur.Id)
	}
	nt := model.Tunnel{
		Id: cur.Id, ClientId: in.ClientId, Mode: in.Mode, Port: in.Port,
		Username: in.Username, Password: in.Password, Remark: in.Remark,
		LocalPath: in.LocalPath, StripPre: in.StripPre, ServerIp: in.ServerIp,
		// 第 129 轮实测：官方 edit 之后 DB 里是 (Status=1, RunStatus=1)
		Status: true, RunStatus: true,
	}
	if err := m.st.UpdateTunnel(&nt); err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	m.setTarget(cur.Id, in.Target)
	// 官方 edit 只在 Mode 合法时才重新起任务（"tcp/udp/socks5/http"）：
	// 非法模式（含省略/空串）编辑后只打 stop server id、不启东、list RunStatus=false。
	// 合法模式即使 Port=0 也会起（绑随机端口，list RunStatus=true）。
	if validMode(nt.Mode) {
		m.startTask(&nt)
	}
	httpx.OKMsg(w, "modified success")
}

// del 第 119 轮实测：只认精确键 `id`（单个，数字/数字字符串/浮点；bool、数组、
// `ids` 数组都不认），但不管认没认出来都回 "delete success"。
func (m *Module) del(w http.ResponseWriter, r *http.Request) {
	var ids []int
	if id := httpx.BodyIntStrict(r, "id"); id != 0 {
		ids = []int{id}
	}
	for _, id := range ids {
		// 第 129 轮实测：只有真的在跑时 del 才打 "stop server id <id>"，停着的静默删
		if m.run.RunningPort(id) {
			logx.Infof("stop server id %d", id)
		}
		m.run.ClosePort(id)
		m.dropTarget(id)
	}
	if err := m.st.DeleteTunnels(ids); err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	httpx.OKMsg(w, "delete success")
}

func (m *Module) remark(w http.ResponseWriter, r *http.Request) {
	// 第 120 轮实测：精确键 `id` / `remark`，remark 走原始文本口径。
	if err := m.st.SetTunnelRemark(httpx.BodyID(r, "id"), httpx.BodyStr(r, "remark")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.Fail(w, "tunnel ID not found")
			return
		}
		httpx.Fail(w, err.Error())
		return
	}
	// 第 120 轮实测：tunnel/editremark 成功文案是 "save success"（不是 modified success）。
	httpx.OKMsg(w, "save success")
}

func (m *Module) start(w http.ResponseWriter, r *http.Request) { m.switchTo(w, r, true) }
func (m *Module) stop(w http.ResponseWriter, r *http.Request)  { m.switchTo(w, r, false) }

// switchTo 第 119 轮实测：只认精确键 `id`（单个；数字/数字字符串/浮点都行，
// bool/数组/null 一律当没给 → 直接回 start/stop error）。
func (m *Module) switchTo(w http.ResponseWriter, r *http.Request, on bool) {
	var ids []int
	if id := httpx.BodyIntStrict(r, "id"); id != 0 {
		ids = []int{id}
	}
	if len(ids) == 0 {
		// 实测：缺 id 时 start/stop 直接回各自的动作错误文案
		if on {
			httpx.Fail(w, "start error")
		} else {
			httpx.Fail(w, "stop error")
		}
		return
	}
	if _, err := m.st.Tunnel(ids[0]); err != nil {
		if on {
			httpx.Fail(w, "start error")
		} else {
			httpx.Fail(w, "stop error")
		}
		return
	}
	t, _ := m.st.Tunnel(ids[0])
	if on {
		// 第 129 轮实测：官方 start 先做一次"端口探测"（net.Listen :port 再关掉）——
		// 探测失败（隧道已在跑 / 端口被别人占）只打一行
		// "taskId <id> start error port <port> open failed"，然后照样回 start success；
		// 探测通过才真正起任务（tunnel task ...，绑 host:port，失败打 clientId 行）。
		// 探测按隧道协议来：udp 隧道已在跑时官方也会报 open failed（TCP 探测探不到 UDP 占用）
		if _, err := m.run.OpenPortMode(0, t.Port, t.Mode); err != nil {
			logx.Errorf("taskId %d start error port %d open failed", ids[0], t.Port)
			_ = m.st.SetTunnelStatus(ids[0], true, true)
			httpx.OKMsg(w, "start success")
			return
		}
		m.run.ClosePort(0)
		m.startTask(t)
		_ = m.st.SetTunnelStatus(ids[0], true, false)
		httpx.OKMsg(w, "start success")
		return
	}
	// stop：只有真在跑才成功（停着/绑定失败过的 → "stop error"，且不动库）
	if !m.run.RunningPort(ids[0]) {
		httpx.Fail(w, "stop error")
		return
	}
	m.run.ClosePort(ids[0])
	logx.Infof("stop server id %d", ids[0])
	_ = m.st.SetTunnelStatus(ids[0], false, true)
	httpx.OKMsg(w, "stop success")
}
