package core

// 远端通道协议（/file/*、/terminal/*、/screen/* 等走的就是它）。
//
// 请求直接在一条 main/chan 连接上开"流"，不需要开通道握手。每片数据前面是
// 7 字节头，后面紧跟一帧密文：
//
//	S>C  03 <u32 流号> <u16 n> + 一帧          请求（03 = 最后一片）
//	S>C  04 <u32 流号> <u16 n> + 一帧          请求续片（后面还有）
//	C>S  04 <u32 流号> <u16 n> + 一帧          响应分片，还有后续
//	C>S  03 <u32 流号> <u16 n> + 一帧          响应最后一片
//	双方  05 <u32 流号> <u32 已收> <u32 窗口>    收了多少字节（窗口恒 191996）
//	任一方 07 <u32 流号>                       关流
//
// 分片载荷的布局：第一片最前面多一个 u32（本片数据长度），随后是 "->|"，
// 数据整体拼完后以 "|<-" 收尾——就是抓包里看到的包边。续片是裸数据。
//
// 控制帧很短，和 7 字节的延迟探测帧靠"流号是不是 0xffffffff"区分。

import (
	"encoding/binary"
	"errors"
	"os"
	"strconv"
	"time"

	"vshell/rebuild/internal/logx"
)

const (
	ctlOpen     = 0x01 // 客户端开流确认（5 字节：type + u32 流号）
	ctlOpenChan = 0x06 // 服务端请求开流（5 字节：type + u32 流号）
	ctlReqData  = 0x03 // 数据（最后一片）
	ctlRespData = 0x04 // 数据（后面还有）
	ctlAck      = 0x05 // 已收字节 + 窗口
	ctlClose    = 0x07 // 关流

	// 客户端每片就这么大（抓包里 4085 = 4 字节长度 + 4081 数据）。
	chanChunk = 4081

	// 原程序每条 05 帧后四个字节都是这个常数，看起来是窗口/上限，照抄。
	chanWindow = 191996

	bodyOpen  = "->|"
	bodyClose = "|<-"
)

// ErrOffline 客户端不在线（或连接断了）。
var ErrOffline = errors.New("connection error")

// nextChannel 取下一个流号。
func (s *session) nextChannel() uint32 {
	s.chmu.Lock()
	defer s.chmu.Unlock()
	// VSSTREAM=fix：每条 chan 上永远用 1 号流（官方请求全是 1 号流）。
	if os.Getenv("VSSTREAM") == "fix" {
		return 1
	}
	s.chanSeq++
	return s.chanSeq
}

// ctl 组装并发送一条控制帧（5 字节头 + 附加字段）。
func (s *session) ctl(typ byte, ch uint32, extra []byte) error {
	hdr := make([]byte, 5, 5+len(extra))
	hdr[0] = typ
	binary.LittleEndian.PutUint32(hdr[1:], ch)
	hdr = append(hdr, extra...)
	return s.send(hdr)
}

// ack 上报"已收多少字节"，窗口恒为 chanWindow。
func (s *session) ack(ch, recv uint32) error {
	var ex [8]byte
	binary.LittleEndian.PutUint32(ex[0:], recv)
	binary.LittleEndian.PutUint32(ex[4:], chanWindow)
	return s.ctl(ctlAck, ch, ex[:])
}

// waitOpen 等服务端报过窗口之后客户端回的 "01 <流号>" 开流确认。
//
// 抓包顺序是：S>C 05(窗口) → C>S 01 <流号> → S>C 03+数据。少了这一步，客户端
// 收到数据也不认，直接把这轮丢掉。
func (s *session) waitOpen(ch uint32) error {
	// 高延迟链路（Tailscale relay 实测 RTT ~370ms）下，服务端 06 发出后
	// 客户端 01 确认要等一个完整 RTT；原来 300ms 会在高延迟下必超时，且
	// 重试换流号后把上一条流的 01 当成新流确认（流号不校验），导致请求发到
	// 尚未打开的流上、整条 chan 后续所有请求都失败。这里改为默认等 10s
	// （高延迟/转发链路 RTT 可达数秒），严格匹配当前流号，期间迟到的其它流
	// 控制帧只忽略不消费业务状态。VSOPENWAIT 毫秒可覆盖。
	w := 10 * time.Second
	if v := os.Getenv("VSOPENWAIT"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n > 0 {
			w = time.Duration(n) * time.Millisecond
		}
	}
	dl := time.Now().Add(w)
	_ = s.c.SetReadDeadline(dl)
	defer s.restoreReqDeadline()
	for {
		pt, err := s.rd()
		if err != nil {
			return err
		}
		if len(pt) == 5 && pt[0] == ctlOpen {
			got := binary.LittleEndian.Uint32(pt[1:])
			if got == ch {
				return nil
			}
			logx.Debugf("流 %d 忽略迟到的开流确认 流=%d (role+%v)", ch, got, time.Since(s.roleAt).Round(100*time.Microsecond))
			continue
		}
		if len(pt) == 5 && pt[0] == ctlClose && binary.LittleEndian.Uint32(pt[1:]) == ch {
			return errors.New("流已被关闭")
		}
		if len(pt) == 7 && binary.LittleEndian.Uint32(pt[1:5]) == 0xffffffff {
			s.control(pt) // 期间可能有延迟探测，照常回
			continue
		}
		// 上一笔请求迟到的数据/窗口帧：直接忽略，不把它们当成当前流的状态。
		if len(pt) >= 5 && (pt[0] == ctlAck || pt[0] == ctlRespData || pt[0] == ctlReqData) {
			continue
		}
		_ = s.dispatch(pt)
	}
}

// sendData 把一段数据切成片发出去：前面各片用 04，最后一片用 03。
// sendData 发一块数据。
//
// 请求（markers=false）的载荷就是 [u32 长度][数据]，**没有** "->|"/"|<-"；
// 应答/上传（markers=true）才是 [u32 长度]["->|"]数据["|<-"]。抓包实录：
//
//	S>C 03 <流> <u16 185> + [b5000000][{"ConnType":"v",...}]   ← 请求
//	C>S 04 <流> <u16 4085> + [8a660000][->|]A.txt	...[        ← 应答
func (s *session) sendData(ch uint32, data []byte) error { return s.sendPayload(ch, data, true) }

func (s *session) sendPayload(ch uint32, data []byte, markers bool) error {
	buf := make([]byte, 0, len(data)+len(bodyOpen)+len(bodyClose)+4)
	buf = append(buf, 0, 0, 0, 0) // 长度占位，切完再填
	if markers {
		buf = append(buf, bodyOpen...)
	}
	buf = append(buf, data...)
	if markers {
		buf = append(buf, bodyClose...)
	}
	binary.LittleEndian.PutUint32(buf, uint32(len(data)))

	// 窗口流控：客户端每条 chan 的接收窗口恒为窗口帧里报的 191996 字节。发超了
	// 还不等它的 05 上报，它会**直接关掉整条 chan**——实测 1MB 的 edit 请求只在
	// 服务端写出 76 帧之后就来 EOF，紧接着 cat/downloadtoserver 5 秒都拿不到 chan。
	// 官方服务端在发请求时确实会读这些 05（抓包 up1 里 C 侧的 41 字节 05 与 S 侧的
	// 数据帧交错出现）。
	// 攒批：把一个窗口（191996 字节）内的所有帧攒起来一次 write 推出去。官方就是
	// 几笔大 write 推完大片数据；按片两笔一写时客户端会在大请求之后就"聋"掉
	// （实测 131072 的请求之后同一条 chan 不再应答，攒批之后这个阈值翻了一倍多）。
	// 窗口账用 int64：复用同一条流时对方的累计值可能大于本轮的已发量，
	// uint32 相减会回绕成 4e9，然后每片都进 waitAck。
	var sent, acked int64
	for len(buf) > 0 {
		if sent-acked >= chanWindow {
			if !s.waitAck(&acked) {
				return errors.New("窗口等待超时")
			}
		}
		n := len(buf)
		// 每片明文对齐官方实测的 4085 字节（4 字节长度前缀 + 4081 数据）：抓包
		// up1 里上传 20KB 时服务端发的每片都是 4113 字节密文 = 12 nonce + 4085 明文
		// + 16 tag。原来按 4088 切，单片的请求没事，**跨片**的请求（>~1KB 的文件、
		// 大插件）客户端会直接 reset —— 实测 4KB/8KB/20KB 上传全失败。
		if n > chanChunk+4 {
			n = chanChunk + 4
		}
		part := buf[:n]
		buf = buf[n:]
		typ := byte(ctlRespData)
		if len(buf) == 0 {
			typ = ctlReqData
		}
		var ln [2]byte
		binary.LittleEndian.PutUint16(ln[:], uint16(len(part)))
		hdr := make([]byte, 5, 7)
		hdr[0] = typ
		binary.LittleEndian.PutUint32(hdr[1:], ch)
		hdr = append(hdr, ln[:]...)
		// 一片 = 控制头 + 数据，合成**一次 write**（官方就是几笔写推完一片；
		// 每片两笔写过时客户端在大请求之后会"聋"，合并之后阈值从 64KB 提到 180KB）。
		if err := s.sendOne(hdr, part); err != nil {
			return err
		}
		sent += int64(len(part))
	}
	return nil
}

// restoreReqDeadline 恢复"等响应"阶段的读超时：第 73 轮实测官方没有服务端超时
// （客户端不回就一直等到它断开），所以默认清成 0（=阻塞）；VSREQTIMEOUT 秒可覆盖。
func (s *session) restoreReqDeadline() {
	if v := os.Getenv("VSREQTIMEOUT"); v != "" {
		if k, e := strconv.Atoi(v); e == nil && k > 0 {
			_ = s.c.SetReadDeadline(time.Now().Add(time.Duration(k) * time.Second))
			return
		}
	}
	_ = s.c.SetReadDeadline(time.Time{})
}

// waitAck 读帧直到拿到一条 05（对方上报已收字节）。期间收到的 ping 之类就地应答。
func (s *session) waitAck(acked *int64) bool {
	// 大块数据在慢链路（Tailscale relay）上回窗口确认可能超过 3s；
	// 只有真正等不到窗口时才失败，避免大文件写入误报。
	dl := time.Now().Add(15 * time.Second)
	// 出去的时候恢复请求阶段的读超时（第 73 轮起默认是"不设超时"，见
	// restoreReqDeadline / remote.go 的注释）。
	defer s.restoreReqDeadline()
	for {
		remain := time.Until(dl)
		if remain <= 0 {
			return false
		}
		_ = s.c.SetReadDeadline(time.Now().Add(remain))
		pt, err := s.rd()
		if err != nil {
			return false
		}
		if len(pt) == 13 && pt[0] == ctlAck {
			v := int64(binary.LittleEndian.Uint32(pt[5:9]))
			logx.Debugf("窗口上报 流=%d 对方已收=%d 窗口=%d",
				binary.LittleEndian.Uint32(pt[1:5]), v, binary.LittleEndian.Uint32(pt[9:13]))
			// 客户端的"已收"字段不是单调累计的（实测同一流上会出现
			// 61275 → 40850 → 0 → 4085 → 0 … 的乱序/重复值），所以不能用
			// "只接受更大的值"来过滤，否则会把后面所有上报都当陈旧值丢掉而死等。
			*acked = v
			return true
		}
		if len(pt) == 5 && pt[0] == ctlClose {
			return false
		}
		if len(pt) == 7 && binary.LittleEndian.Uint32(pt[1:5]) == 0xffffffff {
			s.control(pt)
			continue
		}
		_ = s.dispatch(pt)
	}
}

// waitPingSwap 陪客户端把 ping 交换做完：读到它的 08 回显就返回（超时也返回）。
// 期间每收到一个 00 立刻用 00+08 应答。
func (s *session) waitPingSwap(d time.Duration) bool {
	// session 自己的读循环可能在我们 take 之前就把 ping 吃掉并应答了，
	// 所以先看标记：见过 ping 就说明这条 chan 是好的。
	saw := s.sawPing.Load()
	dl := time.Now().Add(d)
	for {
		remain := time.Until(dl)
		if remain <= 0 {
			return saw
		}
		_ = s.c.SetReadDeadline(time.Now().Add(remain))
		pt, err := s.rd()
		if err != nil {
			_ = s.c.SetReadDeadline(time.Time{})
			return saw
		}
		if len(pt) == 7 && binary.LittleEndian.Uint32(pt[1:5]) == 0xffffffff {
			saw = true
			done := pt[0] == pongType
			s.control(pt)
			if done {
				_ = s.c.SetReadDeadline(time.Time{})
				return saw
			}
		}
	}
}

// errDeadChan 表示这条 chan 是"出生即死"那种：role 之后连 ping 都不发就关。
var errDeadChan = errors.New("dead chan")

// sendReqOne 把请求首片（03 控制头 + [u32 长度][JSON]）合并成一次 write。
func (s *session) sendReqOne(ch uint32, data []byte) error {
	body := make([]byte, 4+len(data))
	binary.LittleEndian.PutUint32(body, uint32(len(data)))
	copy(body[4:], data)
	hdr := make([]byte, 7)
	hdr[0] = ctlReqData
	binary.LittleEndian.PutUint32(hdr[1:5], ch)
	binary.LittleEndian.PutUint16(hdr[5:7], uint16(len(body)))
	hb, err := s.cd.encode(hdr)
	if err != nil {
		return err
	}
	bb, err := s.cd.encode(body)
	if err != nil {
		return err
	}
	s.sent.Add(2)
	capSend(s, hdr)
	capSend(s, body)
	// VSREQSPLIT=1：头帧和载荷帧分两笔写（官方 strace 里服务端写普通帧就是两笔，
	// 只有控制帧才是"一次 read 一整组"；这里用来验证客户端对 03 的收法）。
	if os.Getenv("VSREQSPLIT") == "1" {
		if err := s.rawWrite(hb); err != nil {
			return err
		}
		return s.rawWrite(bb)
	}
	err = s.rawWrite(append(hb, bb...))
	return err
}

// sendAll 把"06 开流 + 请求首片"拼成一次 write 发出去。
func (s *session) sendAll(ch uint32, data []byte) error {
	open := make([]byte, 5)
	open[0] = ctlOpenChan
	binary.LittleEndian.PutUint32(open[1:], ch)
	ob, err := s.cd.encode(open)
	if err != nil {
		return err
	}
	// 请求载荷：[u32 长度][JSON]
	body := make([]byte, 4+len(data))
	binary.LittleEndian.PutUint32(body, uint32(len(data)))
	copy(body[4:], data)
	hdr := make([]byte, 7)
	hdr[0] = ctlReqData
	binary.LittleEndian.PutUint32(hdr[1:5], ch)
	binary.LittleEndian.PutUint16(hdr[5:7], uint16(len(body)))
	hb, err := s.cd.encode(hdr)
	if err != nil {
		return err
	}
	bb, err := s.cd.encode(body)
	if err != nil {
		return err
	}
	s.sent.Add(3)
	capSend(s, open)
	capSend(s, hdr)
	capSend(s, body)
	err = s.rawWrite(append(append(ob, hb...), bb...))
	return err
}

// runRequest 在已握手的连接上发一次请求并收完整响应体。
func (s *session) runRequest(req, body []byte) ([]byte, error) {
	ch := s.nextChannel()
	// ① 官方实录：请求一到就发 06，**不等** role 之后的时间窗（conn-03 里 06
	//    出现在 role+1269ms，正是请求到达的那一刻）。原来的 400ms 默认值是
	//    nonce 方向位 bug 时期的老经验（那时客户端有一半的帧解不开，早发的 06
	//    常常被丢掉），修好 nonce 之后不再需要。VSTUNDELAY 毫秒（默认 0）。
	// VSPING=20 时改成"等 tick"：官方是 ticker 那一笔里连发 00 → 08 → 06，
	// 所以请求的 06 必须跟在 tick 后面，不能自己定时。
	if os.Getenv("VSPING") == "21" {
		// 21 档：完全照官方实录的**顺序**走，而且由请求路径自己驱动（不用 ticker）：
		//   ① role+400ms 发 00（服务端时间）
		//   ② 读 socket 等客户端回 08（回显我们的时间）——它收到 00 才会回
		//   ③ 收到之后立刻发 08（回显客户端当初 ping 的时间）
		//   ④ 紧接着发 06 开 1 号流
		// 官方抓包就是这个顺序：00 → 客户端 08 → 服务端 08 → 06，四条一环扣一环。
		// 之前的档位都是"00 和 08 一起发"，09 响的是客户端还没回显就收到了 pong。
		s.waitPingSwap(5 * time.Millisecond)
		if n := envMs("VSTUNDELAY", 400); n > 0 {
			if d := time.Until(s.roleAt.Add(time.Duration(n) * time.Millisecond)); d > 0 {
				time.Sleep(d)
			}
		}
		srv := []byte(formatPingTime(time.Now()))
		if err := s.sendCtl(pingType, srv); err != nil {
			return nil, err
		}
		// 等客户端回显（最多 VSTICKGAP 毫秒，默认 8ms）。
		sawEcho := false
		dl := time.Now().Add(time.Duration(envMs("VSTICKGAP", 8)) * time.Millisecond)
		for !sawEcho {
			if time.Until(dl) <= 0 {
				break
			}
			_ = s.c.SetReadDeadline(dl)
			pt, err := s.rd()
			_ = s.c.SetReadDeadline(time.Time{})
			if err != nil {
				break
			}
			if len(pt) == 7 && binary.LittleEndian.Uint32(pt[1:5]) == 0xffffffff {
				if pt[0] == pongType {
					sawEcho = true
				}
				s.control(pt)
				continue
			}
			_ = s.dispatch(pt)
		}
		s.pendMu.Lock()
		pend := s.pendPing
		s.pendPing = nil
		s.pendMu.Unlock()
		if pend == nil {
			pend = s.lastPing
		}
		if pend != nil {
			if err := s.sendCtl(pongType, pend); err != nil {
				return nil, err
			}
		}
		logx.Debugf("流 %d 21档 00→回显(%v)→08→06 (role+%v)", ch, sawEcho,
			time.Since(s.roleAt).Round(100*time.Microsecond))
		if err := s.ctl(ctlOpenChan, ch, nil); err != nil {
			return nil, err
		}
		if err := s.waitOpen(ch); err != nil {
			logx.Debugf("流 %d 等开流确认失败: %v", ch, err)
			return nil, err
		}
		logx.Debugf("流 %d 开流成功 (role+%v)", ch, time.Since(s.roleAt).Round(100*time.Microsecond))
		if err := s.sendPayload(ch, req, false); err != nil {
			return nil, err
		}
		logx.Debugf("流 %d 请求已发 (role+%v)", ch, time.Since(s.roleAt).Round(100*time.Microsecond))
	} else if os.Getenv("VSPING") == "20" {
		// 客户端在 role 之后 0.3ms 就发 ping。必须**现在**把它读进来（control
		// 在 20 档只登记不回复），否则 ticker 那一笔只能发出 00、发不出 08，
		// 客户端的 ping 永远等不到 pong —— 它会在收到我们的 06 之后直接关连接。
		s.waitPingSwap(5 * time.Millisecond)
		select {
		case <-s.tickC:
		case <-time.After(1500 * time.Millisecond):
		case <-s.done:
			return nil, errDeadChan
		}
	} else if n := envMs("VSTUNDELAY", 0); n > 0 {
		if d := time.Until(s.roleAt.Add(time.Duration(n) * time.Millisecond)); d > 0 {
			time.Sleep(d)
		}
	}
	// ① 先陪客户端把 ping 交换做完：role 之后约 3ms 它会发 00+时间戳，我们回
	//    00（服务端时间）+ 08（把它的时间原样送回），它再回 08 表示结束。
	//    连 ping 都不发的就是"出生即死"那种 chan，立刻放弃（errDeadChan）。
	// 默认给 250ms 等客户端 ping（高延迟或角色刚建立时的竞态），不要用 8µs
	// 一瞬就判死；VSPINGPROBE 仍以微秒覆盖。
	probe := 1500 * time.Millisecond
	if v := os.Getenv("VSPINGPROBE"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n > 0 {
			probe = time.Duration(n) * time.Microsecond
		}
	}
	// 如果 session 自己的读循环已经应答过 ping（sawPing），说明 ping 交换很可能已经
	// 完成，这时不要再等——好 chan 只有 1~2ms 寿命，多等 1ms 就没了。
	if !s.preOpen {
		// VSNOSKIP=1：不管有没有见过 ping，都老老实实等交换做完再发 06。
		if os.Getenv("VSNOSKIP") == "1" || !s.sawPing.Load() {
			if !s.waitPingSwap(probe) {
				return nil, errDeadChan
			}
		}
	}
	// 预开过 1 号流就复用它（默认开；VSPREUSE=0 回到"再发一次 06"）。
	// 官方抓包里 06 后面紧跟一个 **05（窗口上报）**，然后客户端才回 01，再才是 03。
	// 我们原来只发 06 就等 01 —— 01 也能等到，但请求一发出去客户端就 reset
	// （第 31 轮：开流成功 role+408.8ms → 请求已发 408.9ms → connection reset）。
	// 补上这一帧，默认开，VSOPENACK=0 回退。
	openAck := os.Getenv("VSOPENACK") != "0"
	reuse := s.preOpen && os.Getenv("VSPREUSE") != "0"
	s.preOpen = false
	// ② 官方顺序：06 开流 → 等 01（客户端接受）→ 03 请求。
	//    VSPIPE=1 可以省掉等 01（06/03 一次 write），但实测走官方顺序才稳定出响应。
	if os.Getenv("VSSHOT") == "2" {
		// 连发档（battery）：客户端只有 350~500ms 这么窄的一段肯接受 06，而且每条
		// chan 的位置还不一样。这里不赌单点，改成从 role+320ms 起每 12ms 发一个
		// 06（流号 1,3,5,…），同时读 socket —— 哪个流号先被 `01` 确认就用哪个发
		// 请求。密度比"霰弹"高一个数量级，命中率才有统计意义。
		start := envMs("VSBATSTART", 320)
		step := envMs("VSBATSTEP", 12)
		shots := envMs("VSBATN", 16)
		if d := time.Until(s.roleAt.Add(time.Duration(start) * time.Millisecond)); d > 0 {
			time.Sleep(d)
		}
		base := s.roleAt
		go func() {
			for i := 0; i < shots; i++ {
				if d := time.Until(base.Add(time.Duration(start+i*step) * time.Millisecond)); d > 0 {
					time.Sleep(d)
				}
				if s.closed() {
					return
				}
				_ = s.ctl(ctlOpenChan, uint32(1+2*i), nil)
			}
		}()
		// 读：等第一个 `01`（或 400ms 超时）。
		okCh := uint32(0)
		dl := time.Now().Add(time.Duration(envMs("VSBATWAIT", 400)) * time.Millisecond)
		for okCh == 0 && time.Now().Before(dl) {
			_ = s.c.SetReadDeadline(dl)
			pt, err := s.rd()
			_ = s.c.SetReadDeadline(time.Time{})
			if err != nil {
				break
			}
			if len(pt) == 5 && pt[0] == ctlOpen {
				okCh = binary.LittleEndian.Uint32(pt[1:])
				break
			}
			if len(pt) == 7 && binary.LittleEndian.Uint32(pt[1:5]) == 0xffffffff {
				s.control(pt)
				continue
			}
			_ = s.dispatch(pt)
		}
		if okCh == 0 {
			logx.Debugf("流 battery 全部未被确认 (role+%v)", time.Since(s.roleAt).Round(100*time.Microsecond))
			return nil, errDeadChan
		}
		ch = okCh
		logx.Debugf("流 %d battery 命中 (role+%v)", ch, time.Since(s.roleAt).Round(100*time.Microsecond))
		if err := s.sendPayload(ch, req, false); err != nil {
			return nil, err
		}
		logx.Debugf("流 %d 请求已发 (role+%v)", ch, time.Since(s.roleAt).Round(100*time.Microsecond))
	} else if os.Getenv("VSSHOT") == "1" {
		// 霰弹档：客户端的"可写窗口"只有 300~500ms 这么窄，而且每条 chan 的窗口
		// 位置还不一样。与其赌一个时刻，不如在窗口里打几发：不同时刻 + 不同流号
		// 各发一个 06，哪一发先被 `01` 确认就用哪一发发请求。
		delay := []int{280, 340, 400, 460}
		okCh := ch
		got := false
		for i, ms := range delay {
			c := uint32(1 + 2*i)
			if d := time.Until(s.roleAt.Add(time.Duration(ms) * time.Millisecond)); d > 0 {
				time.Sleep(d)
			}
			if err := s.ctl(ctlOpenChan, c, nil); err != nil {
				break
			}
			if err := s.waitOpen(c); err == nil {
				okCh, got = c, true
				logx.Debugf("流 %d 霰弹命中 (第 %d 发, role+%v)", c, i+1, time.Since(s.roleAt).Round(100*time.Microsecond))
				break
			}
			logx.Debugf("流 %d 霰弹第 %d 发未被确认 (role+%v)", c, i+1, time.Since(s.roleAt).Round(100*time.Microsecond))
		}
		if !got {
			return nil, errDeadChan
		}
		ch = okCh
		if err := s.sendPayload(ch, req, false); err != nil {
			return nil, err
		}
		logx.Debugf("流 %d 请求已发 (role+%v)", ch, time.Since(s.roleAt).Round(100*time.Microsecond))
	} else if reuse {
		// VSPREUSE=1：role 时已经发过 06 开好 1 号流（VSPREOPEN=post），这里不再
		// 重复开流，直接把 03 请求发上去。重复的 06 会把客户端刚建好的流状态打乱。
		if err := s.sendPayload(ch, req, false); err != nil {
			return nil, err
		}
	} else if os.Getenv("VSPIPE") != "1" {
		// 官方顺序：06 →（05 窗口）→ 等 01。
		// 等不到 01 时**换一个流号再发一次 06**：实测 300ms 内没等到 01 的 chan
		// 并不是死的，紧接着下一笔请求在同一 chan 上就成功了（第 57 轮日志：
		// 42.454 流 158 等开流确认失败 → 42.860 又有 ctl 回应）。重试最多 3 次，
		// 3×300ms 仍在整次请求 3s 的预算内。
		var openErr error
		// 高延迟链路下 06 的确认本来就要一个 RTT，不再 300ms 一次换流号猛重试
		// （换流号会让迟到的旧 01 与新流错位，客户端也会被连续 06 打乱状态）。
		// 默认只发一次、等 waitOpen 的 10s；需要旧行为可用 VSOPENTRY 覆盖次数。
		attempts := 1
		if v := os.Getenv("VSOPENTRY"); v != "" {
			if n, e := strconv.Atoi(v); e == nil && n > 0 {
				attempts = n
			}
		}
		for attempt := 0; attempt < attempts; attempt++ {
			if err := s.ctl(ctlOpenChan, ch, nil); err != nil {
				logx.Debugf("流 %d 发 06 失败(role+%v): %v", ch, time.Since(s.roleAt).Round(100*time.Microsecond), err)
				return nil, err
			}
			if openAck {
				// 05 = "我已收 0 字节 / 窗口 chanWindow"。官方在 06 之后、01 之前发它。
				if err := s.ack(ch, 0); err != nil {
					logx.Debugf("流 %d 发 05(窗口) 失败(role+%v): %v", ch, time.Since(s.roleAt).Round(100*time.Microsecond), err)
					return nil, err
				}
			}
			if openErr = s.waitOpen(ch); openErr == nil {
				break
			}
			logx.Debugf("流 %d 等开流确认失败(第 %d 次): %v", ch, attempt+1, openErr)
			if attempt+1 < attempts {
				ch = s.nextChannel()
			}
		}
		if openErr != nil {
			// 等不到确认说明这条 chan 的流状态已经坏了：返回可丢弃标记，让
			// Request 关掉它并等客户端补一条新 chan，而不是把同一条死 chan 留在
			// 注册表里让后续所有请求都超时。
			return nil, errors.Join(errDeadChan, openErr)
		}
		logx.Debugf("流 %d 开流成功 (role+%v)", ch, time.Since(s.roleAt).Round(100*time.Microsecond))
		if err := s.sendPayload(ch, req, false); err != nil {
			return nil, err
		}
	} else {
		if err := s.sendAll(ch, req); err != nil {
			logx.Debugf("流 %d 发请求失败(role+%v): %v", ch, time.Since(s.roleAt).Round(100*time.Microsecond), err)
			return nil, err
		}
		if os.Getenv("VSDOUBLE") == "1" {
			// 06 和 03 一起发出去之后，客户端可能只吃了 06、把同一笔里的 03 丢掉
			// （第 31 轮 pi1：请求已发 → 收到 01 → 之后就再也没有下文，连接还活着）。
			// 等到 01 再补发一遍 03。
			_ = s.c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			for i := 0; i < 4; i++ {
				pt, err := s.rd()
				if err != nil {
					break
				}
				if len(pt) == 5 && pt[0] == ctlOpen {
					logx.Debugf("流 %d 收到 01，补发 03 (role+%v)", ch, time.Since(s.roleAt).Round(100*time.Microsecond))
					_ = s.sendPayload(ch, req, false)
					break
				}
				if len(pt) == 7 {
					s.control(pt)
				}
			}
			_ = s.c.SetReadDeadline(time.Time{})
		}
	}
	logx.Debugf("流 %d 请求已发 (role+%v)", ch, time.Since(s.roleAt).Round(100*time.Microsecond))
	if body != nil {
		if err := s.sendPayload(ch, body, true); err != nil {
			return nil, err
		}
	}

	var out []byte
	var recv uint32
	var total int // 首片 u32 里声明的正文长度（0 = 没读到）
	first := true
	last := false // 收到过末片（03）
	// done 收尾：按声明的正文长度截断。原来靠"尾部是 |<- 就砍掉 3 字节"，
	// 二进制内容（cat）恰好以 |<- 结尾就会被截断。
	trim := func(b []byte) []byte {
		if total > 0 && len(b) >= total {
			return b[:total]
		}
		if len(b) >= len(bodyClose) && string(b[len(b)-len(bodyClose):]) == bodyClose {
			return b[:len(b)-len(bodyClose)]
		}
		return b
	}
	// 响应读取的空闲超时：客户端发截图首片可能要 30~60s，但任何阶段超过 90s
	// 没有任何帧就认为这批流已经死了，释放 chan 并让 Request 丢弃它重连；
	// 否则一个卡死的截图会永久独占整条 chan，后续所有文件/终端请求都失败。
	respIdle := 90 * time.Second
	if v := os.Getenv("VSRESPTIMEOUT"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n > 0 {
			respIdle = time.Duration(n) * time.Second
		}
	}
	for {
		_ = s.c.SetReadDeadline(time.Now().Add(respIdle))
		pt, err := s.rd()
		if err != nil {
			// 末片（03）之后客户端**直接关连接**，不发 07；这时我们手上已经是
			// 完整响应了，不能把 EOF 当失败返回（原来就是这样：响应明明收全了，
			// `file/ls` 仍然报 `本次失败: EOF`）。
			if last {
				logx.Debugf("流 %d 末片之后连接关闭（%v），响应 %d 字节按完整处理", ch, err, len(out))
				if os.Getenv("VSSTREAMCLOSE") == "1" {
					_ = s.ctl(ctlClose, ch, nil)
				}
				return trim(out), nil
			}
			// 第 73 轮实测：请求已经发出去、还没收到任何响应帧时客户端就断开 →
			// 官方当"空响应"返回（code=0 + 空 result），不是 connection error。
			// 之前这里返回 err，导致 ls/cat/shell 全变成 'connection error'。
			logx.Debugf("流 %d 读取失败: %v（无响应，按空响应处理）", ch, err)
			return trim(out), nil
		}
		logx.Debugf("流 %d 收帧 %d 字节 %x", ch, len(pt), pt[:min(len(pt), 6)])
		// 数据片：7 字节头 + 一帧
		if len(pt) == 7 && (pt[0] == ctlRespData || pt[0] == ctlReqData) {
			n := binary.LittleEndian.Uint16(pt[5:7])
			if s.isKCP && os.Getenv("VSKCPHDRACK") != "0" {
				// kcp 虚连接实测：客户端多片响应（04）写完 7 字节头之后就不动了，
				// 官方服务端也一样卡住（relay 抓包 C>S 7 0401000000f50f 之后没有下文）。
				// 收到头就先回一条 05（已收字节 + 窗口）试试能不能把它推下去。
				_ = s.ack(ch, recv)
			}
			frame, err := s.rd()
			if err != nil {
				return out, err
			}
			// 只要"声明长度==实际长度"就收；原来多要求 len(frame)>=4（为了读首片的
			// u32 长度），可后续分片可以是 1 字节（第 57 轮日志：`分片长度不符 1/1`
			// → 那 1 字节被丢掉 → 200000 字节的响应变 199999）。
			if int(n) != len(frame) || (first && len(frame) < 4) {
				logx.Debugf("流 %d 分片长度不符 %d/%d", ch, n, len(frame))
				continue
			}
			data := frame
			if first {
				total = int(binary.LittleEndian.Uint32(data[:4])) // 本片数据长度
				data = data[4:]
				if len(data) >= len(bodyOpen) && string(data[:len(bodyOpen)]) == bodyOpen {
					data = data[len(bodyOpen):]
				}
				first = false
			}
			out = append(out, data...)
			// recv 只累计**内容**字节（首片的 u32 长度头、"->|"、"|<-" 都不算）：
			// 按整帧载荷累计时会比客户端自己的账多 7 字节，跨窗口那一笔会错位，
			// 表现为大响应里偶尔少 1 个字节（1MB 的第 232838 字节处）。
			// 客户端流控的"已发"按数据片整帧长度计（含首片 4 字节长度与
			// "->|"/"|<-" 包边）；ack 的已收必须回同口径的整帧字节数。
			// 原来这里只加去掉包边后的 len(data)，比客户端少 7 字节：小响应
			// 无所谓，但截图这种 >192KB 的响应发到 46 片（窗口 191996 边界）
			// 后客户端认为还有未确认字节，永远停在窗口边界不再发下一片。
			recv += uint32(len(frame))
			// 末片（03）：客户端随后就关流
			if pt[0] == ctlReqData {
				last = true
				if os.Getenv("VSNOACK") != "1" {
					_ = s.ack(ch, recv)
				}
				// 第 72 轮实测（fakeclient 打官方 8083）：官方在收到末片、ack 之后
				// **紧接着发一条 07 关流**（`OPEN ch=1 → REQ → CLOSE ch=1`，2ms 内），
				// 我们原来从不发 07，客户端只能自己关。VSSTREAMCLOSE=0 可关。
				if os.Getenv("VSSTREAMCLOSE") != "0" {
					_ = s.ctl(ctlClose, ch, nil)
				}
				continue
			}
			// 响应分片必须 ack（05 <流> <已收> <窗口>）：
			//   - 24KB 以内的响应不 ack 也能收全（早先只测到这个量级，才误判成
			//     "官方服务端不 ack 响应"）；
			//   - 一旦响应超过 ~100KB（cat 128KB 是 535 个 245 字节的小帧），客户端
			//     发到一半就不再发，等我们的 05，我们等响应 → 双方互相等到超时，
			//     表现为 cat 128KB 必失败、且这条 chan 之后就"聋"了。
			// 开 ack 之后 64KB~256KB 全部 4~17ms 通过（官方 4~10ms）。
			// VSNOACK=1 关掉，保留给对照实验。
			if os.Getenv("VSNOACK") != "1" {
				if err := s.ack(ch, recv); err != nil {
					return out, err
				}
			}
			continue
		}
		// 05：对方报的已收字节，记下来就行
		if len(pt) == 13 && pt[0] == ctlAck {
			continue
		}
		// 07：关流
		if len(pt) == 5 && pt[0] == ctlClose {
			_ = s.ack(ch, recv)
			if os.Getenv("VSSTREAMCLOSE") == "1" {
				_ = s.ctl(ctlClose, ch, nil)
			}
			return trim(out), nil
		}
		if err := s.dispatch(pt); err != nil {
			return out, err
		}
	}
}

// envMs 读毫秒级环境变量，缺省时用 def。
func envMs(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, e := strconv.Atoi(v); e == nil {
			return n
		}
	}
	return def
}
