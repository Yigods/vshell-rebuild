// Package client 客户端管理模块（列表 / 新增 / 备注 / 删除 / 依赖通道的操作）。
package client

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"

	"vshell/rebuild/internal/core"
	"vshell/rebuild/internal/httpx"
	"vshell/rebuild/internal/logx"
	"vshell/rebuild/internal/model"
	"vshell/rebuild/internal/stats"
	"vshell/rebuild/internal/store"
)

// Module 客户端管理。
type Module struct {
	st   *store.Store
	au   *httpx.Auth
	core *core.Manager
}

// New 构造模块。
func New(st *store.Store, au *httpx.Auth, cm *core.Manager) *Module {
	return &Module{st: st, au: au, core: cm}
}

// Register 注册路由（全部 POST + token 鉴权）。
func (m *Module) Register(mux *http.ServeMux) {
	g := m.au.Guard
	mux.HandleFunc("/api/client/list", g(m.list))
	mux.HandleFunc("/api/client/get", g(m.get))
	mux.HandleFunc("/api/client/add", g(m.add))
	mux.HandleFunc("/api/client/editremark", g(m.remark))
	mux.HandleFunc("/api/client/dellist", g(m.del))
	mux.HandleFunc("/api/client/delfile", g(m.delFile))
	mux.HandleFunc("/api/client/delprocess", g(m.delProcess))
}

type listReq struct {
	Page         int    `json:"page"`
	PageSize     int    `json:"pageSize"`
	Status       bool   `json:"status"`
	Mode         string `json:"mode"`
	OnlyOnline   bool   `json:"onlyOnline"`
	RemarkLike   string `json:"remark"`
	ConnectState int    `json:"connectState"`
}

// clientListResult 对应 /client/list 的 result。
type clientListResult struct {
	ClientCount       int             `json:"clientCount"`
	ClientOnlineCount int             `json:"clientOnlineCount"`
	Items             []*model.Client `json:"items"`
	Total             int             `json:"total"`
}

func (m *Module) list(w http.ResponseWriter, r *http.Request) {
	// 实测怪癖：带非空 `sort` 参数时原程序直接 HTTP 500（空 body），这里照抄。
	if s := httpx.BodyString(r, "sort"); s != "" {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	page, size := httpx.Paging(r)
	// 第 131 轮：官方每个请求都从 DB 重新读 clients 行（conf 插进来的 Id/字段立即
	// 可见）。我们进程里可能缓存了旧行，这里先重载一次，保证与外库同步。
	m.st.Reload()
	items, total, err := m.st.ClientsSearch(page, size, httpx.BodyString(r, "search"))
	if err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	// 空库时官方返回 items: []（不是 null），这里显式初始化
	if items == nil {
		items = []*model.Client{}
	}
	// 第 124/125 轮实测：`status` 恰好等于 1（Int 口径：true / 1 / "1" / 1.0 算 1，
	// **字符串 "true" 不算**、2 / -1 也不算）时官方 `items` 恒为空（total/clientCount
	// 照旧，仍受 search 影响）；`mode`/`onlyOnline`/`connectState`/`remark` 官方压根不认。
	// 网页端文件树（ui FileTree）会请求 {page:1,pageSize:9999,status:true} 并期望拿到
	// 在线客户端；官方旧 UI 的这个请求形状在其它接口探测里 status=true 会清空 items
	// （第 124/125 轮对拍怪癖）。这里只对 FileTree 的特定形状返回在线列表，其它
	// status=true 请求仍保持官方空列表行为，兼顾网页文件管理与协议兼容。
	uiTreeReq := httpx.BodyID(r, "status") == 1 && page == 1 && size == 9999
	if httpx.BodyID(r, "status") == 1 && !uiTreeReq {
		items = []*model.Client{}
	}
	// 线上 /client/list 的 result 是结构体（键顺序固定）：
	// clientCount, clientOnlineCount, items, total
	// Rate.PyZh_GL 是**每个客户端**那条令牌桶的余量：新客户端是满值
	// (RateLimit?:16384)*1024，被服务过一次请求之后就变 0 且不再回填
	// （RateLimit=0 时回填速度 0）。实测依据见 internal/stats 的注释。
	// IsConnect 现算（官方库里的 IsConnect 列恒为 0）：断线 ~1s 就变 False，
	// clientOnlineCount 同理（第 86 轮实测）。
	online := map[int]bool{}
	if m.core != nil {
		online = m.core.OnlineIDs()
	}
	for _, c := range items {
		c.IsConnect = online[c.Id]
		if m.core != nil {
			if addr, loc, ok := m.core.RuntimeInfo(c.Id); ok {
				// 官方 Addr/Location 是运行态表里的在线信息（不在 DB 行里）。
				c.Addr = addr
				c.Location = loc
			}
		}
		c.Rate.PyZh_GL = stats.RateOf(c.Id, c.RateLimit)
		// 第 131 轮实测：官方 /client/list 返回里每条 Flow.InletFlow/ExportFlow 恒为 0
		// （即便 DB 行里存着 conf 报的 11/22；FlowLimit 正常返回）。JSON 视图清零，
		// 不影响库里数据。
		c.Flow.InletFlow, c.Flow.ExportFlow = 0, 0
	}
	// clientCount 是**全量**条数（search 不影响它，实测 56 不变），total 才是过滤后的。
	all := total
	if httpx.BodyString(r, "search") != "" {
		all = m.st.CountClients()
	}
	onlineCount := 0
	for id := range online {
		if _, err := m.st.Client(id); err == nil {
			onlineCount++
		}
	}
	if uiTreeReq {
		onItems := make([]*model.Client, 0, len(items))
		for _, c := range items {
			if online[c.Id] {
				onItems = append(onItems, c)
			}
		}
		items = onItems
	}
	httpx.OK(w, clientListResult{
		ClientCount:       all,
		ClientOnlineCount: onlineCount,
		Items:             items,
		Total:             total,
	})
}

// addReq 是 /client/add 的入参：**全小写**字段名（实测大写一律落空，tp 缺失还会 500）。
type addReq struct {
	IP     string
	Port   string
	Tp     string
	Host   string
	WsAddr string
	// 第 85 轮：官方读的是 `vkey`（不是 verifykey）、`host`（非空则覆盖 ip:port
	// 当拨号目标）、`proxy`、`ebpf`；**没有读 remark**（传给它的 remark 不落库）。
	Vkey  string
	Salt  string
	Proxy string
	Ebpf  bool
}

// parseAddReq 第 121 轮实测：官方全是**精确小写键 + 原始文本**（gjson 口径）——
// `{"IP":...}`/`{"Tp":...}` 不认（Tp 缺失还会 500）；`"ip":5`→"5"、`"ip":{"a":1}`→
// `{"a": 1}`、`"port":1.9`→"1.9"（直接拼进地址，于是报 `tcp/1.9: unknown port`）、
// `"port":"1"`→"1"、`ebpf` 走 gjson 的 Bool 口径（true/"true"/1/"1"）。
func parseAddReq(r *http.Request) addReq {
	in := addReq{
		IP:     httpx.BodyStr(r, "ip"),
		Port:   httpx.BodyStr(r, "port"),
		Tp:     httpx.BodyStr(r, "tp"),
		Host:   httpx.BodyStr(r, "host"),
		WsAddr: httpx.BodyStr(r, "wsaddr"),
		Vkey:   httpx.BodyStr(r, "vkey"),
		Salt:   httpx.BodyStr(r, "salt"),
		Proxy:  httpx.BodyStr(r, "proxy"),
		Ebpf:   httpx.BodyBool(r, "ebpf"),
	}
	if in.Port == "" {
		in.Port = "0"
	}
	return in
}

// add 主动连接模式：服务端先拨号到目标，再登记客户端。
// 拨号失败时直接把 net 的错误文案回给前端（"dial tcp 1.2.3.4:5: connect: connection refused"）。
func (m *Module) add(w http.ResponseWriter, r *http.Request) {
	in := parseAddReq(r)
	if in.Tp == "" {
		// 原程序 beego 绑定失败直接 panic → 前端 500
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	target := in.dialTarget()
	// dialTCP 是 tcp 那一路的拨号（带 proxy，第 86 轮）：ebpf 的标记连接也要走它。
	dialTCP := func(tgt string) (net.Conn, error) {
		if in.Proxy != "" {
			return dialViaProxy(in.Proxy, tgt)
		}
		c, err := net.DialTimeout("tcp", tgt, 10*time.Second)
		return c, fixPortErr(err)
	}
	// 拨号（各种 tp 各一套）。拨号出错不重试，直接把 net 的文案回给前端。
	dial := func() (net.Conn, error) {
		// 第 87 轮实测：ebpf=true 时官方每次尝试都先拨一条「标记连接」再正常拨
		// （tcp 连上写 5 字节 66 32 87 88 99 就关；ws 走路径 + "/WhO9" 再过 101），
		// 中间睡 500ms。kcp 不受 ebpf 影响。
		if in.Ebpf && (in.Tp == "tcp" || in.Tp == "ws") {
			err := core.EbpfMark(in.Tp, target, dialTCP)
			var df *core.WSDialFail
			switch {
			case err == nil:
			case in.Tp == "ws" && errors.As(err, &df):
				// 官方 ws+ebpf 在**拨号阶段**失败时是空指针 panic → beego 500 空 body
				// （实测 0.00s，不重试）。
				return nil, errEbpfPanic
			default:
				// 其它（解析错、tcp 的拨号错）照官方原样回去；ws 握手阶段的错
				// EbpfMark 里已经吞掉了（官方会照常往下拨真正那条）。
				return nil, err
			}
			time.Sleep(500 * time.Millisecond)
		}
		switch in.Tp {
		case "kcp":
			// kcp 走 UDP：salsa20(pad(salt)) + FEC(10,3) 拨号（第 79 轮实测），拨号方先说协议。
			return m.core.KCPDial(target, in.Salt)
		case "ws":
			// 第 84 轮实测：原程序把拨号地址丢进 url.Parse（不是拿 wsaddr）；正常
			// host:port 必然解析失败：
			//   parse "127.0.0.1:1": first path segment in URL cannot contain colon
			// 第 87 轮：解析通过就真的要过 WebSocket 握手（见 core.DialWS）。
			return core.DialWS(target, 10*time.Second)
		case "tcp":
			// 第 86 轮实测：proxy 只对 tcp 生效（ws / kcp 忽略它）。
			return dialTCP(target)
		}
		return nil, nil
	}
	if in.Tp != "kcp" && in.Tp != "ws" && in.Tp != "tcp" {
		// 原程序只认 tcp / kcp / ws 三个分支，其它（wss/dns/oss/乱填）走不到 case
		// → 空指针 panic → beego 回 500 空 body（实测）。
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	// 第 84 轮实测：官方拨号后**先发一帧会话密钥**再读（见 core.dialConf），
	// 所以这里不再先读一次对端的首字节；每次尝试的读超时 10s 由 dialConf
	// 兜着，对端沉默/半途关连接时会重试（官方：1 次 EOF + 2 次 10s 超时 =
	// 21.7s 后回最后的 i/o timeout；一直沉默则是 3×10s ≈ 30.5s）。
	// 通道就绪后落库。客户端会**反向连回来**做 conf 握手：它把服务端当成监听器，
	// 先报自己的信息、再收服务端下发的 VerifyKey（= 发起方填的 verifykey，
	// 没填就用随机串）。这一步不做的话客户端 1.5 秒后放弃重连。
	// Addr 不填（官方 add 落的行 Addr 是空串，第 85 轮实测）
	c := model.Client{Tp: in.Tp, Status: true, NowConn: 0}
	var got *model.Client
	var gotRateObj bool
	var err error
	// 第 86 轮：官方 3 次尝试、**第一次失败后停 500ms**、后两次连着来
	// （实测：拒连 0.51s、EOF 0.51s、1s 后半关 21.7s、一直沉默 30.5s ——
	//  10 + 0.5 + 10 + 10 = 30.5 ✓）。原来拨号错误直接 break（0.00s）、
	//  成功路径不睡 → 30.0 / 21.0。
	for attempt := 0; attempt < 3; attempt++ {
		var conn net.Conn
		conn, err = dial()
		if err == nil {
			if m.core != nil {
				// 第 85 轮：客户端密钥是 md5hex(请求里的 vkey)，用它做校验。
				got, gotRateObj, err = m.core.DialConf(conn, in.Salt, in.Vkey)
			} else {
				got, gotRateObj, err = nil, false, nil
			}
			_ = conn.Close()
		}
		if err == nil {
			break
		}
		if errors.Is(err, errEbpfPanic) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if attempt == 0 {
			time.Sleep(500 * time.Millisecond)
		}
	}
	if err != nil {
		if m.core != nil {
			logx.Debugf("client/add %s 拨号握手失败: %v", in.Tp, err)
		}
		// 第 84 轮：官方握手失败就回错误、不落库（原来被吞掉照样 add success）。
		// kcp 那条路的等待超时文案就是纯 "timeout"。
		if in.Tp == "kcp" {
			httpx.Fail(w, "timeout")
		} else {
			httpx.Fail(w, err.Error())
		}
		return
	}
	if got == nil {
		// 对端没发 conf → 官方不落库（第 85 轮实测），直接回成功。
		httpx.OKMsg(w, "add success")
		return
	}
	if got != nil {
		// 第 131 轮实测（fake 对端 conf 带全套字段 + 直读官方 DB）：/client/add 的
		// DoFullSave 路径把 conf 里的**全部**字段（含 Id/Remark/MaxConn/NowConn/
		// RateLimit/PingCheckTime/Flow* 和 NoStore/NoDisplay 开关原值）照抄落库，
		// 不同于普通接入 onConf 的 insert（那俩开关恒 0）。Id 非 0 时直接当主键。
		for _, f := range []struct {
			dst *string
			src string
		}{
			{&c.HostName, got.HostName}, {&c.UserName, got.UserName},
			{&c.OsName, got.OsName}, {&c.LocalIP, got.LocalIP},
			{&c.ProcessName, got.ProcessName},
		} {
			if f.src != "" {
				*f.dst = f.src
			}
		}
		if got.Tp != "" {
			c.Tp = got.Tp
		}
		if got.Addr != "" {
			c.Addr = got.Addr
		}
		if got.VerifyKey != "" {
			c.VerifyKey = got.VerifyKey
		}
		if got.Id > 0 {
			c.Id = got.Id
		}
		c.Remark = got.Remark
		c.Location = got.Location
		c.PingCheckTime = got.PingCheckTime
		c.RateLimit = got.RateLimit
		c.FlowLimit = got.FlowLimit
		c.InletFlow = got.InletFlow
		c.ExportFlow = got.ExportFlow
		// 第 131 轮实测：NoStore/NoDisplay 两个开关拒收（client/add 的 DoFullSave
		// 路径也不落库，API 永远 false）。
		c.NoStore = false
		c.Display = false
		c.MaxConn = got.MaxConn
		c.NowConn = got.NowConn
		c.IsConnect = got.IsConnect
	}
	if err := m.st.AddClient(&c); err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	// 第 85 轮：官方 add 之后**继续拨这个客户端**去要 main/chan 连接，拿到 chan
	// 才回 add success（实测 4.8~7.0s）。起了循环再等 chan 挂上。
	if m.core != nil {
		// 第 131 轮实测（rate_probe）：官方 client/add 成功后新客户端在 rateWindow
		// 内是满值（所以之前这里 RateReserve 一律置 0 是错的）；conf 里带 Rate
		// 对象时才是上线即空。统一用 RateSeenWithRate 记窗口/空桶。
		stats.RateSeenWithRate(c.Id, gotRateObj, c.RateLimit)
		m.core.StartReverse(core.ReverseConfig{Id: c.Id, Key: c.VerifyKey, Vkey: in.Vkey, Target: target, Salt: in.Salt, Tp: in.Tp, Ebpf: in.Ebpf})
		m.core.WaitChan(c.Id, 6*time.Second)
	}
	httpx.OKMsg(w, "add success")
}

// errEbpfPanic 是「ws+ebpf 拨号失败」——官方在这条路上 panic，回 500 空 body。
var errEbpfPanic = errors.New("ebpf panic")

// dialViaProxy 走代理拨号（/api/client/add 的 proxy 字段，第 86 轮实测）：
//
//	proxy 先当 URL 解析（"1.2.3.4:5" → parse ...: first path segment ...）
//	socks5:// → golang.org/x/net/proxy 的 SOCKS5（有用户信息就带用户名密码认证）
//	其它 scheme → HTTP CONNECT：报文就是 Go 那套
//	  `CONNECT target HTTP/1.1 / Host / User-Agent: Go-http-client/1.1 / Authorization: Basic …`
//	  （没填用户信息也发 "Basic Og==" = base64(":")），非 200 的文案是
//	  "Proxy error <Status>"（如 "Proxy error 407 Proxy Authentication Required"）。
func dialViaProxy(proxyRaw, target string) (net.Conn, error) {
	u, err := url.Parse(proxyRaw)
	if err != nil {
		return nil, err
	}
	if u.Scheme == "socks5" {
		var auth *proxy.Auth
		if u.User != nil {
			pw, _ := u.User.Password()
			auth = &proxy.Auth{User: u.User.Username(), Password: pw}
		}
		d, err := proxy.SOCKS5("tcp", u.Host, auth, proxy.Direct)
		if err != nil {
			return nil, err
		}
		return d.Dial("tcp", target)
	}
	conn, err := net.DialTimeout("tcp", u.Host, 10*time.Second)
	if err != nil {
		return nil, err
	}
	user, pw := "", ""
	if u.User != nil {
		user = u.User.Username()
		pw, _ = u.User.Password()
	}
	hdr := make(http.Header)
	hdr.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+pw)))
	req := &http.Request{Method: "CONNECT", URL: &url.URL{Opaque: target}, Host: target, Header: hdr}
	if err := req.Write(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, errors.New("Proxy error " + resp.Status)
	}
	if br.Buffered() > 0 {
		return &bufConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

// bufConn 把 CONNECT 之后还不知道有没有被 bufio 读进来的那几字节接回去。
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// hostPort 拼出 ip:port（tcp / kcp / ws 的 url.Parse 都用它）。
// 第 121 轮实测：官方是**直接字符串拼接** ip+":"+port（不用 net.JoinHostPort 加方括号）
// ——`"ip":{"a": 1},"port":1` 于是报 `dial tcp: address {"a": 1}:1: too many colons in address`。
func (in addReq) hostPort() string {
	port := in.Port
	if port == "" {
		port = "0"
	}
	return in.IP + ":" + port
}

// fixPortErr 抹平 Go 版本差异：官方那份二进制（老 Go）对「端口不是数字」报
// `dial tcp: address tcp/1.9: unknown port`，本工具链（go1.26）报的是 `lookup tcp/…`。
func fixPortErr(err error) error {
	if err == nil {
		return nil
	}
	s := err.Error()
	if strings.Contains(s, "lookup tcp/") && strings.HasSuffix(s, ": unknown port") {
		return errors.New(strings.Replace(s, "lookup tcp/", "address tcp/", 1))
	}
	return err
}

// dialTarget 拼出拨号地址：请求里给了 host 就用 host（第 85 轮实测：官方拿
// host 覆盖 ip:port 当拨号目标），否则 ip:port。ws 分支拿它去 url.Parse
// （wsaddr 没用上，见 add）。
func (in addReq) dialTarget() string {
	if in.Host != "" {
		return in.Host
	}
	return in.hostPort()
}

// get 对应 /client/get：单个客户端详情；找不到时原程序回 "未找到客户端"。
func (m *Module) get(w http.ResponseWriter, r *http.Request) {
	m.st.Reload()
	// 第 120 轮实测：官方按精确键 `id` 取（`{"Id":2}` / `{"ID":2}` 都不认 → 未找到客户端），
	// 值走 gjson 的 Int 口径（`"2"` / `2.0` / `true` 都当数字）。
	c, err := m.st.Client(httpx.BodyID(r, "id"))
	if err != nil {
		httpx.Fail(w, "未找到客户端")
		return
	}
	if m.core != nil {
		if addr, loc, ok := m.core.RuntimeInfo(c.Id); ok {
			c.Addr = addr
			c.Location = loc
		}
	}
	c.Flow.InletFlow, c.Flow.ExportFlow = 0, 0
	httpx.OK(w, c)
}

func (m *Module) remark(w http.ResponseWriter, r *http.Request) {
	// 第 120 轮实测：精确键 `id` / `remark`；remark 也是原始文本口径
	// （`5`→"5"、`true`→"true"、`{}`→"{}"、`null`→""）。
	if err := m.st.SetClientRemark(httpx.BodyID(r, "id"), httpx.BodyStr(r, "remark")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.Fail(w, "client ID not found")
			return
		}
		httpx.Fail(w, err.Error())
		return
	}
	// 第 117 轮实测：client/editremark 成功文案是 "save success"（不是 modified success）
	httpx.OKMsg(w, "save success")
}

// ctrlReq 构造控制类远端请求（/client/delfile、delprocess、dellist 用）。
// 抓包实录（第 132 轮）：字段顺序/默认值与 /file/* 信封完全一致，只有 Req.Type
// 是 "DSELF" 或 "EXIT"：
//
//	{"ConnType":"v","Host":"v","LocalProxy":false,"RemoteAddr":"v",
//	 "Req":{"Pass":"v","Type":"DSELF","File":null,"Z1":"","Z2":"","Z3":"","Z4":"","Z5":""},
//	 "Option":{"Timeout":5000000000}}
type ctrlReq struct {
	ConnType   string `json:"ConnType"`
	Host       string `json:"Host"`
	LocalProxy bool   `json:"LocalProxy"`
	RemoteAddr string `json:"RemoteAddr"`
	Req        struct {
		Pass string `json:"Pass"`
		Type string `json:"Type"`
		File any    `json:"File"`
		Z1   string `json:"Z1"`
		Z2   string `json:"Z2"`
		Z3   string `json:"Z3"`
		Z4   string `json:"Z4"`
		Z5   string `json:"Z5"`
	} `json:"Req"`
	Option struct {
		Timeout int64 `json:"Timeout"`
	} `json:"Option"`
}

func ctrlEnvelope(typ string) []byte {
	var f ctrlReq
	f.ConnType, f.Host, f.RemoteAddr = "v", "v", "v"
	f.Req.Pass, f.Req.Type = "v", typ
	f.Option.Timeout = 5e9
	b, _ := json.Marshal(f)
	return b
}

// ctrl 发一条控制请求：客户端在线走 chan，失败/离线忽略；返回值仅 delfile 用。
func (m *Module) ctrl(id int, typ string) ([]byte, error) {
	if m.core == nil || id == 0 {
		return nil, errors.New("connection error")
	}
	return m.core.Request(id, ctrlEnvelope(typ), nil)
}

// del 第 132 轮实测：/api/client/dellist 对每个 id 先删库（无此 id 也不报错），
// 然后若客户端在线，依次发 DSELF、EXIT 两个远端请求（都忽略响应/错误；
// 客户端不回时和官方一样一直等到连接断），最后停反向拨号并关掉 chan。
// 在线回 ERROR:// 也照发 EXIT、照回 delete success。
func (m *Module) del(w http.ResponseWriter, r *http.Request) {
	// 第 119 轮实测：/api/client/dellist 认精确键 `id`，可以是单值或数组
	// （数字/数字字符串；bool/对象忽略），不认 `ids`/`Ids`。
	ids := httpx.BodyIDs(r, "id")
	for _, id := range ids {
		if err := m.st.DeleteClients([]int{id}); err != nil {
			httpx.Fail(w, err.Error())
			return
		}
		if m.core != nil && id != 0 {
			_, _ = m.ctrl(id, "DSELF")
			_, _ = m.ctrl(id, "EXIT")
			m.core.StopReverse(id)
			m.core.CloseChans(id)
		}
	}
	httpx.OKMsg(w, "delete success")
}

// delFile 第 132 轮实测：/api/client/delfile 不删库，只给在线客户端发 DSELF：
//   - 库里有此 id 但不在线（或没有 chan）→ "connection error"
//   - 库里没有此 id → "client id not found"
//   - 客户端回正文以 "ERROR://" 开头 → Fail(去掉前缀后的原文)
//   - 其余情况（含回空、连接中途断开）→ "delete success"
func (m *Module) delFile(w http.ResponseWriter, r *http.Request) {
	id := httpx.BodyID(r, "id")
	if _, err := m.st.Client(id); err != nil {
		httpx.Fail(w, "client id not found")
		return
	}
	out, err := m.ctrl(id, "DSELF")
	if err != nil {
		httpx.Fail(w, "connection error")
		return
	}
	if p, ok := strings.CutPrefix(string(out), "ERROR://"); ok {
		httpx.Fail(w, p)
		return
	}
	httpx.OKMsg(w, "delete success")
}

// delProcess 第 120/132 轮实测：/api/client/delprocess 按精确键 `id` 先删库
// （文案恒 delete success），在线时再发一条 EXIT 远端请求（响应/错误忽略），
// 最后停反向拨号并关掉 chan。
func (m *Module) delProcess(w http.ResponseWriter, r *http.Request) {
	if id := httpx.BodyID(r, "id"); id != 0 {
		_ = m.st.DeleteClients([]int{id})
		if m.core != nil {
			_, _ = m.ctrl(id, "EXIT")
			m.core.StopReverse(id)
			m.core.CloseChans(id)
		}
	}
	httpx.OKMsg(w, "delete success")
}
