package core

import (
	"net"
	"sync"
	"time"

	"vshell/rebuild/internal/logx"
	"vshell/rebuild/internal/model"
)

// 第 85 轮：/api/client/add 的「主动连接模式」端到端。
//
// 原程序 add 完 conf 之后**还会接着拨客户端**（代理抓包，真 listen 客户端）：
//
//	0.00s  拨 conf 连接 → 握手 → 客户端报 conf → 0x01 + 16 位随机 VerifyKey
//	1.60s  拨 main 连接 → 握手 → 客户端发 "main" 之后自己关掉
//	3.80s  拨 chan 连接 → 握手 → 客户端发 "chan"（一直挂着，每 5s 一次 ping 交换）
//	5.00s  拿到 chan → add 才返回 "add success"；之后 /api/file/ls 就走这条 chan
//
// 所以 add 成功后要起一个后台拨号循环：缺 chan 就拨，拨到 chan 站着为止；
// chan 断了（客户端掉线/重启）再拨回来。

// ReverseConfig 描述一条要反向拨号的客户端。
type ReverseConfig struct {
	Id     int
	Key    string // 服务端下发的 VerifyKey（16 位随机串）
	Vkey   string // 客户端载荷里写死的 vkey（客户端用它算 md5hex(vkey) 当连接密钥）
	Target string // 拨号地址 host:port
	Salt   string // 加密盐（payload 里那个）
	Tp     string // 传输方式：tcp / kcp / ws
	Ebpf   bool   // ebpf=true：每次拨号前先拨一条「标记连接」（第 87 轮）
}

type revState struct {
	cfg     ReverseConfig
	stop    chan struct{}
	once    sync.Once
	mu      sync.Mutex
	lastLog time.Time
}

// logErr 限流打日志（客户端被杀之后这里会每 500ms 试一次，别刷屏）。
func (st *revState) logErr(what string, err error) {
	st.mu.Lock()
	now := time.Now()
	if now.Sub(st.lastLog) < 5*time.Second {
		st.mu.Unlock()
		return
	}
	st.lastLog = now
	st.mu.Unlock()
	logx.Debugf("客户端 %d %s: %v", st.cfg.Id, what, err)
}

func (st *revState) halt() { st.once.Do(func() { close(st.stop) }) }

// sleepStop 睡 d，期间收到 stop 就返回 false。
func sleepStop(stop chan struct{}, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-stop:
		return false
	case <-t.C:
		return true
	}
}

// StartReverse 起后台反向拨号循环。同一个 Id 重复调用会先停掉旧的。
func (s *Server) StartReverse(cfg ReverseConfig) {
	if cfg.Id == 0 || cfg.Target == "" || (cfg.Tp != "tcp" && cfg.Tp != "kcp" && cfg.Tp != "ws") {
		return
	}
	st := &revState{cfg: cfg, stop: make(chan struct{})}
	s.mu.Lock()
	if old := s.rev[cfg.Id]; old != nil {
		old.halt()
	}
	if s.rev == nil {
		s.rev = map[int]*revState{}
	}
	s.rev[cfg.Id] = st
	s.mu.Unlock()
	go s.reverseLoop(st)
}

// StopReverse 停掉某个客户端的反向拨号循环（客户端被删时调）。
func (s *Server) StopReverse(id int) {
	s.mu.Lock()
	st := s.rev[id]
	delete(s.rev, id)
	s.mu.Unlock()
	if st != nil {
		st.halt()
	}
}

// StopAllReverse 退出时清理。
func (s *Server) StopAllReverse() {
	s.mu.Lock()
	all := s.rev
	s.rev = map[int]*revState{}
	s.mu.Unlock()
	for _, st := range all {
		st.halt()
	}
}

// hasChan 判断这个客户端现在有没有活着的 chan。
func (s *Server) hasChan(id int) bool { return len(s.channels(id)) > 0 }

// dialReverse 拨号（tcp 直拨 / kcp 虚连接 / ws WebSocket 握手）。
func (s *Server) dialReverse(cfg ReverseConfig) (net.Conn, error) {
	switch cfg.Tp {
	case "kcp":
		return kcpDial(cfg.Target, cfg.Salt)
	case "ws":
		return DialWS(cfg.Target, 10*time.Second)
	}
	return net.DialTimeout("tcp", cfg.Target, 10*time.Second)
}

// countSess 某个客户端名下挂着的连接数。
func (s *Server) countSess(id int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sess[id])
}

// reverseLoop 是拨号调度：没有活 chan 就一直拨（每条连接一个协程），拿到 chan
// 就停手；chan 断了再接着拨。官方实测的节奏是 conf/main/chan 三条，间隔 ~0.5s。
func (s *Server) reverseLoop(st *revState) {
	cfg := st.cfg
	ln := &model.Listener{Id: -2, Mode: cfg.Tp, EncryptSalt: cfg.Salt, Vkey: cfg.Vkey}
	for {
		select {
		case <-st.stop:
			return
		default:
		}
		if s.hasChan(cfg.Id) || s.countSess(cfg.Id) >= 4 {
			if !sleepStop(st.stop, 200*time.Millisecond) {
				return
			}
			continue
		}
		go s.dialOnce(st, ln)
		if !sleepStop(st.stop, 500*time.Millisecond) {
			return
		}
	}
}

// OnlineIDs 当前**有活连接**的客户端 Id 集合。
//
// 第 86 轮实测：官方的 clients.IsConnect 列永远是 0（在线时也是 0），/api/client/list、
// /api/dashboard/info 里的 IsConnect / clientOnlineCount 是**现算**的 —— 客户端
// 进程一被杀，~1s 后列表里就是 False、clientOnlineCount 就是 0。rebuild 原来读库里的
// IsConnect（还带 90s 宽限），断线后还会"在线"一分半。这里按活连接现算。
func (s *Server) OnlineIDs() map[int]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 第 111 轮：在线集合改由 10s 刻度维护（s.online），不再"按活连接现算"。
	// 官方就是这张表（BruEKiL.I_zJsx）：连接掉了要等下一拍才摘，静默客户端
	// 3 拍后摘（实测 tcp 断线落到下一拍、kcp 静默探针第 3 拍 ≈29.6s）。
	out := map[int]bool{}
	for id := range s.online {
		if !s.dead[id] {
			out[id] = true
		}
	}
	return out
}

// onlineTicker 复刻官方的在线表清理节拍：wpxBuzRJ.(*BruEKiL).Ping @0xf93f40，
// 10s 一拍、进程启动即起（第 109/110 轮实测：tcp 断线后落在下一个刻度 ≈5.5s，
// kcp 静默探针在第 3 个刻度 ≈29.6s 离线）。
func (s *Server) onlineTicker() {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for range t.C {
		s.onlineTick()
	}
}

// noteOnline 置在线（调用方已持 s.mu）。
func (s *Server) noteOnline(id int) {
	if id == 0 {
		return
	}
	s.online[id] = true
	delete(s.dead, id)
	delete(s.miss, id)
}

// noteMode 记下这个客户端最近一次连接用的模式（kcp/dns/doh/dot/oss 这类
// "对端没了也察觉不到"的传输，刻度上要按 3 拍未命中才摘；tcp/ws 掉了下一拍就摘）。
func (s *Server) noteMode(id int, mode string) {
	if id == 0 || mode == "" {
		return
	}
	if s.lastMode == nil {
		s.lastMode = map[int]string{}
	}
	s.lastMode[id] = mode
}

func quietMode(mode string) bool {
	switch mode {
	case "kcp", "dns", "doh", "dot", "oss":
		return true
	}
	return false
}

func (s *Server) onlineTick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	ids := map[int]bool{}
	fresh := map[int]bool{} // 最近 5s 内收到过帧/ping（官方口径：这一拍"有动静"）
	hasSess := map[int]bool{}
	live := func(ss *session) bool {
		for _, v := range []int64{ss.inAt.Load(), ss.pingAt.Load()} {
			if v != 0 && now.Sub(time.Unix(0, v)) < 5*time.Second {
				return true
			}
		}
		return false
	}
	for id, list := range s.sess {
		for _, ss := range list {
			ids[id] = true
			hasSess[id] = true
			if ss.ln != nil {
				s.noteMode(id, ss.ln.Mode)
			}
			if live(ss) {
				fresh[id] = true
			}
		}
	}
	for _, ss := range s.all {
		id := ss.clientID
		if id == 0 {
			continue
		}
		ids[id] = true
		if ss.ln != nil {
			s.noteMode(id, ss.ln.Mode)
		}
		if live(ss) {
			fresh[id] = true
		}
	}
	for id := range s.online {
		ids[id] = true
	}
	if len(ids) > 0 || len(s.online) > 0 {
		logx.Debugf("onlineTick ids=%v fresh=%v online=%v miss=%v dead=%v", ids, fresh, s.online, s.miss, s.dead)
	}
	for id := range ids {
		if fresh[id] {
			s.noteOnline(id)
			continue
		}
		if !hasSess[id] && !quietMode(s.lastMode[id]) {
			// 连接已经没了（对端真断）→ 这一拍就摘
			delete(s.online, id)
			delete(s.miss, id)
			continue
		}
		// 连接还挂着（或 kcp 那种察觉不到断）但一直没动静 → 计数，满 3 拍摘
		s.miss[id]++
		if s.miss[id] >= 3 {
			s.dead[id] = true
			delete(s.online, id)
			delete(s.miss, id)
		}
	}
}

// dialOnce 拨一条连接：握手 → 交给 loop（客户端发 role：conf/main/chan）。
func (s *Server) dialOnce(st *revState, ln *model.Listener) {
	cfg := st.cfg
	// 第 87 轮：ebpf=true 时每次拨号也先来一条「标记连接」再睡 500ms（实测反向
	// 拨号同样是 /WhO9 → 正常路径 交替出现）。
	if cfg.Ebpf && (cfg.Tp == "tcp" || cfg.Tp == "ws") {
		if err := EbpfMark(cfg.Tp, cfg.Target, nil); err != nil {
			st.logErr("反向标记拨号失败", err)
			return
		}
		if !sleepStop(st.stop, 500*time.Millisecond) {
			return
		}
	}
	c, err := s.dialReverse(cfg)
	if err != nil {
		st.logErr("反向拨号失败", err)
		return
	}
	ss, err := s.newDialSession(c, cfg.Salt)
	if err != nil {
		_ = c.Close()
		return
	}
	ss.ln = ln
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	err = s.dialHandshake(ss, "")
	_ = c.SetDeadline(time.Time{})
	if err != nil {
		st.logErr("反向连接握手失败", err)
		_ = c.Close()
		return
	}
	// 拨通的这条交给和接入连接一样的 loop：客户端会发 role（conf / main /
	// chan），attach 时按 ss.clientID 挂到这个客户端名下。在线状态在这里补：
	// 反向连接不走 onConf，DB 的 IsConnect 得自己置上（官方实测 add 后 ~1s
	// /client/list 就是 IsConnect=true）。
	s.mu.Lock()
	ss.clientID = cfg.Id
	ss.verifyKey = cfg.Key
	ss.registered = true
	s.noteOnline(cfg.Id)
	s.mu.Unlock()
	s.mark(cfg.Key, cfg.Id, true)
	s.onlineFill(cfg, ss.remoteIP)
	if cfg.Tp == "kcp" {
		kcpTuneConn(c)
	}
	s.serveDialed(ss)
}

// onlineFill 把反向连接这一侧的在线信息补进库：Addr=对端 IP（运行态表），
// 库里的 IsConnect 列保持客户端自报值（官方 conf 没报时是 0，报了 true 是 1；
// 在线状态在 /client/list 里现算，不靠这一列）。第 132 轮实测确认。
func (s *Server) onlineFill(cfg ReverseConfig, ip string) {
	if s.repo == nil {
		return
	}
	c, err := s.repo.ClientByVerifyKey(cfg.Key)
	if err != nil || c == nil {
		return
	}
	if ip != "" {
		s.repointIP(ip, c.Id)
	}
	// Addr/Location 只进运行态表（官方 DB 行保持客户端自报值）。
	loc := GeoLookup(ip)
	s.mu.Lock()
	s.rtAddr[c.Id] = ip
	if loc != "" {
		s.rtLoc[c.Id] = loc
	}
	s.mu.Unlock()
	c.Status = true
	if err := s.repo.UpdateClientOnline(c); err != nil {
		logx.Debugf("更新在线信息失败: %v", err)
	}
}

// serveDialed 跑一条拨过来的连接（同 serve 的收尾，只是不再握手）。
func (s *Server) serveDialed(ss *session) {
	s.mu.Lock()
	s.all = append(s.all, ss)
	s.mu.Unlock()
	defer func() {
		ss.stats()
		ss.close()
		s.dropSession(ss)
		s.mu.Lock()
		for i, x := range s.all {
			if x == ss {
				s.all = append(s.all[:i], s.all[i+1:]...)
				break
			}
		}
		s.mu.Unlock()
	}()
	ss.loop()
}

// WaitChan 等某个客户端挂上 chan（最多 d）。等到了返回 true。
func (s *Server) WaitChan(id int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if len(s.channels(id)) > 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}
