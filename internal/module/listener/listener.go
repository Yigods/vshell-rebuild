// Package listener 监听管理模块（增删改查 + 启停 + 备注）。
//
// 参数怪癖（线上实测，务必保持）：
//   - ws 模式填 WsConnectAddr（ws://xxx 或 wss://xxx），服务端存进 ConnectAddr 列，
//     非 ws 协议串直接回 "not websocket url"
//   - add/edit 只认 body 里的 Go 字段名：Mode / ListenAddr / ConnectAddr / Vkey /
//     EncryptSalt / DNSDomain / PublicDNS / MaxDNSsize / OssUrl / DisconnectTimeout / PingInterval
//   - del/dellist/start/stop 用小写 id
package listener

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"vshell/rebuild/internal/core"
	"vshell/rebuild/internal/httpx"
	"vshell/rebuild/internal/model"
	"vshell/rebuild/internal/store"
)

// Module 监听管理。
type Module struct {
	st  *store.Store
	au  *httpx.Auth
	run *core.Manager
	vip bool
}

// New 构造模块。vip 对应原版授权/配置的 vip 开关（OSS 模式监听器的门槛）。
func New(st *store.Store, au *httpx.Auth, run *core.Manager, vip bool) *Module {
	return &Module{st: st, au: au, run: run, vip: vip}
}

// Register 注册路由。
func (m *Module) Register(mux *http.ServeMux) {
	g := m.au.Guard
	mux.HandleFunc("/api/listener/list", g(m.list))
	mux.HandleFunc("/api/listener/add", g(m.add))
	mux.HandleFunc("/api/listener/edit", g(m.edit))
	mux.HandleFunc("/api/listener/del", g(m.del))
	mux.HandleFunc("/api/listener/dellist", g(m.del))
	mux.HandleFunc("/api/listener/editremark", g(m.remark))
	mux.HandleFunc("/api/listener/start", g(m.start))
	mux.HandleFunc("/api/listener/stop", g(m.stop))
}

func (m *Module) list(w http.ResponseWriter, r *http.Request) {
	// 第 125 轮实测：跟 client/list 一样，带非空 `sort` 直接 HTTP 500 空 body。
	if s := httpx.BodyString(r, "sort"); s != "" {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	page, size := httpx.Paging(r)
	items, total, err := m.st.Listeners(page, size, httpx.BodyString(r, "search"))
	if err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	// 125 轮实测：`status` 走 gjson 的 **Bool** 口径（true/1/2/-1/"1"/"true"/"t"/"T"/1.0
	// 都算真；false、**以及 null/数组/对象**都算假），为真时只留 Status==true 的那些
	// 监听器（在本页结果里筛，total 照旧是全量）。
	// 注意跟 client/list 不一样：那边是「Int==1 → items 直接清空」。
	if httpx.BodyBool(r, "status") {
		kept := items[:0]
		for _, it := range items {
			if it.Status {
				kept = append(kept, it)
			}
		}
		items = kept
	}
	// ws 模式额外回一个 WsConnectAddr（与 ConnectAddr 同值），其它模式不出现该键
	for i := range items {
		if items[i].Mode == "ws" {
			items[i].WsConnectAddr = items[i].ConnectAddr
		}
	}
	httpx.OKSorted(w, map[string]any{"items": items, "total": total})
}

// req 是 add/edit 的入参 DTO：比 model.Listener 多一个 WsConnectAddr
// （前端 ws 模式填的是"ws连接地址"，服务端存进 ConnectAddr 列）。
type req struct {
	model.Listener
	WsConnectAddr string
}

// parseReq 第 122 轮实测：官方 listener/add|edit 的字段同样是「精确键 + 原始文本」
// （gjson 口径）——`{"remark":..}`/`{"mode":..}` 小写不认；`{"Mode":5}`→"5"、
// `{"Mode":["a"]}`→`["a"]`、`{"EncryptSalt":true}`→"true"、`{"ListenAddr":1.5}`→"1.5"；
// 数值字段走 Int 口径：`"5"`→5、1.5→1、true→1。
func parseReq(r *http.Request) req {
	var out req
	out.Mode = httpx.BodyStr(r, "Mode")
	out.ListenAddr = httpx.BodyStr(r, "ListenAddr")
	out.ConnectAddr = httpx.BodyStr(r, "ConnectAddr")
	out.Remark = httpx.BodyStr(r, "Remark")
	out.Vkey = httpx.BodyStr(r, "Vkey")
	out.EncryptSalt = httpx.BodyStr(r, "EncryptSalt")
	out.DNSDomain = httpx.BodyStr(r, "DNSDomain")
	out.PublicDNS = httpx.BodyStr(r, "PublicDNS")
	out.OssUrl = httpx.BodyStr(r, "OssUrl")
	out.WsConnectAddr = httpx.BodyStr(r, "WsConnectAddr")
	out.DisconnectTimeout = httpx.BodyID(r, "DisconnectTimeout")
	out.PingInterval = httpx.BodyID(r, "PingInterval")
	out.MaxDNSsize = httpx.BodyID(r, "MaxDNSsize")
	return out
}

// applyWs 把 WsConnectAddr 合并进 ConnectAddr，并按原程序规则校验：
// ws 模式必须是 ws:// 或 wss:// 开头，否则返回 "not websocket url"（不落库）。
func (in *req) applyWs() error {
	if in.Mode != "ws" {
		return nil
	}
	addr := in.WsConnectAddr
	if addr == "" {
		addr = in.ConnectAddr
	}
	if !isWsURL(addr) {
		return errNotWsURL
	}
	in.ConnectAddr = addr
	return nil
}

var errNotWsURL = errors.New("not websocket url")

func isWsURL(s string) bool {
	return strings.HasPrefix(s, "ws://") || strings.HasPrefix(s, "wss://")
}

func (m *Module) add(w http.ResponseWriter, r *http.Request) {
	in := parseReq(r)
	// VIP 校验在取号之前（oss 监听器需要授权；与参考/官方门槛一致）。
	if in.Mode == "oss" && !m.vip {
		httpx.Fail(w, "Not VIP License")
		return
	}
	// 原程序先取号再校验：参数不合法的 add 也会吃掉一个号（对拍时体现为下一条
	// 失败的 add 报出来的 id 比这边大）。顺序照抄，别挪到校验后面。
	in.Listener.Id = m.st.NextID("listeners")
	if err := in.applyWs(); err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	l := in.Listener
	// 实测：不传 Mode 时官方**存空串**（不会兜底成 tcp）。空 Mode 不会被启动，
	// 但记录照样进库、add 照样回 success。
	// 原程序 add 会忽略传入的 MaxDNSsize，固定 512
	l.MaxDNSsize = 512
	l.Status = true
	l.WsConnectAddr = "" // 只读字段，落库前清掉
	id, err := m.st.AddListener(&l)
	if err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	l.Id = id
	// 原程序 add 时不管 Mode 认不认识都会真去起监听器（实测 Mode=bad / 空串 也会
	// 照样绑 TCP 并走同一套 core 握手；doh/dot 绑 UDP，wss 绑 TCP、按普通 core 处理）。
	// 只有 oss 不绑端口（轮询 OssUrl）。启动失败时删掉这条记录并回 start error。
	// 启动失败则删掉这条记录并回 "listener <id> start error addr <addr> open failed"
	if err := m.run.Start(&l); err != nil {
		_ = m.st.DeleteListeners([]int{id})
		httpx.Fail(w, startErr(id, l.ListenAddr))
		return
	}
	httpx.OKMsg(w, "add success")
}

func (m *Module) edit(w http.ResponseWriter, r *http.Request) {
	in := parseReq(r)
	// 第 117 轮实测（官方）：listener/edit 的 id 是从**map 里精确取 `Id`**（大小写敏感，
	// `{"id":1}` / `{"ID":1}` 都当没给 → "id is null"），值支持 number / 字符串数字 /
	// bool（true→1）；结构体解码则是大小写不敏感且不认字符串，所以这里单独按 map 再读一遍。
	if v, ok := bodyIDExact(r); ok {
		in.Id = v
	} else {
		in.Id = 0
	}
	if in.Id == 0 {
		// 实测：原程序 edit 缺 id 时回 "id is null"（其它接口是 not found / id error）
		httpx.Fail(w, "id is null")
		return
	}
	cur, err := m.st.Listener(in.Id)
	if err != nil {
		httpx.Fail(w, "not found")
		return
	}
	if in.Mode == "oss" && !m.vip {
		httpx.Fail(w, "Not VIP License")
		return
	}
	// 编辑时按"合并后的模式"判断：只有最终是 ws 才校验地址
	mergedMode := cur.Mode
	if in.Mode != "" {
		mergedMode = in.Mode
	}
	if mergedMode == "ws" && (in.WsConnectAddr != "" || in.ConnectAddr != "") {
		if !isWsURL(firstNonEmpty(in.WsConnectAddr, in.ConnectAddr)) {
			httpx.Fail(w, errNotWsURL.Error())
			return
		}
	}
	// edit 是整行覆盖：没传的字段会被清空（不是合并）；Status 保持不变
	nl := in.Listener
	if in.WsConnectAddr != "" {
		nl.ConnectAddr = in.WsConnectAddr
	}
	nl.Id = cur.Id
	nl.Status = cur.Status
	nl.MaxDNSsize = 512
	if err := m.st.UpdateListener(&nl); err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	httpx.OKMsg(w, "modified success")
}

func (m *Module) del(w http.ResponseWriter, r *http.Request) {
	ids := parseIds(r)
	for _, id := range ids {
		m.run.Stop(id)
	}
	if err := m.st.DeleteListeners(ids); err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	httpx.OKMsg(w, "delete success")
}

func (m *Module) remark(w http.ResponseWriter, r *http.Request) {
	// 第 120 轮实测：精确键 `id` / `remark`，remark 走原始文本口径。
	if err := m.st.SetListenerRemark(httpx.BodyID(r, "id"), httpx.BodyStr(r, "remark")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.Fail(w, "listener ID not found")
			return
		}
		httpx.Fail(w, err.Error())
		return
	}
	// editremark 的文案和 edit 不一样，照抄（对拍钉住的字面量）
	httpx.OKMsg(w, "save success")
}

func (m *Module) start(w http.ResponseWriter, r *http.Request) { m.switchTo(w, r, true) }
func (m *Module) stop(w http.ResponseWriter, r *http.Request)  { m.switchTo(w, r, false) }

func (m *Module) switchTo(w http.ResponseWriter, r *http.Request, on bool) {
	ids := parseIds(r)
	if len(ids) == 0 {
		// 实测：start/stop 缺 id 时回 "not found"
		httpx.Fail(w, "not found")
		return
	}
	l, err := m.st.Listener(ids[0])
	if err != nil {
		httpx.Fail(w, "not found")
		return
	}
	if on {
		if m.run.Running(l.Id) {
			httpx.Fail(w, "already start")
			return
		}
		if err := m.run.Start(l); err != nil {
			httpx.Fail(w, startErr(l.Id, l.ListenAddr))
			return
		}
	} else {
		if !m.run.Running(l.Id) {
			httpx.Fail(w, "already stop")
			return
		}
		m.run.Stop(l.Id)
	}
	if err := m.st.SetListenerStatus(l.Id, on); err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	if on {
		httpx.OKMsg(w, "start success")
		return
	}
	httpx.OKMsg(w, "stop success")
}

// startErr 复刻原程序的绑定失败文案。
func startErr(id int, addr string) string {
	return fmt.Sprintf("listener %d start error addr %s open failed", id, addr)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// parseIds 兼容 id 为数字或字符串。
// parseIds 第 119 轮实测：官方 listener/start|stop|del 只认精确键 `id`（单个；
// 数字 / 数字字符串 / 浮点 / bool(true→1) 都认），`Id`/`ID`/`ids` 数组/`id` 数组
// 一律当没给（start/stop 回 "not found"，del 不删但回 "delete success"）。
func parseIds(r *http.Request) []int {
	if id := httpx.BodyID(r, "id"); id != 0 {
		return []int{id}
	}
	return nil
}

// bodyIDExact 按官方 listener/edit 的口径从原始 JSON 里取 `Id`（大小写敏感）：
// number / 字符串数字 / bool 都认，其它一律当 0。
func bodyIDExact(r *http.Request) (int, bool) {
	var m map[string]any
	httpx.Body(r, &m)
	v, ok := m["Id"]
	if !ok {
		return 0, false
	}
	switch t := v.(type) {
	case float64:
		return int(t), true
	case string:
		n, err := strconv.Atoi(t)
		if err != nil {
			return 0, false
		}
		return n, true
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}
