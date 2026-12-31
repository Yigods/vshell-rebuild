package core

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"vshell/rebuild/internal/logx"
)

// tunnelCfg 是隧道开流之后发的第一条帧：ConnType 是隧道模式、Host 是目标、
// RemoteAddr 是发起方（用户）的地址。抓包实录：
//
//	{"ConnType":"tcp","Host":"127.0.0.1:8083","LocalProxy":false,
//	 "RemoteAddr":"127.0.0.1:58354","Req":{"Pass":"","Type":"","File":null,
//	 "Z1":"","Z2":"","Z3":"","Z4":"","Z5":""},"Option":{"Timeout":5000000000}}
type tunnelCfg struct {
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

// ServeTunnel 把一条用户连接通过 chan 转发给客户端。
//
// 线上顺序（官方抓包）：
//
//	S>C 06 <流号>                    开流
//	C>S 01 <流号>                    接受
//	S>C 03 <流号> <u16 204> + [u32 len][JSON]   隧道参数
//	S>C 03 <流号> <u16 17>  + 裸字节            数据（没有长度前缀、没有 ->|）
//	C>S 05 <流号> <已收> <窗口>                  流控
func (s *Server) ServeTunnel(clientID int, mode, target string, user net.Conn) {
	defer user.Close()
	s.ServeTunnelRW(clientID, mode, target, user.RemoteAddr().String(), user)
}

// ServeTunnelRW 同 ServeTunnel，但读写懂 io.ReadWriter（HTTP 代理模式要先把已经
// 读掉的那段请求字节补回去），remoteAddr 由调用方给（代理协商之后 conn 已经被
// 读过，但 RemoteAddr 还是发起方地址，抓包里就是它）。
func (s *Server) ServeTunnelRW(clientID int, mode, target, remoteAddr string, rw io.ReadWriter) {
	s.ServeStream(clientID, StreamCfg{
		ConnType:   mode,
		Host:       target,
		RemoteAddr: remoteAddr,
	}, rw)
}

// StreamCfg 是开流之后那条参数帧的内容（隧道 / 终端 / 屏幕形状不同）。
type StreamCfg struct {
	ConnType   string
	Host       string
	RemoteAddr string
	Pass       string
	Type       string
	Z1         string
	// OnOpen 在「流开出来、参数帧也发出去」之后、开始搬数据之前调用。
	// 官方 socks5 的成功应答就是这时候发的（回调 sub_FA5B50）：隧道没通到
	// 客户端就不回包 —— 见第 113/114 轮 tunproxy_diff。
	OnOpen func()
}

// ServeStream 把一条流（隧道 / 终端 / 屏幕）桥接到 rw 上：先发参数帧，之后两边
// 都是裸数据帧。终端/屏幕的 cfg 是 {"ConnType":"terminal","Host":"v",
// "Req":{"Pass":"v","Type":"terminal","Z1":"terminal"}}（抓包实录）。
func (s *Server) ServeStream(clientID int, sc StreamCfg, rw io.ReadWriter) {
	logx.Debugf("流接入 clientID=%d type=%s", clientID, sc.ConnType)
	strmT0 := time.Now()
	defer func() {
		logx.Debugf("隧道: 结束 type=%s 占 chan %v", sc.ConnType, time.Since(strmT0).Round(time.Millisecond))
	}()
	cfg := tunnelCfg{ConnType: sc.ConnType, Host: sc.Host, RemoteAddr: sc.RemoteAddr}
	cfg.Req.Pass, cfg.Req.Type, cfg.Req.Z1 = sc.Pass, sc.Type, sc.Z1
	cfg.Option.Timeout = 5e9
	// 等 chan 的时间（VSTUNWAIT 毫秒，默认 10000）。抓包里 /api/screen/ws 是 1ms 就
	// EOF，但那是**客户端**收到参数帧后立刻发 07 造成的（C 07 → S 07，见下面的读循环），
	// 不是"没 chan 就不等"，所以这里仍然给足等待时间。
	// 等 chan 的时间（VSTUNWAIT 毫秒）。官方实测屏幕流在没有可用 chan 时 1ms 就关；
	// 第 45 轮的 10000ms 是当时 chan 供给太差（响应 ack/recv 还有 bug）留下的。
	// 补完 ack 之后缩到 300ms：wsprobe 的 `screen 帧` 和官方一样是 EOF（不再 3s 超时），
	// e2e 的 screen/ws 回显也能连跑 4 遍全过（给 0 的话会撞上 chan 空窗而偶发 EOF）。
	// waitTunnelChan 只看 taken 就返回，take 在它之后才抢——中间有 TOCTOU：
	// 两条并发流可能都过了 waitTunnelChan，抢输的那条原来直接 return（流莫名失败）。
	// 改成在 VSTUNWAIT 的预算内循环"等 chan → 抢"，抢不到就再来一轮。
	// 没有 chan 时保留 300ms 快失败（离线/刚断线）；如果 chan 存在但正被
	// 另一条请求/流占用，高延迟下它通常 1~3s 内就释放，等 8s 比立刻 EOF
	// 更符合真实使用（点开终端/屏幕时不再因为上一条文件请求占着而失败）。
	// VSTUNWAIT（无 chan）与 VSTUNWAITBUSY（chan 被占）毫秒可覆盖。
	waitShort := time.Duration(envMs("VSTUNWAIT", 300)) * time.Millisecond
	waitBusy := time.Duration(envMs("VSTUNWAITBUSY", 8000)) * time.Millisecond
	startW := time.Now()
	var sess *session
	for {
		busy := false
		for _, ss := range s.channels(clientID) {
			if ss.taken.Load() {
				busy = true
				break
			}
		}
		budget := waitShort
		if busy {
			budget = waitBusy
		}
		remain := budget - time.Since(startW)
		if remain <= 0 {
			break
		}
		slice := remain
		if slice > 50*time.Millisecond {
			slice = 50 * time.Millisecond
		}
		sess = s.waitTunnelChan(clientID, slice)
		if sess != nil && sess.takeN("stream") {
			break
		}
		sess = nil
		if !busy && time.Since(startW) >= waitShort {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if sess == nil {
		logx.Debugf("隧道: 客户端 %d 没有可用的 chan（不等，直接放弃）", clientID)
		// 官方在拿不到客户端 chan 时打的是这句 W（双空格），实测 tcp/http 隧道
		// 客户端离线时每来一条用户连接打一行；终端/屏幕流（sc.Type 非空）不打。
		// udp/udp5 流官方不打这句（udp 只打 New udp connection，随后无 chan 就结束）；
		// tcp/socks5/http 离线客户端都会打。
		if sc.Type == "" && sc.ConnType != "udp" && sc.ConnType != "udp5" {
			logx.Warnf("get connection from client id %d  error the client %d is not connect", clientID, clientID)
		}
		return
	}
	defer sess.untake()

	// 和文件请求一样：先陪客户端把 ping 交换做完（应答 00/08），再开流。
	probe := 1500 * time.Millisecond
	if v := os.Getenv("VSPINGPROBE"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n > 0 {
			probe = time.Duration(n) * time.Microsecond
		}
	}
	if !sess.sawPing.Load() && !sess.waitPingSwap(probe) {
		logx.Debugf("隧道: ping 交换没完成，放弃本条")
		return
	}
	// 实测：role 之后 1~2ms 就发 06，客户端多半不理；而一条在 role+1.47s 才发 06 的
	// 连接，01 立刻回来了。所以开流前先等一段（VSTUNDELAY 毫秒，默认 400）。
	if n := envMs("VSTUNDELAY", 400); n > 0 {
		if d := time.Until(sess.roleAt.Add(time.Duration(n) * time.Millisecond)); d > 0 {
			time.Sleep(d)
		}
	}
	ch := sess.nextChannel()
	if err := sess.ctl(ctlOpenChan, ch, nil); err != nil {
		logx.Debugf("隧道: 发 06 失败(role+%v): %v", time.Since(sess.roleAt).Round(100*time.Microsecond), err)
		return
	}
	logx.Debugf("隧道: 已发 06 (role+%v)", time.Since(sess.roleAt).Round(100*time.Microsecond))
	// 和请求路径保持一致：06 之后补一帧窗口上报（05），官方顺序是 06 → 05 → 01 → 03。
	if os.Getenv("VSOPENACK") != "0" {
		if err := sess.ack(ch, 0); err != nil {
			logx.Debugf("隧道: 发 05(窗口) 失败(role+%v): %v", time.Since(sess.roleAt).Round(100*time.Microsecond), err)
			return
		}
	}
	if err := sess.waitOpen(ch); err != nil {
		logx.Debugf("隧道: 流 %d 开流失败(role+%v): %v", ch, time.Since(sess.roleAt).Round(100*time.Microsecond), err)
		return
	}
	logx.Debugf("隧道: 开流成功 (role+%v)", time.Since(sess.roleAt).Round(100*time.Microsecond))
	js, _ := json.Marshal(cfg)
	logx.Debugf("流 %d 参数帧(role+%v): %s", ch, time.Since(sess.roleAt).Round(100*time.Microsecond), js)
	if err := sess.sendPayload(ch, js, false); err != nil {
		// 流已经开出来了（收到过 01），失败也要补一帧 07 让客户端把流收回。
		_ = sess.ctl(ctlClose, ch, nil)
		return
	}
	if sc.OnOpen != nil {
		sc.OnOpen()
	}

	done := make(chan struct{})
	// peerGone：客户端先关流时由读循环置位，写协程就不要再补一个 07
	// （官方实测：客户端 07 → 服务端 07 只隔 0.4ms，正好一条）。
	var peerGone atomic.Bool
	var closeSent atomic.Bool
	// 一条流只发一次 07：用户侧断开时写协程和主循环原来都会补 07，客户端收到
	// 同一流两帧 07 后不再响应后续 06（高延迟下复现：屏幕 WS 关闭后下一条文件
	// 请求等 10s 开流确认超时，chan 被判死）。
	closeStream := func() {
		if closeSent.CompareAndSwap(false, true) {
			// 屏幕流收尾：先给客户端补一条前端离开控制 {"type":"10"}，让官方
			// 客户端及时释放屏幕采集/按住的按键，再发 07 关流。浏览器崩溃或
			// 旧页面未发送 type10 时，仅靠 07 可能让客户端的屏幕采集协程挂在
			// 原流上，导致同一客户端后续屏幕流拿不到画面（直到 chan 重连）。
			if sc.ConnType == "screen" {
				_ = sess.sendRaw(ch, []byte(`{"type":"10"}`))
			}
			_ = sess.ctl(ctlClose, ch, nil)
		}
	}
	// 用户 → 客户端：切成 4081 一片的裸数据帧。
	go func() {
		defer close(done)
		// 写协程无论是用户侧 EOF 还是发送失败退出，只要客户端还没主动关流，
		// 就补且只补一帧 07（closeStream 用 CAS 保证唯一）。
		defer func() {
			if !peerGone.Load() {
				closeStream()
			}
		}()
		buf := make([]byte, chanChunk)
		for {
			n, err := rw.Read(buf)
			if n > 0 {
				if e := sess.sendRaw(ch, buf[:n]); e != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	// 客户端 → 用户：读到裸数据就往用户那边写，顺带回 05 流控。
	var pending []byte // 04（还有后续）帧攒到这里，收到 03 才写给用户侧
	for {
		// 用户那边断开（done 关闭）之后要尽快退出、把 chan 还回去，否则这条 chan
		// 一直被 take 住，后续请求全被判成 "connection error"（离线）—— 第 31 轮
		// 隧道用例跑完紧跟着的 downloadtooss 就是这么失败的。
		// 所以读客户端这边改成 200ms 短超时轮询 done，而不是一次阻塞 2 分钟。
		select {
		case <-done:
			return
		default:
		}
		_ = sess.c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		pt, err := sess.rd()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			// 别无限等写协程：它还阻塞在 rw.Read（用户侧没数据就一直等），
			// ServeStream 不返回 -> take 永不释放 -> chan 被永久占住。
			select {
			case <-done:
			case <-time.After(50 * time.Millisecond):
			}
			return
		}
		if len(pt) == 7 && (pt[0] == ctlRespData || pt[0] == ctlReqData) {
			n := binary.LittleEndian.Uint16(pt[5:7])
			// 已经读掉 7 字节帧头，就必须把载荷整帧读完才能把读权交回 loop：
			// 否则用户侧（WS）断开时正好卡在 200ms 超时，loop 会把剩下的裸载荷
			// 当成新的控制帧头喂给 roleFeed，直接 `role: bad frame` 把 chan 打死
			// （高延迟下 4085 字节载荷常晚于 200ms 到达，实测屏幕流断开后必现）。
			var frame []byte
			var doneAt time.Time
			for {
				var e error
				frame, e = sess.rd()
				if e == nil {
					break
				}
				var ne net.Error
				if errors.As(e, &ne) && ne.Timeout() {
					if doneAt.IsZero() {
						select {
						case <-done:
							doneAt = time.Now()
						default:
						}
					} else if time.Since(doneAt) > 3*time.Second {
						// 半帧悬着无法安全交还读权：断开整条 chan 让客户端重连。
						_ = sess.c.Close()
						return
					}
					_ = sess.c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
					continue
				}
				closeStream()
				_ = sess.c.Close()
				return
			}
			if int(n) != len(frame) {
				continue
			}
			// 合并已经到达的后续帧再写一次：官方是 io.Copy 那种大缓冲写法，
			// 客户端紧挨着发来的两帧（VS-TERM-OK 12B + 提示符 32B）会合成一条
			// 44 字节的 WS 消息；原来一帧一条消息，wsprobe 里对不上。
			data := frame
			delta := uint32(len(frame))
			// 第 74 轮实测（fakeclient 回显隧道/终端数据打官方 8083）：
			//   客户端回 **04**（"还有后续"）时官方**不往用户侧写**（用户 recv 超时），
			//   只有收到 **03**（末片）才把攒下的数据一次性写出去（FCECHO3=1 回 03，
			//   官方立刻把 12 字节转发出来）。原来我们 04/03 都直接写。
			last := pt[0] == ctlReqData
			// 先等最多 2ms 看下一帧是否紧跟着到（官方是 io.Copy 大缓冲，
			// 两帧挨得近就被合成一条 WS 消息；实测客户端两帧相距 0.1~1ms）。
			if sess.cd != nil && sess.cd.plain {
				if sess.r.Buffered() < 7 && !(sess.fr != nil && sess.fr.pending()) {
					_ = sess.c.SetReadDeadline(time.Now().Add(time.Duration(envMs("VSCOALESCE", 2)) * time.Millisecond))
					_, _ = sess.r.Peek(7)
				}
				_ = sess.c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
				for len(data) < 32<<10 && sess.r.Buffered() >= 7 {
					hdr, err := sess.r.Peek(7)
					if err != nil || (hdr[0] != ctlRespData && hdr[0] != ctlReqData) ||
						binary.LittleEndian.Uint32(hdr[1:5]) != ch {
						break
					}
					n2 := int(binary.LittleEndian.Uint16(hdr[5:7]))
					if sess.r.Buffered() < 7+n2 {
						break // 后一帧还没到齐，留给下一轮，别把这 7 字节吃掉
					}
					_, _ = sess.r.Discard(7)
					more := make([]byte, n2)
					if _, err := io.ReadFull(sess.r, more); err != nil {
						break
					}
					data = append(data, more...)
					delta += uint32(n2)
					if hdr[0] == ctlReqData {
						last = true
					}
				}
			}
			pending = append(pending, data...)
			if !last {
				// 04 = 还有后续：攒着，等 03 再一起写（与官方一致）。
				_ = sess.ack(ch, delta)
				continue
			}
			if _, err := rw.Write(pending); err != nil {
				closeStream()
				select {
				case <-done:
				case <-time.After(50 * time.Millisecond):
				}
				return
			}
			pending = pending[:0]
			_ = sess.ack(ch, delta)
			continue
		}
		if len(pt) == 13 && pt[0] == ctlAck {
			continue
		}
		if len(pt) == 5 && pt[0] == ctlClose {
			// 客户端主动关流：屏幕流在无显示环境就是这样——收到 cfg 立刻发 07。
			// 官方实测（抓包 sc1）：C 07 @2326.8ms → S 07 @2327.2ms → WS 立刻 EOF(1ms)。
			// 这里**必须**直接返回：用户侧（WebSocket）不会自己关，"<-done" 会一直等下去。
			peerGone.Store(true)
			closeStream()
			return
		}
		if len(pt) == 7 && binary.LittleEndian.Uint32(pt[1:5]) == 0xffffffff {
			sess.control(pt)
			continue
		}
	}
}

// sendRaw 发一片裸数据（隧道/上传用，不带长度前缀也不带 ->|）。
func (s *session) sendRaw(ch uint32, data []byte) error {
	hdr := make([]byte, 7)
	hdr[0] = ctlReqData
	binary.LittleEndian.PutUint32(hdr[1:5], ch)
	binary.LittleEndian.PutUint16(hdr[5:7], uint16(len(data)))
	if err := s.send(hdr); err != nil {
		return err
	}
	return s.send(data)
}

// waitTunnelChan 等一条可以独占的 chan 连接。
func (s *Server) waitTunnelChan(id int, d time.Duration) *session {
	dl := time.Now().Add(d)
	start := time.Now()
	for {
		busy := false
		for _, sess := range s.channels(id) {
			// 只认"最近 ping 过"的 chan：客户端关连接后我们可能还没来得及发现。
			// 原来这个窗口是 3s，可客户端 ping 间隔由监听器配置（PingInterval=30s），
			// 于是 3s 之后所有 chan 都被滤掉 → 隧道流 300ms 等不到 chan 直接放弃
			// （第 57 轮 soak：term 21 笔里失败 6 笔）。放宽到 60s（= chan 的 TTL）后
			// 45s soak 447/0、term 21/0。
			if t := sess.pingAt.Load(); t != 0 {
				if time.Since(time.Unix(0, t)) > time.Duration(envMs("VSTUNPING", 60000))*time.Millisecond {
					continue
				}
			}
			if sess.closed() {
				continue
			}
			if !sess.taken.Load() {
				return sess
			}
			busy = true
		}
		// 有 chan 但被占着 → 立刻放弃。官方实录：两条屏幕流并发时，第二条在
		// 1ms 内就关掉（有可用 chan 时两条都是 2ms）。只有"一条 chan 都还没有"
		// 时才值得等它出现（客户端 ~10s 才挂一对 main+chan，e2e 的屏幕回显
		// 就是靠这个等待才过）。
		if busy && time.Since(start) > time.Duration(envMs("VSTUNBUSY", 300))*time.Millisecond {
			note := ""
			for _, sess := range s.channels(id) {
				if v := sess.takeNote.Load(); v != nil {
					note = v.(string)
				}
			}
			logx.Debugf("隧道: 客户端 %d 的 chan 被占 %v（占者 %s）", id, time.Since(start).Round(time.Millisecond), note)
			return nil
		}
		if time.Now().After(dl) {
			for _, sess := range s.channels(id) {
				age := "-"
				if t := sess.pingAt.Load(); t != 0 {
					age = time.Since(time.Unix(0, t)).Round(time.Millisecond).String()
				}
				logx.Debugf("隧道: 超时返回 nil，chan %v role=%s taken=%v pingAge=%s closed=%v",
					sess.c.RemoteAddr(), sess.roleNow(), sess.taken.Load(), age, sess.closed())
			}
			return nil
		}
		time.Sleep(2 * time.Millisecond)
	}
}
