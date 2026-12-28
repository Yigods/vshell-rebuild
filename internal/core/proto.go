package core

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vshell/rebuild/internal/logx"
	"vshell/rebuild/internal/model"
	"vshell/rebuild/internal/stats"
)

// 协议常量（全部来自抓包，详见 tools/probe/index.md 里的记录）。
//
// 一次完整的接入（conf 连接）：
//
//	C>S  [u32 5]"4.9.3"                 版本握手
//	S>C  32 位十六进制会话密钥
//	C>S  32 位十六进制会话密钥（conf 连接上就是 md5hex(vkey)，其余连接随机）
//	S>C  "sucs"
//	C>S  "conf"                          ← 请求下发配置
//	S>C  \x01                            ← 应答
//	C>S  "conf"+[u32 len]+Client JSON    ← 客户端自报信息
//	S>C  \x01
//	S>C  16 位 VerifyKey                 ← 服务端分配的客户端标识
//
// 之后客户端会另开连接，握手后发 "main" 或 "chan" 表明用途；chan 连接上每 10 秒
// 发一次 7 字节头（类型+流号+长度）加一帧时间戳，用来测延迟。
const (
	ProtoVersion = "4.9.3"
	msgOK        = 0x01

	roleConf = "conf"
	roleMain = "main"
	roleChan = "chan"
	okFlag   = "sucs"

	pingType = 0x00 // 客户端 → 服务端：带自己的时间戳
	pongType = 0x08 // 服务端 → 客户端：带服务端时间戳，客户端原样回一次
)

func randRead(b []byte) (int, error) { return rand.Read(b) }

// newBufReader 统一的读缓冲大小。
func newBufReader(r io.Reader) *bufio.Reader { return bufio.NewReaderSize(r, 64<<10) }

// lnStub 是自发起会话时的占位监听器（远端请求不绑定端口）。
var lnStub = model.Listener{Id: -1}

// peer 是一个已登录客户端的运行态（对应一个 VerifyKey，可能有多条连接）。
//
// 客户端是"短连接轮询"的：它会反复新建连接来取配置/测延迟，所以离线判定要留
// 宽限（最后一个连接断掉后再等一会儿，期间有新连接就撤销）。
type peer struct {
	id     int
	key    string
	conns  int
	timer  *time.Timer
	ip     string    // 客户端 IP
	dial   string    // 客户端 IP:监听端口，远端请求要拨它
	salt   string    // 该监听器的 EncryptSalt
	vkey   string    // 该监听器的 Vkey（拨号时要拿它做凭据）
	zeroAt time.Time // 连接数掉到 0 的时刻（判断"是不是真的离线了"）
}

// Server 维护所有在线客户端。
type Server struct {
	mu       sync.Mutex
	all      []*session // 所有活着的连接（按接入顺序）
	sess     map[int][]*session
	ipOwner  map[string]int // 客户端 IP → 最近登记的客户端 Id
	clientIP map[int]string // 客户端 Id → 它的对端 IP（登记换号后仍能找回连接）
	peers    map[string]*peer
	gone     map[int]time.Time // 某客户端最后一条连接断掉的时刻（区分"离线"与"空窗"）
	sessKey  string            // 本进程固定（原程序也是这样：所有连接用同一个会话密钥）
	// 第 111 轮：官方「在线表」的清理是全局 10s 刻度（wpxBuzRJ.(*BruEKiL).Ping，
	// wEFzqB=10，进程启动即起）。刻度上两条路：连接已关 → 下一拍就摘；
	// 否则「未命中」计满 3 拍才摘。dead=被刻度摘掉的（算离线）、miss=未命中拍数。
	dead     map[int]bool
	miss     map[int]int
	online   map[int]bool   // 官方 I_zJsx 的镜像：刻度维护的在线集合（掉线要等下一拍才摘）
	lastMode map[int]string // 每个客户端最近一次连接用的传输模式（见 noteMode）
	repo     Repo
	// chanReady 在一条 chan 连接挂上来时收到信号，请求路径据此事件驱动等待，
	// 不再 2ms 一轮地空转轮询（轮询会把客户端拨号节奏拖慢 4 倍）。
	chanReady chan struct{}
	rev       map[int]*revState // 主动连接模式（/client/add）的反向拨号循环
	// clientNum 授权里的客户端数上限（beego 配置 clientNum，第 98 轮从二进制里解的
	// 字符串；实测容器里 = 99，改成 1 时能打出"超授权"支，见第 101 轮）。
	clientNum int
	// cfgGet 读 setting.conf 的内存视图（上线通知读钉钉/微信配置）。
	cfgGet func(string) string
	// rtAddr / rtLoc 是**进程内**的客户端在线信息（官方 DB 里 clients.Addr/Location
	// 保持客户端自报值不动：fakeclient 报空串、真客户端也报空串；/client/list、
	// /client/get 看到的是运行态表里的这两项，重连时由 main/chan 连接握手时的
	// 归属地查询结果覆盖，服务重启即清空）。
	rtAddr map[int]string
	rtLoc  map[int]string
	// pending 是"conf 已登记、等下一条 main 连接挂上时发上线通知"的标记。
	pending map[int]bool
}

// SetClientNum 设置授权客户端数上限（main 里用解析出来的 lic.ClientNum 调）。
func (s *Server) SetClientNum(n int) {
	s.mu.Lock()
	s.clientNum = n
	s.mu.Unlock()
}

func newServer() *Server {
	// 会话密钥不是随机的：就是 md5hex(版本号)，客户端会校验它。
	s := &Server{peers: map[string]*peer{}, gone: map[int]time.Time{}, sess: map[int][]*session{},
		ipOwner: map[string]int{}, clientIP: map[int]string{}, sessKey: md5hex(ProtoVersion),
		dead: map[int]bool{}, miss: map[int]int{}, online: map[int]bool{},
		rtAddr: map[int]string{}, rtLoc: map[int]string{}, pending: map[int]bool{},
		chanReady: make(chan struct{}, 1)}
	go s.onlineTicker()
	return s
}

func hex32(b []byte) string {
	const tab = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = tab[v>>4]
		out[i*2+1] = tab[v&0xf]
	}
	return string(out)
}

// ---- 会话 ----

type session struct {
	srv            *Server
	ln             *model.Listener
	c              net.Conn
	r              *bufio.Reader
	fr             *frameReader
	cd             *codec
	role           string       // 只在本连接自己的 goroutine 里读写（dispatch）
	roleA          atomic.Value // role 的原子镜像，给别的协程读（roleNow）
	verifyKey      string
	clientID       int
	clientKey      string // 客户端会话密钥（16 字节的 hex）
	endErr         string // 连接结束原因（EOF/reset = 客户端关，i/o timeout = 我们读超时）
	registered     bool
	chmu           sync.Mutex
	chanSeq        uint32
	reqMu          sync.Mutex
	wmu            sync.Mutex    // 保护整帧写（ticker 和读循环可能同时写）
	pendMu         sync.Mutex    // 保护 pendPing
	pendPing       []byte        // 待回显的客户端 ping 载荷（VSPING=20 延迟到 tick 上回）
	tickC          chan struct{} // 每个 tick 一次（VSPING=20 的请求路径按它对齐）
	lnID           int
	remoteIP       string
	born           time.Time
	lastPing       []byte
	preOpen        bool          // 实验：role 之后主动开过 1 号流
	sawPing        atomic.Bool   // 这条连接上见过客户端的 ping（chan 可用性的判据）
	pingAt         atomic.Int64  // 最近一次 ping 的 UnixNano（用于判断这条 chan 是不是"新鲜"）
	inAt           atomic.Int64  // 最近一次收到任意一帧的 UnixNano（在线表刻度用）
	taken          atomic.Bool   // 被请求/隧道独占（此时 loop 让出读权）
	parked         atomic.Bool   // loop 已经让出读权并挂在 release 上（take 等它，别抢读）
	takeNote       atomic.Value  // string 谁在什么时候 take 的（调试用）
	relMu          sync.Mutex    // 保护 release
	release        chan struct{} // 独占结束时通知 loop 退出
	roleAt         time.Time     // 收到 role 的时刻（chan 上 ping 交换要用它对齐）
	hsDone         time.Time
	got, sent      atomic.Int64  // 收到/发出的帧数（诊断用；两个协程都在加，必须原子）
	done           chan struct{} // 连接收掉时关闭
	doneOnce       sync.Once
	isKCP          bool   // kcp 虚连接：不做 AEAD，握手/分帧另走一套（见 kcpHandshake）
	mainBuf        []byte // 第 93 轮：main 连接的后续字节（[u32 len][消息体] 流）
	chanBuf        []byte // 第 93 轮：chan 连接的后续字节（7 字节帧头流）
	confAgain      bool   // 第 93 轮：conf 连接上又收到一条 "conf"（官方此时一关连接就退出）
	geoLoc         string // 本连接握手时查到的 IP 归属地（main/chan 挂上时写进运行态表）
	directResolved bool   // 握手密钥 md5(VerifyKey) 直接认出（区别于 IP 兜底/后续 repointIP）
}

// remoteIPOf 从 net.Conn 的 RemoteAddr 提取对端 IP。
// KCP/DNS(udp) 的 RemoteAddr 是 *net.UDPAddr，OSS 是 "ip:port" 形式的自定义 Addr；
// 原来只认 *net.TCPAddr，导致 kcp/dns/oss 连接的 remoteIP 为空 → /client/list 的
// Addr/Location 空、IP 归属表缺项（第 135 轮真 listen kcp 反连对拍暴露）。
func remoteIPOf(a net.Addr) string {
	if a == nil {
		return ""
	}
	switch v := a.(type) {
	case *net.TCPAddr:
		if v.IP != nil {
			return v.IP.String()
		}
	case *net.UDPAddr:
		if v.IP != nil {
			return v.IP.String()
		}
	}
	s := a.String()
	if s == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		return host
	}
	// 无端口的自定义地址（DNS 隧道的会话 id 等）：官方原样当远端地址用。
	return s
}

// serve 处理一条接入连接。返回后连接关闭。
func (s *Server) serve(ln *model.Listener, c net.Conn) {
	logx.Debugf("listener %d 接入 %v", ln.Id, c.RemoteAddr())
	cd, err := newCodec(ln.EncryptSalt)
	if err != nil {
		_ = c.Close()
		return
	}
	isKCP := ln.Mode == "kcp" || ln.Mode == "dns" || ln.Mode == "doh" || ln.Mode == "dot" || ln.Mode == "oss"
	if isKCP {
		// kcp 上跑的是「虚连接协议」：没有 AEAD 封装，也没有外层长度头。
		cd = newPlainCodec()
	}
	br := bufio.NewReaderSize(c, 64<<10)
	if !isKCP && s.tryServeStage(ln, c, br) {
		_ = c.Close()
		return
	}
	ss := &session{srv: s, ln: ln, c: c, r: br, cd: cd, done: make(chan struct{}), tickC: make(chan struct{}, 1), born: time.Now(), isKCP: isKCP}
	ss.fr = &frameReader{cd: cd, r: br}
	ss.remoteIP = remoteIPOf(c.RemoteAddr())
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

	_ = c.SetDeadline(time.Time{})
	if err := ss.handshake(); err != nil {
		logx.Debugf("listener %d 握手失败: %v", ln.Id, err)
		return
	}
	ss.loop()
}

// pingGap 是 ping 的两笔应答（08 回显、00 服务端时间）之间的间隔。
//
// 官方抓包里这两笔的间距在 0.1~0.7ms 之间波动（px2：08@9594.4、00@9595.1；
// ofs3：00@1266.9、08@1267.0），取中间值 700µs 作默认。背靠背写出（<0.1ms）
// 时客户端不回 `08+服务端时间`，chan 只活 125~169ms；留缝后 ~490ms。
// VSPINGGAP 可覆盖（µs）。
func pingGap() {
	n := 700
	if v := os.Getenv("VSPINGGAP"); v != "" {
		if x, err := strconv.Atoi(v); err == nil && x >= 0 {
			n = x
		}
	}
	if n > 0 {
		time.Sleep(time.Duration(n) * time.Microsecond)
	}
}

// sucsDelay 是"会话密钥发完到 sucs"的间隔。
//
// 官方服务端实测 110ms 左右（那 110ms 在查 IP 归属地）。这个值对 **chan 连接的
// 后续行为影响很大**：68ms 时客户端几乎不回开流确认，110ms 时能稳定收到 01
// （实测 22 条 chan / 6 次请求里第一次拿到 `01 01000000`）。VSSUCS 可覆盖。
func sucsDelay() time.Duration {
	if v := os.Getenv("VSSUCS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Millisecond
		}
	}
	// 官方实测（代理抓包，同一台机器）：会话密钥→sucs 的 101~106ms 全部花在
	// IP 归属地查询上（见 handshake 里的 GeoLookup），不是固定 sleep。查询快
	// （本地桩/内网 DNS 失败）时 sucs 就快，官方也一样（实测 2~3ms）。默认 0。
	return 0
}

// take 让 loop 交出读权（请求/隧道要独占这条连接）。
//
// 顺序很重要：先建好 release、再置 taken，loop 才不会看到 taken 却拿不到 release。
// takeNote 记着"谁在什么时候拿走的"，只在调试日志里用。
// rd 读一帧：带半帧状态，超时后不丢字节。
func (s *session) rd() ([]byte, error) {
	if s.fr == nil {
		s.fr = &frameReader{cd: s.cd, r: s.r}
	}
	pt, err := s.fr.read()
	if err == nil {
		s.inAt.Store(time.Now().UnixNano())
	}
	return pt, err
}

func (s *session) takeN(owner string) bool {
	if !s.take() {
		return false
	}
	s.takeNote.Store(owner + "@" + time.Now().Format("15:04:05.000"))
	return true
}

func (s *session) take() bool {
	if !s.taken.CompareAndSwap(false, true) {
		return false
	}
	s.relMu.Lock()
	s.release = make(chan struct{})
	s.relMu.Unlock()
	s.parked.Store(false)
	// 把 loop 里正阻塞着的那次 read 踢醒（超时返回后它会看到 taken 并挂起）。
	_ = s.c.SetReadDeadline(time.Now().Add(-time.Second))
	// 等 loop 真的让出读权再往下走：原来只 sleep 80µs，要是 loop 没被调度上，
	// 它那边的 read 会继续（deadline 被清掉了），两个协程同时读同一个
	// bufio+frameReader → 帧错位 `frame too large: 3841536`（第 58 轮 120s
	// soak 实录，一条 chan 因此被判死 + 5s 断档）。
	dl := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(dl) && !s.parked.Load() {
		if s.closed() {
			break
		}
		time.Sleep(50 * time.Microsecond)
	}
	_ = s.c.SetReadDeadline(time.Now().Add(-time.Second))
	time.Sleep(30 * time.Microsecond)
	_ = s.c.SetReadDeadline(time.Time{})
	return true
}

// untake 交还读权。必须把 taken 复位并关掉 release，否则这条连接之后再也
// 独占不到（表现是请求路径空转、一条骑不上）。
func (s *session) untake() {
	s.relMu.Lock()
	rel := s.release
	s.release = nil
	s.parked.Store(false)
	s.taken.Store(false)
	s.relMu.Unlock()
	if rel != nil {
		close(rel)
	}
}

// rawWrite 是唯一的写出口：ticker goroutine 和读循环会同时往一条连接上写，
// 不加锁两帧的字节会搅在一起（客户端按"一次 read 一整组"解析）。
func (s *session) rawWrite(b []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_, err := s.c.Write(b)
	return err
}

// cw 是 rawWrite 的 io.Writer 包装，给 codec.write 用（保持"长度头/载荷两次
// write"的官方形态，同时和 ticker 的整帧写互斥）。
type lockedWriter struct{ s *session }

func (w lockedWriter) Write(p []byte) (int, error) {
	err := w.s.rawWrite(p)
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *session) send(pt []byte) error {
	s.sent.Add(1)
	capSend(s, pt)
	return s.cd.write(lockedWriter{s}, pt)
}

// sendOne 把几帧拼成一次 write 发出去（帧内容仍是"长度头+密文"）。
func (s *session) sendOne(frames ...[]byte) error {
	var buf []byte
	for _, f := range frames {
		b, err := s.cd.encode(f)
		if err != nil {
			return err
		}
		if s.isKCP && os.Getenv("VSKCPSPLIT") != "0" {
			// kcp 虚连接：官方在数据面把「7 字节头」和「载荷」分成两笔写
			// （relay 抓包 S>C 7 / S>C 182），这里照抄。
			if err := s.rawWrite(b); err != nil {
				return err
			}
			s.sent.Add(1)
			capSend(s, f)
			continue
		}
		buf = append(buf, b...)
		s.sent.Add(1)
		capSend(s, f)
	}
	if len(buf) == 0 {
		return nil
	}
	return s.rawWrite(buf)
}

// sendBurst 连发几帧。每帧照旧拆成"长度头 + 载荷"两次写，帧与帧之间隔 150µs
// ——官方 strace 实录就是这个节奏（ack 头、ack、key 头、key 四笔，笔间距 ~150µs）。
func (s *session) sendBurst(frames ...[]byte) error {
	gap := 150 * time.Microsecond
	if v := os.Getenv("VSCONFGAP"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n >= 0 {
			gap = time.Duration(n) * time.Microsecond
		}
	}
	for i, f := range frames {
		if i > 0 {
			time.Sleep(gap)
		}
		if err := s.send(f); err != nil {
			return err
		}
	}
	return nil
}

// handshake 走完版本 → 会话密钥 → sucs。
func (s *session) handshake() error {
	if s.isKCP {
		return s.kcpHandshake()
	}
	c := s.c
	// 官方抓包的顺序是死的：客户端连上先连发两帧版本帧 → 服务端回一串会话密钥
	// → 客户端回一串自己的密钥 → 服务端停几十毫秒（读库）再回 "sucs" → 客户端
	// 才发 role。
	//
	// 会话密钥要是抢在版本帧前面发（连接一建立就发），客户端有些连接就干脆
	// 不回自己的密钥，后面的 main/chan 也跟着稀疏 —— 一度以为"静默连接"需要
	// 服务端先开口，实测是客户端每连接都会先报版本。
	// 收齐两帧版本帧后再回会话密钥，且**隔 1ms**：官方是第二帧之后 1ms 才写，
	// 同一毫秒写出时客户端多数连接不解这一帧（strace 实录：收到了、不回自己的
	// 密钥、连接挂 5 秒）。别等客户端密钥——它是收到我们的密钥之后才发的。
	//
	// 这个间隔不能放大：代理抓包对照（真客户端 → TCP 代理 → 服务端）里，官方
	// 从"两帧版本"到"会话密钥"只用 ~2ms，我们原来 sleep 3ms + 日志落到 6.6ms，
	// 客户端就不回自己的密钥了（一路只重发版本帧、每 5 秒重连一次）。
	//
	// 官方对**读不到合法帧**（解密失败 / 对端关连接）是直接关连接、什么都不回；
	// 对**一声不吭**的连接则一直等（实测静默 8s 后再发版本帧照样正常应答），
	// 所以这里不给读超时：原来 300ms 超时后还会硬发会话密钥，和官方不一样
	// （第 83 轮：官方收到垃圾字节就断，我们却回了一帧会话密钥）。
	ver := 0
	var got bool
	tRead := time.Now()
	for {
		pt, err := s.rd()
		if err != nil {
			logx.Debugf("listener %d 读版本帧失败: %v", s.ln.Id, err)
			return err
		}
		if isVersionFrame(pt) {
			ver++

			if ver >= 2 {
				break
			}
			continue
		}
		s.clientKey, got = string(pt), true
		break
	}
	_ = ver
	// 代理抓包对照（真客户端 → 代理 → 两端）：官方从"两帧版本"到"会话密钥"只用
	// 0.3ms（无 sleep，收齐就写）；我们原来 sleep 1~3ms，加上日志能到 1.6~6.6ms，
	// 真客户端在 main/chan 那两条连接上就不回自己的密钥、也不发 role 帧。
	// 这里压到 300µs（保留一点点间隔，实测同一纳秒级写出反而会有连接不解帧）。
	// 默认**不睡**：官方就是收齐版本帧立刻写（代理抓包 0.2ms）。
	//
	// 原来默认 300µs，本意是"别和客户端的两帧版本挤在同一微秒"，但实测这个
	// `time.Sleep(300µs)` 在这台机器上实际要 1.3~2.5ms（调度粒度），于是
	// "版本→会话密钥" 变成 1.3~2.5ms，而官方是 0.2ms。差这 1~2ms 的后果：
	// 真客户端有一半连接**不回自己的会话密钥**（`读客户端密钥失败`），
	// 也就永远不发 role；改成不睡之后，版本→会话密钥 = 0.2ms，和官方一致。
	if v := os.Getenv("VSSESS"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n > 0 {
			time.Sleep(time.Duration(n) * time.Microsecond)
		}
	}
	if err := s.send([]byte(s.srv.sessKey)); err != nil {
		return err
	}
	logx.Debugf("时序 版本收齐→发会话密钥=%v", time.Since(tRead))
	t0 := time.Now()
	if !got {
		// 客户端密钥紧跟会话密钥就到（实测 0~1ms）。等不到就往下走，别把连接
		// 卡住。窗口必须卡在 "sucs" 时点之内：原来等满 100ms，`sucs` 就拖到
		// 109ms，客户端这时已经放弃（接下去一条 role 都不发）；官方不管有没有
		// 客户端密钥，`sucs` 都在 65~79ms。
		_ = c.SetReadDeadline(t0.Add(65 * time.Millisecond))
		for i := 0; i < 10; i++ {
			pt, err := s.rd()
			if err != nil {
				logx.Debugf("listener %d 读客户端密钥失败: %v", s.ln.Id, err)
				break
			}
			if isVersionFrame(pt) {
				continue
			}
			s.clientKey, got = string(pt), true
			break
		}
		_ = c.SetReadDeadline(time.Time{})
	}
	if got {
		logx.Debugf("listener %d 客户端密钥 %s", s.ln.Id, s.clientKey)
	}
	// 官方这边在查 IP 归属地（opendata.baidu.com，5s 超时），实测 68~110ms，
	// 客户端按这个节奏等 "sucs"。查到的归属地挂在这条连接上，等 main/chan
	// 角色挂上来时写进该客户端的运行态 Location。VSSUCS（毫秒）可强制加固定
	// 延时（老实验开关）。
	s.geoLoc = GeoLookup(s.remoteIP)
	if d := time.Until(t0.Add(sucsDelay())); d > 0 {
		time.Sleep(d)
	}
	flag := okFlag
	if v := os.Getenv("VSSUCSSTR"); v != "" {
		flag = v
	}
	if err := s.send([]byte(flag)); err != nil {
		return err
	}
	s.hsDone = time.Now()
	logx.Debugf("listener %d 握手 %v(密钥 %v)", s.ln.Id, s.hsDone.Sub(s.born).Round(time.Millisecond), got)
	_ = c.SetReadDeadline(time.Time{})
	if got {
		// 低延迟链路在握手窗口内就拿到密钥，立刻归属；高延迟链路超时没拿到时
		// 由 loop 的 dispatch 异步补收（见 dispatch 里的 32 位 hex 分支）。
		s.srv.resolve(s, s.clientKey, s.ln)
	}
	return nil
}

// roleIdleWait 是"还没拿到 role 的连接"最多挂多久。
//
// 第 13 轮实测（真客户端 + 帧级 dump）：客户端一次会话会开好几条连接，conf 那条
// 握手完就**静默**（后面还要靠它挂着才会去开 main/chan）。原来这里只有 1.5s，
// 于是 conf 刚认证完就被我们关掉，客户端不断重连、永远开不出 chan，表现成
// "/file/* 全部 connection error"（官方不关，所以同一个客户端在官方那边一直在线）。
// 现在默认 30s，可用 VSROLEWAIT(ms) 覆盖。
func roleIdleWait() time.Duration {
	// 默认 1.5s，不是 30s。
	//
	// 客户端会一口气开出好几条连接，其中一部分（main/chan 的候选）握手完就一声
	// 不吭地挂着。我们原来把这种"没 role"的连接留 30 秒，结果客户端的连接预算
	// 被这些哑连接占满，新的（本该是 chan 的）连接开不出来：
	//   30s  → 哑连接 10~18 条、conf 反复登记、main/chan 稀疏
	//   1.5s → 哑连接 1 条、conf 只登记 1 次、main+chan 成对出现
	// 官方抓包里那些没 role 的连接也是很快就被服务端关掉的。
	if v := os.Getenv("VSROLEWAIT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Millisecond
		}
	}
	return 1500 * time.Millisecond
}

// loop 处理握手之后的消息。
func (s *session) loop() {
	for {
		// 被请求/隧道独占时，loop 让出读权挂在这里，等独占结束再继续读。
		//
		// **必须 continue，不能 return**：官方的 chan 一条能连着服务好几个请求
		// （抓包 conn-03：一条 chan 活了 4.4s、吃掉 6 个请求，每轮都是
		// 06/01/03/05…/07）。原来 return 之后 handleConn 收尾就把连接关了，
		// 结果一条 chan 只服务一个请求，请求之间还会「没有可用 chan」。
		if s.taken.Load() {
			s.relMu.Lock()
			rel := s.release
			s.relMu.Unlock()
			s.parked.Store(true)
			if rel != nil {
				<-rel
			}
			s.parked.Store(false)
			continue
		}
		// 拿到 role 之后交给客户端决定活多久（main 实测能挂 30s+、chan 靠每 5 秒
		// 一次的 ping 续命）；还没拿到 role 的连接客户端常常一声不吭，这种留 1.5s
		// 就收——不然它会一直占着，客户端也不会重开，chan 迟迟等不到。
		if s.role == "" {
			_ = s.c.SetReadDeadline(time.Now().Add(roleIdleWait()))
		} else {
			_ = s.c.SetReadDeadline(time.Now().Add(s.srv.roleTTL(s.role)))
		}
		pt, err := s.rd()
		if err != nil {
			// 被请求/隧道独占时，这里的读会被 take() 设的过期 deadline 打断，
			// 不能当成连接出错关掉——挂起等独占结束。
			if s.taken.Load() {
				s.relMu.Lock()
				rel := s.release
				s.relMu.Unlock()
				s.parked.Store(true)
				if rel != nil {
					<-rel
				}
				s.parked.Store(false)
				continue
			}
			if !errors.Is(err, io.EOF) && !isClosed(err) {
				logx.Debugf("listener %d 读取失败: %v", s.ln.Id, err)
			}
			// 记下"谁关的"：EOF / reset = 客户端关；i/o timeout = 我们的读超时。
			// chan 只活 80~490ms 的那几条，靠这一行能立刻分辨是哪一方先动的手。
			s.endErr = err.Error()
			if s.confAgain {
				// 第 93 轮：conf 连接收到过第二条 "conf" 之后，连接一断官方进程
				// 就静默退出（日志里什么都不打）。
				os.Exit(2)
			}
			return
		}
		s.got.Add(1)
		capRead(s, pt)
		n := len(pt)
		if n > 8 {
			n = 8
		}
		if isText(pt) && len(pt) <= 16 {
			logx.Debugf("listener %d 收到 %q", s.ln.Id, string(pt))
		}
		if err := s.dispatch(pt); err != nil {
			// dispatch 出错（未知帧/写失败）也是"我们这侧退出"，要不要记账
			// 直接决定"谁先关"的判断，别让它留空。
			s.endErr = "dispatch: " + err.Error()
			return
		}
	}
}

// errRoleClose 表示"官方在这个位置会把连接关掉"。
var errRoleClose = errors.New("role: bad frame")

// roleFeed 在拿到 role 之后校验后续字节流；返回 errRoleClose 表示官方会关连接。
//
// 第 93 轮对拍（tools/role_diff.py）量出来的规则（官方拿到 role 之后就把连接的
// 后续字节当**字节流**解析，跨帧拼接，不是一帧一条消息）：
//
//	main：按 [u32 LE 长度][消息体] 读 —— 长度 0 或 > 0x10000 直接关；读满一条
//	      消息也关（官方 main 连接上一条消息体都不认，只把它当"挂了就关"）。
//	chan：按 7 字节帧头（type + u32 流号 + u16 len）解析 ——
//	      type=06 会让官方**进程静默退出**（5 个字节就够，探针里必现）；
//	      type∈{00,03,04,08} 的 len > 4085 → 关连接；type=00 且 len=0 → 关连接。
func (s *session) roleFeed(pt []byte) error {
	// kcp（以及 dns/doh/dot/oss 那条虚连接线）走的是 readKCP()，帧早就拆好了，
	// 没有 tcp/ws 那层"AEAD 帧里再套字节流"的语义。实测官方 kcp 上 chan 收到
	// type=06 **不会**退出进程（tcp 会），所以这里整段跳过。
	if s.isKCP {
		return nil
	}
	switch s.role {
	case roleMain:
		s.mainBuf = append(s.mainBuf, pt...)
		if len(s.mainBuf) < 4 {
			return nil
		}
		n := int(binary.LittleEndian.Uint32(s.mainBuf[:4]))
		// 0x10000（65536）还能等，0x10001 起就关（第 93 轮二分：0x10000 挂着等、
		// 0x10001/0x20000/0x100000 都直接 EOF）。
		if n == 0 || n > 0x10000 {
			return errRoleClose
		}
		if len(s.mainBuf) < 4+n {
			return nil
		}
		return errRoleClose // 读完一条消息：官方直接关
	case roleChan:
		s.chanBuf = append(s.chanBuf, pt...)
		for len(s.chanBuf) >= 5 {
			typ := s.chanBuf[0]
			if typ == ctlOpenChan {
				// 官方 bug：chan 上收到 06（开流）= 自己退出，日志里什么都不打。
				os.Exit(2)
			}
			need, n := 5, 0
			if typ == pingType || typ == ctlReqData || typ == ctlRespData || typ == pongType {
				if len(s.chanBuf) < 7 {
					break
				}
				n = int(binary.LittleEndian.Uint16(s.chanBuf[5:7]))
				if n > 4085 {
					return errRoleClose
				}
				need = 7 + n
			} else if typ == ctlAck {
				need = 13
			}
			if len(s.chanBuf) < need {
				break
			}
			s.chanBuf = s.chanBuf[need:]
			if typ == pingType && n == 0 {
				return errRoleClose
			}
		}
	}
	return nil
}

// setRole 写 role（持 srv.mu，兼容老的扫描路径）并更新原子镜像。
// roleNow 给别的协程读（registry/remote/tunnel 的扫描、capdump）。
// 第 105 轮 -race 抓到：dispatch 写 s.role vs channels()/sessionsFor() 无锁读。
func (s *session) setRole(v string) {
	s.srv.mu.Lock()
	s.role = v
	s.srv.mu.Unlock()
	s.roleA.Store(v)
}

func (s *session) roleNow() string {
	if v, ok := s.roleA.Load().(string); ok {
		return v
	}
	return ""
}

func (s *session) dispatch(pt []byte) error {
	if err := s.roleFeed(pt); err != nil {
		return err
	}
	// 高延迟链路上客户端密钥常在 sucs 之后才到（main 实测约一个 RTT），
	// 不能再阻塞在 handshake 里（chan 连接根本不发密钥，阻塞会拖慢 role）。
	// 在拿到 role 之前收到 32 位小写 hex 帧就当客户端密钥并立即 resolve。
	if s.role == "" && s.clientKey == "" && len(pt) == 32 && isHex(string(pt)) {
		s.clientKey = string(pt)
		s.srv.resolve(s, s.clientKey, s.ln)
		return nil
	}
	// 7 字节延迟帧：type(1) + streamID=0xffffffff + len(2)
	if len(pt) == 7 && binary.LittleEndian.Uint32(pt[1:5]) == 0xffffffff {
		s.control(pt)
		return nil
	}
	// 第 94 轮：已经定了 role 的连接再收到 "main"/"chan"/"conf" 串，官方**什么都不做**
	// （chan 上再发一次 "chan" 不会又发一帧 00、发 "conf" 也不会回 01）——所以这
	// 三个 role 串只在还没定 role（或 conf 那套登记流程）时才算数。
	if s.role != "" && (string(pt) == roleMain || string(pt) == roleChan || string(pt) == roleConf) {
		// conf 连接上再来一条 "conf"：官方既不应答，之后连接一断进程就静默退出
		// （见 confAgain）。
		if s.role == roleConf && string(pt) == roleConf {
			s.confAgain = true
		}
		return nil
	}
	switch string(pt) {
	case roleMain, roleChan:
		// 第 91 轮（-race）：role / clientID 会被别的协程在 s.mu 下扫（repointIP、
		// OnlineIDs、remote 的 dump），写也得在同一把锁里。
		s.setRole(string(pt))
		s.roleAt = time.Now()
		s.srv.attach(s)
		if s.role == roleMain {
			// conf 登记过、这是挂上来的第一条 main → 发上线通知（钉钉/微信）。
			s.srv.maybeNotify(s, s.clientID)
		}
		if s.role == roleChan {
			// 第 89 轮实测（拿真帧走完整握手后只发 "chan"，什么都不再发）：
			// 官方**立刻**（~1ms）发一帧 00（服务端时间），之后每 10s 再发一帧
			// （实测 0.000s / 10.002s 两笔，中间没有别的）。这跟"回客户端 ping"
			// 是两回事：回客户端 ping 只有 08（见 control() 的默认档）。
			// VSPINGTICK=0 关掉，=其它毫秒数改周期。
			if v := os.Getenv("VSPINGTICK"); v != "0" {
				d := time.Duration(envMs("VSPINGTICK", 10000)) * time.Millisecond
				go s.chanPing(d)
			}
			if os.Getenv("VSPING") == "20" {
				go s.chanTicker(time.Duration(envMs("VSTICK", 410)) * time.Millisecond)
			}
		}
		if s.role == roleChan && os.Getenv("VSPREACK") == "1" {
			// 实验：拿到 role 立刻回一帧 01（conf 连接的应答形态）。
			_ = s.send([]byte{msgOK})
		}
		if s.role == roleChan {
			// 实验：拿到 chan 之后主动开 1 号流，看客户端会不会因此把连接留住。
			// VSPREOPEN=1 立刻发，=2 等 3ms（客户端先把 ping 交换做完）再发。
			switch preOpenMode() {
			case "always", "1":
				if err := s.ctl(ctlOpenChan, 1, nil); err == nil {
					s.preOpen = true
				}
			case "2", "post":
				go func() {
					time.Sleep(3 * time.Millisecond)
					s.reqMu.Lock()
					defer s.reqMu.Unlock()
					if err := s.ctl(ctlOpenChan, 1, nil); err == nil {
						s.preOpen = true
					}
				}()
			}
		}
		return nil
	case roleConf:
		s.setRole(roleConf)
		if err := s.send([]byte{msgOK}); err != nil {
			return err
		}
		if s.isKCP {
			// 虚连接（kcp）：S>C 0x01 之后，客户端发 flag("conf") + [u32 len][JSON]
			fl, err := s.rd()
			if err != nil {
				return err
			}
			logx.Debugf("listener %d kcp conf 标记 %q", s.ln.Id, string(fl))
			js, err := s.fr.readKCPLenContent()
			if err != nil {
				return err
			}
			// 拼成 register 能吃的 tcp 形态："conf"+[u32 len]+JSON
			body := make([]byte, 8+len(js))
			copy(body[:4], roleConf)
			binary.LittleEndian.PutUint32(body[4:8], uint32(len(js)))
			copy(body[8:], js)
			return s.register(body)
		}
		body, err := s.rd()
		if err != nil {
			return err
		}
		return s.register(body)
	}
	if len(pt) > 4 && string(pt[:4]) == roleConf {
		// 有些版本直接把 "conf"+len+JSON 一起发过来
		return s.register(pt)
	}
	return nil
}

// confHasRateObj 判断 conf JSON 顶层有没有非 null 的 `Rate` 对象（大小写不敏感，
// 与 encoding/json 解码 model.Client 的口径一致）。
func confHasRateObj(js []byte) bool {
	var raw map[string]json.RawMessage
	if json.Unmarshal(js, &raw) != nil {
		return false
	}
	for k, rv := range raw {
		if strings.EqualFold(k, "Rate") {
			t := strings.TrimSpace(string(rv))
			return len(t) > 0 && t[0] == '{'
		}
	}
	return false
}

// register 处理 "conf"+[u32 len]+Client JSON，落库并回 VerifyKey。
func (s *session) register(body []byte) error {
	js := body
	if len(body) > 4 && string(body[:4]) == roleConf {
		n := binary.LittleEndian.Uint32(body[4:8])
		if int(n) <= len(body)-8 {
			js = body[8 : 8+n]
		} else {
			js = body[8:]
		}
	}
	logx.Debugf("conf 载荷 %d 字节: %q", len(js), string(js[:min(len(js), 60)]))
	// 官方的容错边界（第 88 轮数据面 fuzz 实测）：
	//   - 解析失败（语法错 / 半截 / 空串）或顶层是 JSON `null` → 官方 panic，
	//     **整个进程退出**（退出码 2，日志里啥也不打）；
	//   - 能解析成 JSON、只是形状/类型不对（`[]`、`123`、`"abc"`、
	//     `{"HostName":123}`）→ 照常登记（字段是零值）并回 01 + VerifyKey。
	// 这里逐条照抄：非法就给 os.Exit(2)，类型错就忽略错误、保留解出来的部分。
	var probe any
	if err := json.Unmarshal(js, &probe); err != nil || probe == nil {
		logx.Debugf("conf JSON 非法，照官方 panic 退出: %v (%q)", err, string(js))
		os.Exit(2)
	}
	// 第 131 轮实测（keycase_probe）：conf JSON 用标准 encoding/json 口径——
	// 字段名大小写不敏感（LocalIP/localip/LOCALIP 都认），类型错只丢该字段
	// （错误忽略、其余字段照常保留）。
	var in model.Client
	_ = json.Unmarshal(js, &in)
	// 第 131 轮实测：NoStore/NoDisplay 这两个开关**任何路径都不入库**（普通接入
	// onConf insert 落 0；/client/add 的 DoFullSave 也落 0，页面/API 永远 false）。
	in.NoStore, in.Display = false, false
	// 第 131 轮实测：conf JSON 里带非 null 的 `"Rate": {...}` 对象 → 该客户端令牌桶
	// 上线即空（列表立刻 0）；没有 Rate 或为 null → 走满值窗口。这里先记下形状，
	// onConf 落库后再调 stats.RateSeenWithRate。
	hasRateObj := confHasRateObj(js)
	// 客户端每次 conf 都报 VerifyKey=""（它把身份放在握手的"客户端密钥"里，
	// 即 md5(VerifyKey)）。所以先按客户端密钥认出老客户端、**原样回它自己的
	// key**；认不出来才新发一个。每次 conf 都发新 key 的话客户端会一直处在
	// "刚登记"状态，只会反复发 conf，永远进不到 main/chan —— 官方实测是
	// 第一条 conf 发 key，之后所有连接都只发 main/chan，中间不再有 conf。
	// 认人顺序（第 43 轮按官方行为改过）：
	//   ① 握手密钥 md5(VerifyKey) 能对上已有客户端 → 就是它；
	//   ② 客户端自己在 conf JSON 里报了 VerifyKey → **原样用**（官方就是这样：
	//      我们的 fakeclient 报什么，官方那一行就存什么）；
	//   ③ 客户端密钥是"监听器 Vkey 的 md5"（= 它还没采纳我们下发的 key）→
	//      按 HostName 复用已有记录，把**同一个** key 原样回给它。真客户端每次
	//      重连都会重新 conf，且握手用的是载荷里写死的 Vkey；这一步不做的话每次
	//      conf 都发新 key，客户端永远停在"刚登记"，不会再开 main/chan（实测
	//      30 秒里只有 conf、一条 main/chan 都没有；官方同一个客户端始终是同一行）。
	//   ④ 都没有 → 随机发一个 16 位的。
	// VSFRESHKEY=1：照官方抓包形态**每次都新发一个** VerifyKey（官方 conf 回的
	// key 与客户端载荷里写死的那个永远不同）。老逻辑会回客户端已经在用的 key，
	// 客户端把"key 没变"当成没登记成功，就不会去开 main/chan。
	if os.Getenv("VSFRESHKEY") == "1" {
		in.VerifyKey = randKey(16)
	} else if k := s.srv.keyByConn2(s.clientKey, s.ln.Vkey); k != "" {
		in.VerifyKey = k
	} else if in.VerifyKey == "" {
		if k := s.srv.keyByHost(in.HostName); k != "" && md5hex(s.ln.Vkey) == s.clientKey {
			in.VerifyKey = k
		} else {
			in.VerifyKey = randKey(16)
		}
	}
	// 官方在这里落库，写完之后把 01 和 VerifyKey 一次发出去（同一个 TCP 段），
	// 距 JSON 约 2.3ms；拆成两次写客户端就记不下这个 key。
	//
	// VerifyKey 必须是 [0-9a-zA-Z] **混排**（randKey 的字符集）。发纯小写十六
	// 进制时客户端照样读走、照样回下一帧，但就是不认这个 key —— 实录里换回随
	// 机混排后客户端才把传输密钥换成 md5(下发的 key)。
	key := in.VerifyKey
	logx.Debugf("conf 认证 connKey=%s 下发=%s", s.clientKey, key)
	// 默认 10ms：官方从收到 conf JSON 到发出 01+key 是 15.9ms（代理抓包），
	// 我们原来 20ms + 开销 = 24.7ms，偏慢；调到 10ms 后实测 ~15ms，与官方一致。
	//
	// 第 132 轮修正：先落库（onConf）再回 key。原来先发 01+key、后落库，
	// fakeclient 收到 key 后 ~0.7ms 就开 chan，有时 chan 握手早于 DB INSERT
	// → resolve 认不出人，多客户端（同一 IP）并发登记时偶发丢 chan。
	// 落库耗时会从这里的等待里扣掉，发 key 的绝对时点保持不变。
	t0reg := time.Now()
	id, err := s.srv.onConf(s, &in)
	if err != nil {
		logx.Warnf("客户端登记失败: %v", err)
		return nil
	}
	cd := 10 * time.Millisecond
	if v := os.Getenv("VSCONFD"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n >= 0 {
			cd = time.Duration(n) * time.Millisecond
		}
	}
	if d := cd - time.Since(t0reg); d > 0 {
		time.Sleep(d)
	}
	// 默认（VSCONFONE 未关）把 01 和 key **拼成一次 write** 发出去。
	//
	// 官方抓包就是这么发的：`01` 和 44B 的 VerifyKey 帧落在同一毫秒（代理层
	// 看不到中间的缝），客户端一次 read 就全拿到。拆成两次写（sendBurst，中间
	// 150µs）时"客户端有没有采纳这个 key"就变成了抛硬币——实测同一套配置连跑
	// 两次，采纳次数 12 / 3（VSCONFONE=1 / 默认），采纳了才有 main/chan。
	// 想回到老行为用 VSCONFONE=0。
	if os.Getenv("VSCONFONE") != "0" {
		if err := s.sendOne([]byte{msgOK}, []byte(key)); err != nil {
			logx.Warnf("conf 回 key 失败: %v", err)
			return err
		}
	} else if err := s.sendBurst([]byte{msgOK}, []byte(key)); err != nil {
		logx.Warnf("conf 回 key 失败: %v", err)
		return err
	}
	// 客户端"读没读到这个 key"是真实竞态（不读到就不采纳，之后就无限重发 conf）。
	// 以前 nonce 方向位 bug 时期客户端有一半帧解不开，所以这里会把 01+key 再补一遍
	// （VSDUPKEY=1）。修好之后实测"补/不补"完全一样（两次 32 秒窗口都是
	// 采纳 8 / conf 1 / main 4 / chan 4 / chan 存活 5.0s），而官方抓包里 conf 连接
	// **只有一笔 01 + 一笔 key**（`S 29 / C 331 / S 29 / S 44`），所以默认改成不补。
	if os.Getenv("VSDUPKEY") == "1" {
		time.Sleep(2 * time.Millisecond)
		_ = s.sendBurst([]byte{msgOK}, []byte(key))
	}
	logx.Debugf("conf 已回 key %s", key)
	stats.RateSeenWithRate(id, hasRateObj, in.RateLimit)
	s.srv.mu.Lock()
	s.verifyKey, s.clientID, s.registered = key, id, true
	s.srv.noteOnline(id)
	s.srv.noteMode(id, s.ln.Mode)
	if id != 0 {
		// 官方：conf 登记后，等这个客户端下一条 main 连接挂上来才发上线通知。
		s.srv.pending[id] = true
	}
	s.srv.mu.Unlock()
	// 不主动关：抢关会让客户端认不下这个 key（表现是它下一条连接仍旧用回
	// md5(payload 里的 vkey)），后面的 main/chan 也跟着稀疏。交回读循环，
	// 客户端自己会关。实测这一版能拿到 main+chan 成对出现。
	//
	// 默认**主动关**：官方抓包里服务端写完 01+key 之后 conf 连接是服务端先关
	// （代理日志里紧跟着一笔 S>C CLOSE，下一毫秒客户端才开 main/chan）。我们
	// 原来不关、等客户端自己关，客户端就迟迟不往 main/chan 走：实测同一套配置
	// 打开"写完就关"之后，一次 60 秒的窗口能拿到 采纳 10 / conf 1 / main 4 /
	// chan 4（关之前是 main 0~1、chan 0）。想回到老行为用 VSCONFCLOSE=0。
	// 第 95 轮实测（probe 对着官方：conf 连接登记完一直挂着，15s/35s 都没 EOF，
	// 期间还开了 chan 也不关）——官方**不关**这条 conf 连接，所以默认改成不关。
	// 早期的"写完就关"是第 40 多轮的调优（当时以为官方是先关的一方），现在用
	// VSCONFCLOSE=1 还能切回去。
	if os.Getenv("VSCONFCLOSE") == "1" {
		// VSCONFCLOSED(ms)：写完 01+key 之后隔多久关这条 conf 连接。关太早客户端
		// 可能还没读完 key（=不采纳 VerifyKey → 之后不开 chan），关太晚它又会
		// 拿着 conf 连接不放。官方是同一毫秒就关，这里默认 2ms。
		time.Sleep(time.Duration(envMs("VSCONFCLOSED", 2)) * time.Millisecond)
		_ = s.c.Close()
	}
	return nil
}

// pingTicker 周期性给 chan 发一帧 00（服务端时间），用来验证"客户端靠服务端
// 主动心跳续命"这个假设。
func (s *session) pingTicker(d time.Duration) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			srv := []byte(formatPingTime(time.Now()))
			if err := s.sendCtl(pingType, srv); err != nil {
				return
			}
		}
	}
}

// chanPing 照官方 chan 的节奏主动发 00（服务端时间）：拿到 role 立刻一帧，
// 之后每 d 一帧（实测 d = 10s：0.000s / 10.002s 两笔）。
func (s *session) chanPing(d time.Duration) {
	srv := []byte(formatPingTime(time.Now()))
	if err := s.sendCtl(pingType, srv); err != nil {
		return
	}
	if d <= 0 {
		return
	}
	// 第 107 轮（zword 反编译 `HLLy4T3Qrw` 包的 mux ping 循环 sub_BA9B50 @0xba9b50）：
	//   · 进循环前先发一帧 00（服务端时间）→ checktime 记 **1**；
	//   · 每个 tick：先看 `atomic_load(checktime) > threshold` → 成立就打
	//     `mux: ping time out, checktime 61 threshold 60` 然后 `mux.Close()`（整条连接关掉）；
	//     不成立才再发一帧 00 并 checktime++。
	// 实测（官方）：间隔恒 10s、threshold 恒 60——把 listener 的
	// PingInterval/DisconnectTimeout 改成 5/7 也一样，610s 那一刻打的仍是 61/60；
	// main/conf 连接收不到这种 00（25s 探针一帧没有），只有 chan 有。
	// 注意初始那帧**不算进 checktime**（反编译里 fetch_add 只在外层循环发完那帧之后）：
	// 官方实测 = 见到的第 1 帧（tick 1）到超时那条日志正好 610s（tick 62），
	// 一共发出 62 帧（1 帧开局 + 61 帧 tick）。
	const muxThreshold = 60
	cnt := uint32(0)
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			if cnt > muxThreshold {
				logx.Infof("mux: ping time out, checktime %d threshold %d", cnt, muxThreshold)
				s.close()
				return
			}
			srv := []byte(formatPingTime(time.Now()))
			if err := s.sendCtl(pingType, srv); err != nil {
				return
			}
			cnt++
		}
	}
}

// chanTicker 复刻官方 chan 上的服务端节奏：每 ~410ms 一笔"00（服务端时间）"，
// 若这期间客户端 ping 过，紧接着补一个 08（回显客户端时间），然后放行一个请求
// 去发 06 开流。官方抓包里 06 就是紧跟在这两个控制帧后面 0.2ms 发出去的。
func (s *session) chanTicker(d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			srv := []byte(formatPingTime(time.Now()))
			if err := s.sendCtl(pingType, srv); err != nil {
				return
			}
			// 官方顺序是：服务端 00 → 客户端回 08（回显我们的时间）→ 服务端
			// 08（回显客户端当初 ping 的时间）→ 06 开流。三条之间有 0.3ms 的
			// 间隔，所以 00 之后先等一小会儿再发 pong，别和 00 挤在同一瞬间。
			s.pendMu.Lock()
			body := s.pendPing
			s.pendPing = nil
			s.pendMu.Unlock()
			if body != nil {
				if g := envMs("VSTICKGAP", 1200); g > 0 {
					time.Sleep(time.Duration(g) * time.Microsecond)
				}
				_ = s.sendCtl(pongType, body)
			}
			select {
			case s.tickC <- struct{}{}:
			default:
			}
		}
	}
}

// control 处理 7 字节控制帧（延迟探测）。
func (s *session) control(hdr []byte) {
	typ := hdr[0]
	n := binary.LittleEndian.Uint16(hdr[5:7])
	body, err := s.rd()
	if err != nil {
		return
	}
	// 第 93 轮：帧头是 dispatch 喂进 chanBuf 的，这里把载荷补上（只在 chan 的
	// 主循环路径上；waitAck / waitPingSwap 里 chanBuf 是空的，不补）。
	if s.role == roleChan && len(s.chanBuf) > 0 {
		_ = s.roleFeed(body)
	}
	if int(n) != len(body) {
		logx.Debugf("listener %d 控制帧长度不符: 头 %d 实际 %d", s.ln.Id, n, len(body))
		return
	}
	logx.Debugf("ctl 帧 type=%#x len=%d", typ, len(body))
	switch typ {
	case pingType:
		s.sawPing.Store(true)
		s.pingAt.Store(time.Now().UnixNano())
		// 照抓包：先回一个 0x00（带**服务端**时间），再回一个 0x08（把客户端时间
		// 原样送回，客户端据此算时差），然后客户端会回一帧 08+服务端时间。
		// VSPING 是实验开关：0=只回 00 / 1=官方形态 / 2=两帧都回显客户端时间 /
		// 3=两帧都带服务端时间。
		mode := os.Getenv("VSPING")
		if mode == "" {
			// 第 89 轮实测（官方 + 手动真帧）：客户端 ping 上来官方**只回一帧 08**
			// （把客户端时间原样送回），不会再跟着发一个 00 —— 之前看到的
			// "08+00" 里那个 00 其实是服务端在拿到 role=chan 时立刻发的第一帧
			// （0.000s，和这次 ping 只差零点几毫秒，抓包上就粘在一起了）。
			// 所以默认档改成 7（只回 08），00 交给 chanPing 的 10s ticker。
			// 默认走 10 号分支：先 00（服务端时间）、留 VSPINGGAP 的缝、再 08
			// （回显客户端时间）——就是官方抓包里 chan 上每轮 ping 的实际形态。
			// 每笔仍然是"头帧+载荷帧"融成一次 write，见 sendCtl 的注释。
			// VSPING 可切 0/1/2/3/4/5/6/7/8/9 做实验。
			// 默认档改成 **8 = 先 08（回显客户端时间）、留 pingGap、再 00（服务端时间）**。
			// 依据：docker 直连环境下抓官方服务端（真客户端 + 记录代理），chan 上
			// 客户端角色帧之后 0.16ms 就发 ping，官方 0.9ms 内回 08+00，这条 chan
			// 一直活到 110 秒以后；我们之前默认 15（什么都不回）时客户端 100ms 就
			// 把 chan 丢掉，永远抓不到可用通道。15 是"过代理"时代的老结论。
			// 老默认 **15 = 什么都不回**。这是第 25 轮实测出来的；
			// 第 25~88 轮是 8（08+00 一起回），第 89 轮改回 7。
			mode = "7"
		}
		srv := []byte(formatPingTime(time.Now()))
		p1, p2 := srv, body
		switch mode {
		case "0":
			p2 = nil
		case "2":
			p1 = body
		case "3":
			p2 = srv
		}
		if mode == "6" {
			// 同一帧 ping 连发三遍应答（客户端偶尔只收到第一帧就丢）。
			for i := 0; i < 3; i++ {
				_ = s.sendHeader(pongType, body)
				_ = s.sendBurst(ctrlHdr(typ, srv), srv)
			}
			return
		}
		if mode == "5" {
			// 两种顺序都发一遍：08+客户端时间、00+服务端时间、再 00、再 08。
			_ = s.sendHeader(pongType, body)
			_ = s.sendBurst(ctrlHdr(typ, srv), srv)
			_ = s.sendHeader(typ, srv)
			_ = s.sendBurst(ctrlHdr(pongType, body), body)
			return
		}
		if mode == "9" {
			// 只回 00（服务端时间），一組帧。
			_ = s.sendCtl(typ, srv)
			return
		}
		if mode == "7" {
			// 只回 08（把客户端时间原样送回），不发服务端自己的 00——官方稳态下
			// 每 5 秒那轮就只有 08，服务端的 00 是另一条 ticker 周期性发的。
			_ = s.sendCtl(pongType, body)
			return
		}
		if mode == "4" {
			// 实验档：08 在前、两笔之间**不留缝**（用来验证 pingGap 的必要性）。
			_ = s.sendCtl(pongType, body)
			_ = s.sendCtl(typ, srv)
			return
		}
		if (mode == "20" || mode == "21") && s.role != roleChan {
			// main/conf 上没有 ticker，不能延迟——照官方形态立刻回。
			_ = s.sendCtl(typ, srv)
			pingGap()
			_ = s.sendCtl(pongType, body)
			return
		}
		if mode == "21" {
			// 21 档由请求路径自己发 00/08；这里只登记客户端 ping 的载荷。
			s.pendMu.Lock()
			if s.pendPing == nil {
				s.pendPing = body
			}
			s.pendMu.Unlock()
			s.lastPing = body
			return
		}
		if mode == "20" {
			// 官方实况（第 25 轮抓包，代理逐帧解密）：客户端的 ping 不是立刻回，
			// 而是**等到下一个 ~410ms 的 tick** —— 那一笔里服务端先发自己的 00
			// （服务端时间），紧接着发 08（回显客户端时间），再紧接着发 06 开流。
			// 客户端 0.6ms 后回来 `08+服务端时间`（对我们 00 的回执）。
			// 也就是说：服务端的应答是"ticker 驱动"的，不是"ping 驱动"的。
			s.pendMu.Lock()
			if s.pendPing == nil {
				s.pendPing = body
			}
			s.pendMu.Unlock()
			return
		}
		if mode == "15" {
			// 对照档：**什么都不回**。用来回答"客户端 0.5 秒就关 chan，到底是不是
			// 因为我们回得不对"——如果不回也是 0.5 秒关，那问题就不在应答形态上。
			return
		}
		if mode == "13" || mode == "14" {
			// 两帧四笔（00 头/载荷 + 08 头/载荷）**拼成一次 write**（201 字节）。
			// 依据：抓包里客户端在收到我们第一帧之后的**零点几毫秒**就 CLOSE 了
			// （它把"回应自己 ping 的两帧"当成一个整体，缺一半就丢连接）；官方两帧
			// 只隔 0.1ms，中间经过代理时常常被合成一个 recv 块，所以客户端能一次
			// 读到。13 = 先 00 后 08，14 = 先 08 后 00。
			a1, _ := s.cd.encode(ctrlHdr(typ, srv))
			b1, _ := s.cd.encode(srv)
			a2, _ := s.cd.encode(ctrlHdr(pongType, body))
			b2, _ := s.cd.encode(body)
			buf := append(append(append(a1, b1...), a2...), b2...)
			if mode == "14" {
				buf = append(append(append(a2, b2...), a1...), b1...)
			}
			s.sent.Add(4)
			_ = s.rawWrite(buf)
			return
		}
		if mode == "11" || mode == "12" {
			// 不融写：00 和 08 各自拆成"长度头 + 载荷"两次 write 发出（客户端自己
			// 写 08 就是两次 write）。第 15 轮"必须融写"的结论是从**代理**日志里
			// 看出来的，而代理会把相邻的小 write 合并成一个 recv 块，所以那个结论
			// 可能只是假象。11 = 先 00 后 08，12 = 先 08 后 00。
			var first, second byte = typ, pongType
			b1, b2 := srv, body
			if mode == "12" {
				first, second = pongType, typ
				b1, b2 = body, srv
			}
			_ = s.sendHeader(first, b1)
			pingGap()
			_ = s.sendHeader(second, b2)
			return
		}
		if mode == "10" {
			// 官方形态（两条新抓包 ofp/ofs3 的实际顺序）：先 00（服务端时间）、留
			// pingGap 的缝、再 08（回显客户端时间）；客户端 0.1ms 内回 08+服务端
			// 时间，chan 保住。这是默认档。
			_ = s.sendCtl(typ, srv)
			pingGap()
			_ = s.sendCtl(pongType, body)
			return
		}
		if mode == "8" {
			// 先 08（回显客户端时间）、再 00（服务端时间），两笔之间留 pingGap。
			//
			// 官方两次抓包给的是**两种顺序**（px2 里 08 在前、ofs3 里 00 在前），
			// 两笔间距也从 0.1ms 到 0.7ms 都出现过——所以"顺序"不是判据；能确认
			// 的是官方这两帧**不是背靠背**写出的。我们原来背靠背（<0.1ms）时，
			// 客户端不回 `08+服务端时间`、chan 只活 125~169ms；加了 0.7ms 缝之后
			// 存活时间涨到 ~490ms（`收 2 帧/发 7 帧`）。见 pingGap。
			_ = s.sendCtl(pongType, body)
			pingGap()
			_ = s.sendCtl(typ, srv)
			return
		}
		if os.Getenv("VSREPLYONE") == "1" {
			// 实验：00 和 08 四笔写合成一次（chan 的 ping 应答窗口只有 ~1ms）。
			one := func(typ byte, body []byte) ([]byte, error) {
				hdr := ctrlHdr(typ, body)
				a, err := s.cd.encode(hdr)
				if err != nil {
					return nil, err
				}
				b, err := s.cd.encode(body)
				if err != nil {
					return nil, err
				}
				return append(a, b...), nil
			}
			buf, err := one(typ, p1)
			if err == nil && p2 != nil {
				if tail, e := one(pongType, p2); e == nil {
					buf = append(buf, tail...)
				}
			}
			if err == nil {
				s.sent.Add(4)
				_ = s.rawWrite(buf)
			}
		} else {
			_ = s.sendCtl(typ, p1)
			if p2 != nil {
				_ = s.sendCtl(pongType, p2)
			}
		}
	case pongType:
		logx.Debugf("pong 到达 role=%s", s.role)
		// 客户端把服务端时间戳用 08 回显一次——这说明 ping 交换完成，此刻是客户端
		// 最"清醒"的时候：立刻把 1 号流开出来（VSPREOPEN=post），请求来了直接用。
		if os.Getenv("VSPREOPEN") == "post" && s.role == roleChan && !s.preOpen {
			s.relMu.Lock()
			taken := s.preOpen
			s.preOpen = true
			s.relMu.Unlock()
			if !taken {
				_ = s.ctl(ctlOpenChan, 1, nil)
			}
		}
	}
}

// preOpenMode 读 VSPREOPEN，缺省 = post（role 之后 3ms 主动开 1 号流）。
// 实测这一档 chan 出现率从"三次里一次"提到"每次都有"，是数据面能用的前提。
func preOpenMode() string {
	// 默认**不预开流**：实测预开能某次把 chan 寿命从 0.5s 拉到 0.94s，但请求反而
	// 更晚发出（说明预开的 06 会让客户端的流状态提前被占用），成功次数没有变多。
	// 想试就 VSPREOPEN=post（role 后 3ms 开 1 号流）。
	return os.Getenv("VSPREOPEN")
}

func (s *session) sendHeader(typ byte, body []byte) error {
	if err := s.send(ctrlHdr(typ, body)); err != nil {
		return err
	}
	return s.send(body)
}

// sendCtl 把"控制头帧 + 载荷帧"合成**一次 write** 发出去。
//
// 这是代理抓包里看出来的硬要求：官方回 ping 时，S>C 每一笔都是 101 字节
// （= [4B len + 35B 头帧] + [4B len + 58B 载荷帧]），而我们的 sendHeader 是
// 两笔 39/62 字节的独立写。客户端的读循环按"一次 read 拿到一整组"来解析，
// 拿到半组就当成坏帧、80ms 后把 chan 连接丢掉（实测：只回 2 帧就关）。
func (s *session) sendCtl(typ byte, body []byte) error {
	a, err := s.cd.encode(ctrlHdr(typ, body))
	if err != nil {
		return err
	}
	b, err := s.cd.encode(body)
	if err != nil {
		return err
	}
	buf := append(a, b...)
	s.sent.Add(2)
	capSend(s, ctrlHdr(typ, body))
	capSend(s, body)
	return s.rawWrite(buf)
}

// formatPingTime 与服务端 00/08 帧时间戳同口径：UTC RFC3339Nano（小数尾零自动省略，
// 典型 29/30 字节，偶发无小数 20 字节）——与官方抓包一致（kcp_diff 的 1d00 长度）。
func formatPingTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// ctrlHdr 组 7 字节控制头：type(1) + 流号(4, 恒 0xffffffff) + 长度(2)。
func ctrlHdr(typ byte, body []byte) []byte {
	hdr := make([]byte, 7)
	hdr[0] = typ
	binary.LittleEndian.PutUint32(hdr[1:5], 0xffffffff)
	binary.LittleEndian.PutUint16(hdr[5:7], uint16(len(body)))
	return hdr
}

// closed 连接是否已经收掉（断开后用来跳过死连接）。
func (s *session) closed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// stats 打一条连接台账（谁先关、活多久、收发了多少帧）。
func (s *session) stats() {
	if !s.roleAt.IsZero() {
		logx.Debugf("listener %d 时序 born→role=%v role→close=%v", s.ln.Id,
			s.roleAt.Sub(s.born).Round(100*time.Microsecond), time.Since(s.roleAt).Round(100*time.Microsecond))
	}
	logx.Debugf("listener %d 连接结束 role=%s 时长=%v 收 %d 帧/发 %d 帧 key=%s 原因=%s",
		s.ln.Id, s.roleNow(), time.Since(s.born).Round(time.Millisecond), s.got.Load(), s.sent.Load(), s.clientKey, s.endErr)
}

func (s *session) close() {
	if s.endErr == "" {
		s.endErr = "服务端主动关"
	}
	s.doneOnce.Do(func() { close(s.done) })
	_ = s.c.Close()
	if s.registered {
		s.srv.offline(s.verifyKey)
	}
}

// isVersionFrame 判断是不是开头的版本帧：[u32 len][version]。
func isVersionFrame(b []byte) bool {
	return len(b) >= 4 && string(b[4:]) == ProtoVersion
}

func isText(b []byte) bool {
	for _, c := range b {
		if c < 0x20 && c != '\n' && c != '\t' {
			return false
		}
	}
	return true
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func isClosed(err error) bool {
	if err == nil {
		return false
	}
	es := err.Error()
	return strings.Contains(es, "use of closed network connection") ||
		strings.Contains(es, "connection reset by peer")
}
