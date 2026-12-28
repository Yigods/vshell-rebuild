package core

import (
	"encoding/binary"
	"errors"
	"net"
	"os"
	"strconv"
	"time"

	"vshell/rebuild/internal/logx"
	"vshell/rebuild/internal/stats"
)

// errClientClose 客户端离线。
var errClientClose = errors.New("client is close")

// Request 对指定客户端发一次远端请求（/file/* 等用）。
//
// 原程序的每条远端请求都是新开一条 TCP 连接、重新握手、再开通道，
// 这里照做：连不上就当离线。
func (s *Server) Request(clientID int, req, body []byte) ([]byte, error) {
	// 请求只走 chan：客户端在 main 上不回任何东西（实测只有 io timeout）。
	// chan 连接是服务端这边几秒换一轮的，只能等一条来。
	// 客户端的 chan 只活 75ms 左右、而且几十秒才来一条，所以等待窗口要放宽：
	// 一有 chan 就 2ms 内搭上去，赶在它被客户端关掉之前把请求发完。
	// 实测：客户端离线时原程序**立刻**返回 "connection error"（各接口都映射成这句），
	// 不会去等 chan。之前少了这一步，离线请求要卡满 20s 才超时。
	if !s.HasClient(clientID) {
		logx.Debugf("请求 id=%d: HasClient=false sess=%d", clientID, len(s.sessionsFor(clientID)))
		return nil, errClientClose
	}
	// wait 是“没有 chan 时最多等多久”。
	// 官方 60s 浸泡 1110 笔零失败，而客户端每 ~10s 才挂一条 chan、每条只活 5s：
	// 只有"没 chan 就等下一條"才可能零失败。第 57 轮实测：VSWAIT=3000 时
	// 45s soak 624/0（默认 300ms 时 12 笔失败、全是 `没有可用 chan`）。
	// 客户端离线时仍然立刻返回（见上面 HasClient / 循环里的检查）。
	// VSWAIT 秒可覆盖。
	// 客户端连接刷新/重连（高延迟链路上约 5~6s）期间挂起的请求应等一会儿，
	// 不要在 3s 就报 connection error；离线（完全没有连接）仍立刻返回。
	wait := 20 * time.Second
	if v := os.Getenv("VSWAIT"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n >= 0 {
			wait = time.Duration(n) * time.Second
		}
	}
	deadline := time.Now().Add(wait)
	// first 让“不等待”（wait=0）时也至少扫一遍候选 chan：纯 `Before(deadline)` 在
	// wait=0 时一次都不进循环，会永远返回 connection error。
	first := true
	tried := map[*session]bool{}
	for first || time.Now().Before(deadline) {
		first = false
		// 事件驱动等 chan：有 chan 挂上来才醒，平时不占 CPU（轮询会拖慢客户端拨号）。
		var list []*session
		if os.Getenv("VSONMAIN") == "1" {
			list = s.waitAny(clientID, 0)
		} else {
			list = s.channels(clientID)
		}
		if len(list) == 0 {
			// 客户端一条连接都没有了（断光）→ 立刻回 connection error：
			// 官方实测 0.00s 就回（客户端 kill 掉之后第一笔请求也是立刻回）。
			// 原来还要等 goneFor > 800ms，客户端被杀后的第一笔会白等满 3s。
			if len(s.sessionsFor(clientID)) == 0 {
				return nil, errClientClose
			}
			// 事件驱动 + 短周期兜底：chan 可能在 main 之前挂上（此时 attach 没有
			// owner 可查、不会 notifyChan），只等 chanReady 会错过它直到整次请求超时。
			wait := time.Until(deadline)
			if wait > 100*time.Millisecond {
				wait = 100 * time.Millisecond
			}
			select {
			case <-s.chanReady:
			case <-time.After(wait):
			}
			continue
		}
		for _, sess := range list {
			if sess.closed() || tried[sess] {
				continue
			}
			// 独占这条连接的读权：session 自己的读循环会和这里抢同一个 bufio，
			// 不独占的话客户端的 01/响应帧会被 loop 抢走（表现为永远等不到确认）。
			if !sess.takeN("req") {
				// 被别的请求占着（长请求/截图），歇一下再来，别 2ms 空转刷日志。
				time.Sleep(20 * time.Millisecond)
				continue
			}
			logx.Debugf("客户端 %d 远端请求走 %v role=%s", clientID, sess.c.RemoteAddr(), sess.roleNow())
			// 第 73 轮实测（fakeclient 收到请求但**不回**）：
			//   官方 8083 一直等到客户端连接断掉（-keep 20s → 22.5s 才返回），
			//   然后按"空响应"处理（ls → {"items":null,"total":0}，cat → {"content":""}，
			//   terminal/shell → ""，touch 等改型接口 → body != "1" → 'fail'）。
			// 原来我们在这里设了 3s 读超时 → 3.01s 就回 `connection error`。
			// 官方**没有**这条服务端超时（Option.Timeout=5e9 是给客户端自己用的）。
			// VSREQTIMEOUT 秒可覆盖（默认 0 = 不设超时，等客户端断）。
			if n := 0; n == 0 {
				if v := os.Getenv("VSREQTIMEOUT"); v != "" {
					if k, e := strconv.Atoi(v); e == nil && k > 0 {
						_ = sess.c.SetReadDeadline(time.Now().Add(time.Duration(k) * time.Second))
					} else {
						_ = sess.c.SetReadDeadline(time.Time{})
					}
				} else {
					_ = sess.c.SetReadDeadline(time.Time{})
				}
			}
			out, err := sess.runRequest(req, body)
			_ = sess.c.SetReadDeadline(time.Time{})
			sess.untake()
			if err == nil {
				// 这次请求占掉了该客户端的窗口预留，令牌桶从此视为空
				// （官方：一次请求就把 16777216 打成 0，见 internal/stats 注释）。
				stats.RateReserve(clientID)
				return out, nil
			}
			if errors.Is(err, errDeadChan) {
				// chan 出生即死：立刻关掉换下一条，不占请求预算。
				s.dropSession(sess)
				sess.close()
				continue
			}
			logx.Debugf("客户端 %d 本次失败: %v", clientID, err)
			// 只把这条 chan 在本轮里排除掉，**不关连接也不从注册表摘掉**：
			// 关掉之后客户端要 5~10s 才补新的 chan，这期间的请求全报
			// `没有可用 chan`（第 55 轮 soak：18 笔失败全是这么来的）。
			// 官方在超时后仍保留这条 chan（60s 浸泡 1110 笔零失败）。
			tried[sess] = true
			if time.Now().After(deadline) {
				return nil, ErrOffline
			}
		}
	}
	s.mu.Lock()
	var roleDump []string
	for _, ss := range s.sess[clientID] {
		roleDump = append(roleDump, ss.roleNow())
	}
	nall, nsess, nip := len(s.all), len(s.sess[clientID]), s.clientIP[clientID]
	var allDump []string
	for _, ss := range s.all {
		allDump = append(allDump, ss.roleNow()+"@"+ss.remoteIP+"#"+strconv.Itoa(ss.clientID))
	}
	s.mu.Unlock()
	logx.Debugf("没有可用 chan: all=%d sess[%d]=%d ip=%q roles=%v all=%v", nall, clientID, nsess, nip, roleDump, allDump)
	logOffline(clientID, errors.New("没有可用的 chan 连接"))
	return nil, ErrOffline
}

// waitChan 等到至少有一条 chan 连接，最多等 d。
// waitAny 等到该客户端有任何一条连接（chan 优先，其次 main）。
func (s *Server) waitAny(id int, d time.Duration) []*session {
	dl := time.Now().Add(d)
	for {
		if list := s.candidates(id); len(list) > 0 {
			return list
		}
		if time.Now().After(dl) {
			return nil
		}
		// chan 连接只活一百多毫秒，轮询必须细。
		time.Sleep(2 * time.Millisecond)
	}
}

func (s *Server) waitChan(id int, d time.Duration) []*session {
	dl := time.Now().Add(d)
	for {
		if list := s.channels(id); len(list) > 0 {
			return list
		}
		if time.Now().After(dl) {
			return nil
		}
		// chan 连接只活一百多毫秒，轮询必须细。
		time.Sleep(2 * time.Millisecond)
	}
}

// waitCandidates 等到至少有一条可用的 main/chan 连接，最多等 d。
func (s *Server) waitCandidates(id int, d time.Duration) []*session {
	dl := time.Now().Add(d)
	for {
		if list := s.candidates(id); len(list) > 0 {
			return list
		}
		if time.Now().After(dl) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// RequestViaDial 保留的拨号路径（客户端不在线时用不到，暂时留作备用）。
func (s *Server) requestViaDial(clientID int, req, body []byte) ([]byte, error) {
	p := s.peerByID(clientID)
	if p == nil || p.dial == "" {
		return nil, ErrOffline
	}
	conn, err := net.DialTimeout("tcp", p.dial, 5*time.Second)
	if err != nil {
		return nil, ErrOffline
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	ss, err := s.dialSession(conn, p.salt)
	if err != nil {
		return nil, ErrOffline
	}
	pt, err := ss.rd()
	if err != nil {
		logx.Debugf("拨号后首帧读取失败: %v", err)
		return nil, ErrOffline
	}
	logx.Debugf("拨号后首帧 %q", string(pt))
	if err := ss.handshakeDialer(p.vkey); err != nil {
		logOffline(clientID, err)
		return nil, ErrOffline
	}
	_ = conn.SetDeadline(time.Time{})
	out, err := ss.runRequest(req, body)
	if err != nil && len(out) == 0 {
		return nil, ErrOffline
	}
	return out, nil
}

// dialSession 在已连上的套接字上建会话（我们自己发起，所以 salt 用监听器的）。
func (s *Server) dialSession(c net.Conn, salt string) (*session, error) {
	cd, err := newCodec(salt)
	if err != nil {
		return nil, err
	}
	ss := &session{srv: s, c: c, cd: cd, r: newBufReader(c)}
	ss.ln = &lnStub
	return ss, nil
}

// handshakeDialer 是我们主动拨号时的握手：拨号方先发版本帧（连发两次），
// 接受方回会话密钥，拨号方再用 md5hex(vkey) 证明自己知道 vkey，接受方回 "sucs"。
func (s *session) handshakeDialer(vkey string) error {
	ver := make([]byte, 4+len(ProtoVersion))
	binary.LittleEndian.PutUint32(ver, uint32(len(ProtoVersion)))
	copy(ver[4:], ProtoVersion)
	for i := 0; i < 2; i++ {
		if err := s.send(ver); err != nil {
			return err
		}
	}
	key, err := s.rd()
	if err != nil {
		return err
	}
	if string(key) != md5hex(ProtoVersion) {
		return errors.New("会话密钥不符")
	}
	if err := s.send([]byte(md5hex(vkey))); err != nil {
		return err
	}
	ok, err := s.rd()
	if err != nil {
		return err
	}
	if string(ok) != okFlag {
		return errors.New("握手未通过")
	}
	return nil
}

// peerByID 按客户端 Id 找在线记录。
func (s *Server) peerByID(id int) *peer {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.peers {
		if p.id == id {
			return p
		}
	}
	return nil
}

// logOffline 统一记一行，方便排查"明明在线却操作失败"。
func logOffline(id int, err error) {
	logx.Debugf("客户端 %d 远端通道失败: %v", id, err)
}
