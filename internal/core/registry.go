package core

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"time"

	kcp "github.com/xtaci/kcp-go/v5"

	"vshell/rebuild/internal/logx"
	"vshell/rebuild/internal/model"
	"vshell/rebuild/internal/stats"
)

// Repo 是登记在线客户端需要的存储能力（由 internal/store 实现）。
type Repo interface {
	Client(id int) (*model.Client, error)
	ClientByVerifyKey(key string) (*model.Client, error)
	ClientByConnKey(key string) (*model.Client, error)
	ClientByHostName(host string) (*model.Client, error)
	AddClient(c *model.Client) error
	UpdateClientOnline(c *model.Client) error
	SetClientOnline(id int, on bool) error
}

// SetRepo 注入存储（main 里装配）。
func (s *Server) SetRepo(r Repo) { s.repo = r }

// randKey 生成 n 位大小写字母+数字的随机串（VerifyKey 的形状：16 位）。
func randKey(n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, n)
	_, _ = randRead(b)
	out := make([]byte, n)
	for i := range out {
		out[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(out)
}

// onConf 处理客户端自报信息：按 VerifyKey 覆盖已有行，没有就新建一行。
// 返回登记后的 Id。
func (s *Server) onConf(sess *session, in *model.Client) (int, error) {
	if s.repo == nil {
		return 0, nil
	}
	// Tp 是"客户端自报的传输方式"，官方**原样落库**：真客户端报 tcp/ws/kcp/dns/oss，
	// 而我们自己的 fakeclient 这种不报的，官方那一行就是空串。服务端不补默认值。
	// Addr/Location 也原样落库（官方 DB 行就是客户端自报值：真客户端/fakeclient
	// 都报空串；第 131 轮实测 conf 里带 Location/Addr 时 DB 存的就是报的值）。
	// /client/list、/client/get 看到的 Addr/Location 来自进程内运行态表
	// （rtAddr/rtLoc），由 main/chan 连接握手时的归属地查询写入，服务重启即清空。
	// IsConnect 列官方恒为 0（在线状态现算）。
	repIP := remoteIPOf(sess.c.RemoteAddr())
	// 第 131 轮实测（fake 对端 conf 带全套字段 + /client/list + 直读 DB 对照官方 8083）：
	// 新行 insert 照抄 conf 里**所有**对应字段（Remark/MaxConn/NowConn/RateLimit/
	// PingCheckTime/InletFlow/ExportFlow/FlowLimit/Id 都入库，Id 非 0 直接拿来当主键），
	// 但 **NoStore/NoDisplay 两个开关落库恒为 0**（只进内存对象，之后也不持久化）；
	// Status 无论 conf 报什么都写 1；IsConnect 列写 0（在线状态现算）。
	// 注意：Flow 的 InletFlow/ExportFlow 在入库时是原值（如 11/22），但 /client/list
	// 返回里这两个字段被清零（官方结构体扫描/序列化怪癖；FlowLimit 正常返回），
	// 见 module/client cliente 的 list/onlineFill 处理（readers 用 flowOut）。
	// 第 131 轮实测：Id/IsConnect 都照抄 conf JSON（id555 行 Id=555；IsConnect=true
	// 落库 1），Status 强制 true；NoStore/NoDisplay 拒收。
	in.Status = true
	in.NoStore = false
	in.Display = false

	if in.VerifyKey != "" {
		if old, err := s.repo.ClientByVerifyKey(in.VerifyKey); err == nil && old != nil {
			old.IsConnect = false
			old.LocalIP = in.LocalIP
			old.UserName = in.UserName
			old.HostName = in.HostName
			old.OsName = in.OsName
			old.ProcessName = in.ProcessName
			old.Tp = in.Tp
			old.Location = in.Location
			old.Addr = in.Addr
			old.Status = true
			if err := s.repo.UpdateClientOnline(old); err != nil {
				return 0, err
			}
			s.mark(old.VerifyKey, old.Id, true)
			s.setDial(old.VerifyKey, repIP, sess.ln)
			s.repointIP(repIP, old.Id)
			if md5hex(old.VerifyKey) == sess.clientKey {
				// 第 132 轮实测：conf 这条连接本身的密钥如果就是 md5(VerifyKey)，
				// 官方在登记时也写运行态 Addr/Location（fakeclient 报
				// VerifyKey=监听器 Vkey 且 Vkey≥4 字符时常见；为空/自定义不匹配
				// 则保持空串）。与 attach 的直接命中口径一致。
				s.mu.Lock()
				s.rtAddr[old.Id] = sess.remoteIP
				if sess.geoLoc != "" {
					s.rtLoc[old.Id] = sess.geoLoc
				}
				s.mu.Unlock()
			}
			// 第 131 轮实测：已存在行再 conf 时**只更新** LocalIP/UserName/HostName/
			// OsName/ProcessName/Tp/Location/Addr（+Status=true），库里用户维护的
			// Remark/RateLimit/MaxConn/NowConn/Flow*/NoStore/NoDisplay/VerifyKey 全保留。
			stats.RateConnect(old.Id)
			return old.Id, nil
		}
	}
	if in.VerifyKey == "" {
		in.VerifyKey = randKey(16)
	}
	if err := s.repo.AddClient(in); err != nil {
		return 0, err
	}
	s.mark(in.VerifyKey, in.Id, true)
	s.setDial(in.VerifyKey, repIP, sess.ln)
	s.repointIP(repIP, in.Id)
	if md5hex(in.VerifyKey) == sess.clientKey {
		s.mu.Lock()
		s.rtAddr[in.Id] = sess.remoteIP
		if sess.geoLoc != "" {
			s.rtLoc[in.Id] = sess.geoLoc
		}
		s.mu.Unlock()
	}
	stats.RateConnect(in.Id)
	return in.Id, nil
}

// offlineGrace 是最后一个连接断掉后等多久才判定离线。客户端会周期性重连，
// 留这个宽限能避免列表在"在线/离线"之间闪。
const offlineGrace = 90 * time.Second

// dialAddr 由客户端 IP 和监听器端口拼出远端请求要连的地址。
func dialAddr(ip, listenAddr string) string {
	_, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return ""
	}
	return net.JoinHostPort(ip, port)
}

// roleTTL 是一条拿到 role 的连接最多留多久（VSDIE 毫秒可覆盖）。
//
// 实测（第 57 轮，55s 每 2s 采样 /proc/net/tcp 的并发连接）：官方那边客户端
// **一条连接活 55 秒以上**（整段采样只见过 1 个端口），60s soak 1098 笔零失败。
// 我们原来 5s 就关 → 客户端重连不上时有 5.1s 的断档（第 57 轮日志实录），
// 断档期间的请求全失败。所以 TTL 放到 300s（自然死亡靠读超时/EOF 检测）。
func (s *Server) roleTTL(role string) time.Duration {
	// main/conf 的 TTL：5s 时客户端"旧连接关了才发新连接"，实测 20s 里并发连接
	// 会周期性地掉到 0（2→0→2→0），掉 0 的那几秒所有请求都报 `没有可用 chan`
	// （第 55 轮 soak：1110 笔里失败 74 笔）。放到 30s 后并发连接恒为 2，
	// 与官方实测的"恒定 2 条、0 失败"一致（363 笔里只剩 2 笔偶发）。
	// main 连接收到 role 后客户端不再发任何业务帧（只靠 TCP 保活），
	// 原来 300s 读超时会把正常在线客户端每 5 分钟踢掉一次、断档 5~6 秒；
	// 官方不会这么快踢。这里放到 1 小时，真正断线靠 TCP EOF/keepalive 检测。
	env, def := "VSDIE", 3600*time.Second
	if role == roleChan {
		// 第 107 轮：chan 的读超时必须**大于 mux ping 超时**（10s × 61 = 610s）。
		// 实测官方 chan 连接活了整整 610s（61 帧 00 一直发到 12:04:06，12:04:16
		// 打 "mux: ping time out, checktime 61 threshold 60" 才关），中间没有 300s
		// 读超时；我们原来默认 300s，会把 chan 提前掐掉 → 永远等不到那条日志。
		env, def = "VSDIEC", 700*time.Second
	}
	if v := os.Getenv(env); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n > 0 {
			return time.Duration(n) * time.Millisecond
		}
	}
	return def
}

// keyByHost 同一台机器再来 conf 时复用它已有的 VerifyKey（见 ClientByHostName）。
func (s *Server) keyByHost(host string) string {
	c, err := s.repo.ClientByHostName(host)
	if err != nil || c == nil {
		return ""
	}
	return c.VerifyKey
}

// keyByConn 用握手里的客户端密钥（md5(VerifyKey)）反查它已经拿到的 VerifyKey。
func (s *Server) keyByConn(connKey string) string { return s.keyByConn2(connKey, "") }

// keyByConn2 多一个"本条连接所属监听器的 Vkey"：客户端第一次连的时候用的是
// 载荷里自带的 Vkey（md5 正好等于它的客户端密钥），这种情况直接把监听器那个
// Vkey 回给它，客户端就不需要"换 key"，直接进入已登记态。
func (s *Server) keyByConn2(connKey, lnKey string) string {
	if connKey == "" {
		return ""
	}
	if os.Getenv("VSEchoVkey") == "1" && lnKey != "" && md5hex(lnKey) == connKey {
		return lnKey
	}
	c, err := s.repo.ClientByConnKey(connKey)
	if err != nil || c == nil {
		return ""
	}
	return c.VerifyKey
}

// resolve 用客户端密钥（md5(VerifyKey)）认出这是哪个客户端。
//
// 客户端登记过一次以后就不带 VerifyKey 了，而是把 md5(VerifyKey) 当连接密钥
// 发过来，服务端据此认人并把它标成在线。
func (s *Server) resolve(sess *session, key string, ln *model.Listener) {
	if s.repo == nil || len(key) != 32 || !isHex(key) {
		return
	}
	c, err := s.repo.ClientByConnKey(key)
	if err != nil || c == nil {
		return
	}
	s.mu.Lock()
	sess.clientID = c.Id
	sess.directResolved = true
	s.noteOnline(c.Id)
	s.mu.Unlock()
	// 命中说明这条连接的密钥是 md5(VerifyKey)——也就是客户端**采纳**了服务端下发的
	// VerifyKey（conf 那条用的是 md5(监听器 Vkey)，走不到这里）。排查"客户端不开
	// chan"时就看这条日志有没有出现。
	logx.Debugf("连接密钥命中 md5(VerifyKey) → 客户端 %d（role 待定）", c.Id)
	s.mu.Lock()
	if c.Addr != "" {
		s.ipOwner[c.Addr] = c.Id
	}
	if sess.remoteIP != "" {
		// main/chan 的后续连接只按对端 IP 归属；原来这里只记 c.Addr（客户端
		// 首次连线的 LocalIP，常为空）导致 chan attach 时找不到 owner，只能
		// 等下一次请求轮询才靠 sessionsFor 兜底，挂起的请求会白等到超时。
		s.ipOwner[sess.remoteIP] = c.Id
		s.clientIP[c.Id] = sess.remoteIP
	}
	s.mu.Unlock()
	s.mark(c.VerifyKey, c.Id, true)
	s.setDial(c.VerifyKey, c.Addr, ln)
}

// attach 把 main/chan 连接挂到对应的客户端上。
//
// 认人靠连接密钥；认不出来就退回"同一个对端 IP 最近登记的那个客户端"。
func (s *Server) attach(sess *session) {
	s.mu.Lock()
	id := sess.clientID
	direct := sess.directResolved // 只用 md5(VerifyKey) 直接命中的，repointIP/IP 兜底不算
	if id == 0 {
		id = s.ipOwner[sess.remoteIP]
	}
	if id == 0 {
		s.mu.Unlock()
		return
	}
	sess.clientID = id
	s.sess[id] = append(s.sess[id], sess)
	s.noteOnline(id)
	if s.gone != nil {
		if t := s.gone[id]; !t.IsZero() {
			logx.Debugf("客户端 %d 断档 %v 后连回来", id, time.Since(t).Round(time.Millisecond))
		}
		delete(s.gone, id)
	}
	s.clientIP[id] = sess.remoteIP
	role := sess.roleNow()
	if direct && (role == roleMain || role == roleChan) {
		// 运行态在线信息：官方在 main/chan 连接**握手密钥直接认出客户端**时把
		// 对端 IP 与该次握手的归属地写进在线表（第 131 轮实测：fakeclient 用
		// 非 listener-vkey 的 VerifyKey 时，后续连接密钥 md5(o.vkey) 认不出人，
		// 只能靠 IP 兜底挂上 IsConnect=true，但 /client/list 的 Addr/Location
		// 保持空串——IP 兜底不写运行态地址）；conf 那条只登记、不改这两项。
		s.rtAddr[id] = sess.remoteIP
		if sess.geoLoc != "" {
			s.rtLoc[id] = sess.geoLoc
		}
	}
	s.mu.Unlock()
	if role == roleChan {
		s.notifyChan()
	}
}

// RuntimeInfo 取客户端运行态表里的 (Addr, Location)（/client/list、/client/get
// 用；没有记录时返回 false）。
func (s *Server) RuntimeInfo(id int) (addr, loc string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	addr, aok := s.rtAddr[id]
	loc, lok := s.rtLoc[id]
	if !aok && !lok {
		return "", "", false
	}
	return addr, loc, true
}

// SetRuntimeInfoForTest 只给单测用：预置运行态表。
func (s *Server) SetRuntimeInfoForTest(id int, addr, loc string) {
	s.mu.Lock()
	s.rtAddr[id] = addr
	s.rtLoc[id] = loc
	s.mu.Unlock()
}

// notifyChan 唤醒等 chan 的请求（非阻塞：只保留一个待处理信号）。
func (s *Server) notifyChan() {
	select {
	case s.chanReady <- struct{}{}:
	default:
	}
}

// isHex 判断是不是全小写十六进制。
func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// sessionsFor 取某个客户端的连接。
//
// **真客户端只有 conf 那条连接带 md5hex(Vkey)，main/chan 用的是每连接一个随机
// 密钥**，所以 main/chan 在接入时根本认不出是谁的，只能按"同一个对端 IP"归属。
// 原来只在 `sess[id]` 为空时才走 IP 兜底——conf 一登记，`sess[id]` 就非空，
// 于是 main/chan 永远归不到人，`channels()` 恒空 → 每个远端请求都等满 20s 报
// "connection error"（实测 VSPING 顺序怎么调都救不回来）。现在把"按 IP 匹配到
// 的、还没归属的连接"和 `sess[id]` **合并**返回。
func (s *Server) sessionsFor(id int) []*session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*session, 0, len(s.sess[id])+4)
	seen := make(map[*session]bool, len(s.sess[id]))
	for _, ss := range s.sess[id] {
		out = append(out, ss)
		seen[ss] = true
	}
	ip := s.clientIP[id]
	if ip == "" {
		return out
	}
	for _, ss := range s.all {
		// 同 IP 下只认领"还没归属"的连接，免得把别的客户端的连接抢过来
		if ss.remoteIP == ip && !seen[ss] && (ss.clientID == 0 || ss.clientID == id) {
			out = append(out, ss)
		}
	}
	return out
}

// channels 只取 chan 连接（请求只走 chan），新的优先。
func (s *Server) channels(id int) []*session {
	var out []*session
	list := s.sessionsFor(id)
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].roleNow() == roleChan {
			out = append(out, list[i])
		}
	}
	return out
}

// candidates 取该客户端可用的通道连接：chan 优先（main 连接客户端不接请求），
// 各自新的优先。
func (s *Server) candidates(id int) []*session {
	var chans, mains []*session
	list := s.sessionsFor(id)
	for i := len(list) - 1; i >= 0; i-- {
		switch list[i].roleNow() {
		case roleChan:
			chans = append(chans, list[i])
		case roleMain:
			mains = append(mains, list[i])
		}
	}
	return append(chans, mains...)
}

// lastSession 取该客户端最近的一条可用连接。
//
// main/chan 连接不带 VerifyKey，靠"同一个对端 IP"归属；连接可能在登记之前就
// 建好了，所以这里每次按 IP 现扫，而不依赖接入时的挂载。
func (s *Server) lastSession(id int) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 请求走 chan 连接（main 连接客户端不接请求），没有 chan 才退回 main。
	for i := len(s.sess[id]) - 1; i >= 0; i-- {
		if s.sess[id][i].roleNow() == roleChan {
			return s.sess[id][i]
		}
	}
	for i := len(s.sess[id]) - 1; i >= 0; i-- {
		if s.sess[id][i].roleNow() == roleMain {
			return s.sess[id][i]
		}
	}
	ip := ""
	for _, p := range s.peers {
		if p.id == id {
			ip = p.ip
			break
		}
	}
	if ip == "" {
		logx.Debugf("lastSession: 客户端 %d 没有记录 IP", id)
		return nil
	}
	for i := len(s.all) - 1; i >= 0; i-- {
		ss := s.all[i]
		if ss.remoteIP == ip && (ss.roleNow() == roleChan || ss.roleNow() == roleMain) {
			return ss
		}
	}
	roles := ""
	for _, ss := range s.all {
		roles += ss.remoteIP + "/" + ss.roleNow() + " "
	}
	logx.Debugf("lastSession: 客户端 %d (ip %s) 有 %d 条连接但都不合适: %s", id, ip, len(s.all), roles)
	return nil
}

// dropSession 连接断掉时从登记里摘掉。
// CloseChans 关闭某客户端当前的 chan 连接（/client/dellist、delprocess 收尾用）。
// 官方实测：删除在线客户端后，服务端会关掉它正在用的 chan，main 留给客户端
// 自己（收到 EXIT 后）退出；这里只按官方观察关 chan，不动 main/conf。
func (s *Server) CloseChans(id int) {
	for _, ss := range s.channels(id) {
		ss.close()
	}
}

func (s *Server) dropSession(sess *session) {
	if sess.clientID == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.sess[sess.clientID]
	for i, x := range list {
		if x == sess {
			s.sess[sess.clientID] = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(s.sess[sess.clientID]) == 0 && s.gone != nil {
		s.gone[sess.clientID] = time.Now()
		logx.Debugf("客户端 %d 连接断光", sess.clientID)
	}
}

// repointIP 把同一对端 IP 的连接统一改挂到 id 上。
//
// 客户端可能在登记之前就用旧 VerifyKey 建好 main/chan 连接（这时会先被
// resolve 认成旧的那一行），登记完成后以新行为准。
func (s *Server) repointIP(ip string, id int) {
	if ip == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ipOwner[ip] = id
	s.clientIP[id] = ip
	for _, ss := range s.all {
		// 第 87 轮修正：只改「还没认出是谁」的连接（clientID == 0）。原来不管
		// 认没认出都改挂 —— 本机/NAT 后所有客户端同一个 IP 时会互相抢连接；
		// 而且改挂时不从旧 id 的列表里摘，s.sess 里越攒越多，OnlineIDs 就把
		// 已经断掉的客户端永远算在线（smoke 里 4 个客户端一直不掉线）。
		if ss.remoteIP != ip || ss.clientID != 0 {
			continue
		}
		ss.clientID = id
		s.noteOnline(id)
		if ss.roleNow() == roleChan || ss.roleNow() == roleMain {
			s.sess[id] = append(s.sess[id], ss)
			if s.gone != nil {
				delete(s.gone, id)
			}
		}
	}
}

func (s *Server) mark(key string, id int, online bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !online {
		delete(s.peers, key)
		return
	}
	p := s.peers[key]
	if p == nil {
		p = &peer{id: id, key: key}
		s.peers[key] = p
	}
	p.id = id
	p.conns++
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
}

// newDialSession 给"服务端主动拨号"的连接建会话（/client/add 与第 85 轮的反向
// 拨号循环共用）。kcp 是「虚连接」：不做 AEAD，握手也换了一套（README 第 79 轮）。
func (s *Server) newDialSession(c net.Conn, salt string) (*session, error) {
	isKCP := false
	if _, ok := c.(*kcp.UDPSession); ok {
		isKCP = true
	}
	var cd *codec
	if isKCP {
		cd = newPlainCodec()
	} else {
		var err error
		if cd, err = newCodec(salt); err != nil {
			return nil, err
		}
	}
	ss := &session{srv: s, c: c, r: newBufReader(c), cd: cd, done: make(chan struct{}), born: time.Now(), isKCP: isKCP}
	ss.fr = &frameReader{cd: cd, r: ss.r}
	ss.remoteIP = remoteIPOf(c.RemoteAddr())
	return ss, nil
}

// dialSucsDelay 是拨号侧 sucs 之前的停顿。
//
// 第 85 轮代理抓包实测（真 listen 客户端 ← 服务端拨号）：客户端报完密钥到服务端
// 发 sucs 之间是 1.04 / 1.14 / 1.16 秒。接入侧（客户端拨服务端）只有 100ms，两边
// 不一样。VSDIALSUCS(ms) 可覆盖。
func dialSucsDelay() time.Duration {
	if v := os.Getenv("VSDIALSUCS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return time.Duration(n) * time.Millisecond
		}
	}
	return 1000 * time.Millisecond
}

// dialHandshake 是"服务端主动拨号"一侧的握手（第 84 轮实测的官方时序）：
//
//	S>C 会话密钥 → C>S 版本帧×3 → S>C 会话密钥 → C>S 客户端密钥 → S>C sucs
//
// vkey 非空时校验客户端密钥 == md5hex(vkey)（conf 连接才这样报），对不上就回一帧
// "vkey" 然后失败（第 85 轮实测）。调用方负责设读超时。
func (s *Server) dialHandshake(ss *session, vkey string) error {
	key := md5hex(vkey)
	if ss.isKCP {
		// kcp 反向虚连接握手（第 85 轮实测，真 listen 客户端 + salsa20 拨号）：
		//   S>C 32B 会话密钥 → C>S ShortLen("4.9.3")×3 → S>C 32B 会话密钥
		//   → C>S 32B 客户端密钥（裸写）→ S>C "sucs"
		if err := ss.send([]byte(s.sessKey)); err != nil {
			return err
		}
		ver := 0
		for ver < 3 {
			b, err := ss.fr.readShortLen()
			if err != nil {
				return err
			}
			if string(b) == ProtoVersion {
				ver++
				continue
			}
			if len(b) >= 32 {
				ss.clientKey = string(b)
				break
			}
		}
		if err := ss.send([]byte(s.sessKey)); err != nil {
			return err
		}
		if ss.clientKey == "" {
			kb := make([]byte, 32)
			if _, err := io.ReadFull(ss.r, kb); err != nil {
				return err
			}
			ss.clientKey = string(kb)
		}
		if err := s.dialLimit(ss); err != nil {
			return err
		}
		if vkey != "" && ss.clientKey != key {
			_ = ss.send([]byte("vkey"))
			return errors.New("vkey")
		}
		if d := time.Until(ss.born.Add(dialSucsDelay())); d > 0 {
			time.Sleep(d)
		}
		return ss.send([]byte(okFlag))
	}
	// 官方拨号方**先发一帧会话密钥**，方向位 0（抓包 nonce[0] 最高位是 0），
	// 然后才读对端的版本帧。对端是 listen 模式的 VShell 客户端：收到会话密钥才回
	// 版本帧（[u32 5]"4.9.3"）、收到第二次会话密钥才回自己的密钥。
	ss.cd.dir = 0
	// 第 100 轮对拍（tools/dial_diff.py，假 listen 客户端）：官方拨号侧对端的
	// nonce 方向位必须是 0x80（给 0 官方读完第一帧就关连接），并且**要凑够 3 帧
	// 版本帧**才回第二次会话密钥（给 2 帧它就干等）；客户端密钥是**流式读满 32
	// 字节**（发 5 字节的帧官方接着等，不会当成密钥回 vkey）。
	ss.cd.wantDir = 0x80
	if err := ss.send([]byte(s.sessKey)); err != nil {
		return err
	}
	ver := 0
	var acc []byte
	for ver < 3 {
		pt, err := ss.rd()
		if err != nil {
			return err
		}
		if isVersionFrame(pt) {
			ver++
			continue
		}
		acc = append(acc, pt...)
		if len(acc) >= 32 {
			break
		}
	}
	if err := ss.send([]byte(s.sessKey)); err != nil {
		return err
	}
	for len(acc) < 32 {
		pt, err := ss.rd()
		if err != nil {
			return err
		}
		if isVersionFrame(pt) {
			continue
		}
		acc = append(acc, pt...)
	}
	ss.clientKey = string(acc[:32])
	if err := s.dialLimit(ss); err != nil {
		return err
	}
	if vkey != "" && ss.clientKey != key {
		// 官方回 4 字节 "vkey"（GetIdByVerifyKey 失败分支），随后这次尝试算失败。
		_ = ss.send([]byte("vkey"))
		return errors.New("vkey")
	}
	if d := time.Until(ss.born.Add(dialSucsDelay())); d > 0 {
		time.Sleep(d)
	}
	return ss.send([]byte(okFlag))
}

// dialLimit 是"超授权"那一支（第 101 轮实测，官方 ClientNum 改成 1 + 两个在线
// 客户端就打出来）：在线客户端数 > 授权 ClientNum 时，官方不再回 sucs/vkey，而是
// 拿客户端密钥去反查客户端（md5hex(VerifyKey)）：
//
//	查到   → 回 4 字节 "limi" 然后关连接
//	查不到 → 一声不吭直接关
//
// 返回 nil 表示没超授权，继续走 sucs/vkey 那套。
func (s *Server) dialLimit(ss *session) error {
	s.mu.Lock()
	limit := s.clientNum
	s.mu.Unlock()
	if len(s.OnlineIDs()) <= limit {
		return nil
	}
	if s.repo != nil {
		if c, err := s.repo.ClientByConnKey(ss.clientKey); err == nil && c != nil {
			_ = ss.send([]byte("limi"))
			return errors.New("limi")
		}
	}
	// 超授权 + 对不上任何客户端：官方**不回包**，这次 add 还当成功（第 102 轮实测：
	// 探针一字节都收不到，11.4s 后 /api/client/add 回 add success）。
	return errLimitSilent
}

// dialConf 是"服务端主动拨号"那条路径上的 conf 握手（/client/add 用）。
//
// 客户端在 add 之后会**反向连回来**：它把服务端当成监听器，先发两帧版本帧，
// 等服务端回会话密钥、再回自己的密钥（md5(Vkey)）、收 sucs，然后才发 "conf"。
// 原来 add 只把连接挂住、什么都不做，客户端 1.5 秒后就放弃重连了。
//
// 返回客户端自报的信息（可能为空）。
// errLimitSilent 超授权且反查不到客户端：不回包，add 按成功处理（见 dialLimit）。
var errLimitSilent = errors.New("limit silent")

func (s *Server) dialConf(c net.Conn, salt, vkey string) (*model.Client, bool, error) {
	ss, err := s.newDialSession(c, salt)
	if err != nil {
		return nil, false, err
	}
	// 单次尝试 10s（第 84 轮实测：官方一次尝试的读超时就是 10s；对端沉默了会重试，
	// 共 3 次，所以一直沉默一共 30.5s、半途关连接 21.7s，见 client.add）。
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	defer c.SetDeadline(time.Time{})
	if err := s.dialHandshake(ss, vkey); err != nil {
		if errors.Is(err, errLimitSilent) {
			// 官方这一支**不回包、也不马上关连接**——接着等下一帧直到读超时（10s），
			// 然后这次 add 当成功处理（第 104 轮实测：探针 8s 时连接还开着）。
			_, _ = ss.rd()
			return nil, false, nil
		}
		return nil, false, err
	}
	pt, err := ss.rd()
	if err != nil {
		return nil, false, err
	}
	if string(pt) != roleConf {
		// 对端握手完发的不是 "conf"：官方不落库、add 直接回成功（第 85 轮实测：
		// fake 对端回一帧 "x"，官方 0.5s 就回 add success，clients 表一行没多）。
		return nil, false, nil
	}
	if err := ss.send([]byte{msgOK}); err != nil {
		return nil, false, err
	}
	var js []byte
	if ss.isKCP {
		// 反向 kcp（第 85 轮实测）：0x01 之后客户端先发 "conf" flag，再发
		// "conf"+[u32 len]+JSON（接入侧没有第二个 "conf"）。
		fl, ferr := ss.rd()
		if ferr != nil {
			return nil, false, ferr
		}
		if string(fl) != roleConf {
			return nil, false, errors.New("kcp conf flag: " + string(fl))
		}
		if p, perr := ss.r.Peek(4); perr == nil && string(p) == roleConf {
			_, _ = ss.r.Discard(4)
		}
		js, err = ss.fr.readKCPLenContent()
		if err != nil {
			return nil, false, err
		}
	} else {
		body, err := ss.rd()
		if err != nil {
			return nil, false, err
		}
		js = body
		if len(body) > 8 && string(body[:4]) == roleConf {
			n := binary.LittleEndian.Uint32(body[4:8])
			if int(n) <= len(body)-8 {
				js = body[8 : 8+n]
			}
		}
	}
	var in model.Client
	_ = json.Unmarshal(js, &in)
	// 第 131 轮实测（field_probe_norm）：官方 dialConf 的 VerifyKey 规则是
	// **conf 里非空就原样保留（任意长度/字符都收），空/缺省才随机生成 16 位**。
	// （round 85 的"每次新生成"是因为真 listen 客户端 conf 里 VerifyKey 为空。）
	if in.VerifyKey == "" {
		in.VerifyKey = randKey(16)
	}
	hasRateObj := confHasRateObj(js)
	if err := ss.sendOne([]byte{msgOK}, []byte(in.VerifyKey)); err != nil {
		return nil, false, err
	}
	return &in, hasRateObj, nil
}

// setDial 记下该客户端的拨号地址与盐，供远端请求使用。
func (s *Server) setDial(key, ip string, ln *model.Listener) {
	if ln == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.peers[key]; p != nil {
		p.ip = ip
		p.dial = dialAddr(ip, ln.ListenAddr)
		p.salt = ln.EncryptSalt
		p.vkey = ln.Vkey
	}
}

// release 一条连接断开时调用：没有活连接了就起一个宽限定时器。
func (s *Server) release(key string) {
	if key == "" {
		return
	}
	s.mu.Lock()
	p := s.peers[key]
	if p == nil {
		s.mu.Unlock()
		return
	}
	if p.conns > 0 {
		p.conns--
	}
	if p.conns > 0 {
		s.mu.Unlock()
		return
	}
	p.zeroAt = time.Now()
	id := p.id
	if p.timer != nil {
		p.timer.Stop()
	}
	p.timer = time.AfterFunc(offlineGrace, func() {
		s.mu.Lock()
		cur := s.peers[key]
		s.mu.Unlock()
		if cur == nil || cur.conns > 0 {
			return
		}
		if s.repo != nil {
			if err := s.repo.SetClientOnline(id, false); err != nil {
				logx.Debugf("设置离线状态失败: %v", err)
			}
		}
		stats.RateDisconnect(id)
		s.mu.Lock()
		delete(s.peers, key)
		s.mu.Unlock()
	})
	s.mu.Unlock()
}

func (s *Server) offline(key string) { s.release(key) }

// HasClient 判断某个客户端 id 现在有没有可用的连接（原程序大多数接口先做这个
// 判断，再校验参数：install 在线时才回 "Config.Name field is required."）。
func (s *Server) HasClient(id int) bool {
	if id == 0 {
		return false
	}
	if len(s.sessionsFor(id)) > 0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.peers {
		if p.id == id {
			return true
		}
	}
	return false
}

// goneFor 该客户端最后一条连接断掉之后过了多久（0 = 还有连接/刚断）。
func (s *Server) goneFor(id int) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.gone[id]
	if t.IsZero() {
		return 0
	}
	return time.Since(t)
}

// likelyOffline 客户端的连接全断光且已经超过 d：用来把"离线"和"chan 空窗"
// 区分开（空窗一般 <300ms 就补上，客户端真被 kill 才不会再来）。
func (s *Server) likelyOffline(id int, d time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := false
	for _, p := range s.peers {
		if p.id != id {
			continue
		}
		found = true
		if p.conns > 0 || time.Since(p.zeroAt) < d {
			return false
		}
	}
	return found
}

// Online 返回在线客户端数（供仪表盘用；目前 dashboard 直接从库里统计）。
func (s *Server) Online() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.peers)
}
