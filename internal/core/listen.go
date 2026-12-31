// Package core 监听器运行态：真正的端口绑定与连接接收。
//
// 只有绑定这一步（以及它的报错）是照原程序比的；绑定之后 core 的握手指令还没还原，
// 所以 accept 到的连接只被挂着（与原程序"连通但未握手"的阶段一致）。
//
// 各模式的绑定方式（实测 ss 输出得出）：
//
//	tcp / ws            → TCP
//	kcp / dns / doh / dot → UDP
//	oss                 → 不占本地端口
package core

import (
	"bufio"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"vshell/rebuild/internal/logx"
	"vshell/rebuild/internal/model"
)

// Manager 保存已绑定的监听（key = 监听器 Id）与在线客户端。
type Manager struct {
	mu          sync.Mutex
	lns         map[int]io.Closer
	conn        map[int]net.Conn
	portHandler func(id int, c net.Conn)
	srv         *Server
	sessMu      sync.Mutex
	sess        map[int][]net.Conn
}

// NewManager 构造。
func NewManager() *Manager {
	return &Manager{
		lns:  map[int]io.Closer{},
		conn: map[int]net.Conn{},
		srv:  newServer(),
		sess: map[int][]net.Conn{},
	}
}

// SetRepo 注入存储，客户端接入后才登记得进库。
func (m *Manager) SetRepo(r Repo) { m.srv.SetRepo(r) }

// Online 在线客户端数。
func (m *Manager) Online() int { return m.srv.Online() }

// ServeTunnel 把一条用户连接通过 chan 转给客户端（见 tunnel.go）。
func (m *Manager) ServeTunnel(clientID int, mode, target string, c net.Conn) {
	m.srv.ServeTunnel(clientID, mode, target, c)
}

// ServeTunnelRW 见 core.ServeTunnelRW（隧道端口在服务端做完代理协商后用）。
func (m *Manager) ServeTunnelRW(clientID int, mode, target, remoteAddr string, rw io.ReadWriter) {
	m.srv.ServeTunnelRW(clientID, mode, target, remoteAddr, rw)
}

// ServeTunnelRWOpen 同 ServeTunnelRW，但带一个 OnOpen 回调（socks5 的成功应答
// 要等隧道真通到客户端之后才发）。
func (m *Manager) ServeTunnelRWOpen(clientID int, mode, target, remoteAddr string, rw io.ReadWriter, onOpen func()) {
	m.srv.ServeStream(clientID, StreamCfg{
		ConnType:   mode,
		Host:       target,
		RemoteAddr: remoteAddr,
		OnOpen:     onOpen,
	}, rw)
}

// ServeStream 把一条流（终端/屏幕）桥接给客户端。
func (m *Manager) ServeStream(clientID int, cfg StreamCfg, rw io.ReadWriter) {
	m.srv.ServeStream(clientID, cfg, rw)
}

// HasClient 判断该客户端当前是否在线（有连接即可）。
func (m *Manager) HasClient(id int) bool { return m.srv.HasClient(id) }

// ClientExists 库里有没有这个客户端（在线与否无关）。
// 第 117 轮实测：/api/terminal/shell 的文案是按「客户端存不存在」分的——
// 存在（id=2/4/6/56）但发不出去 → "connection error"，压根没这条 → "client is close"。
func (m *Manager) ClientExists(id int) bool {
	if id == 0 || m.srv.repo == nil {
		return false
	}
	c, err := m.srv.repo.Client(id)
	return err == nil && c != nil
}

// ClientMeta 返回库里的客户端记录（可能为 nil）。
func (m *Manager) ClientMeta(id int) *model.Client {
	if id == 0 || m.srv.repo == nil {
		return nil
	}
	c, err := m.srv.repo.Client(id)
	if err != nil {
		return nil
	}
	return c
}

// KCPDial 以 salsa20(pad(salt)) + FEC(10,3) 拨号（/client/add tp=kcp，第 79 轮实测）。
func (m *Manager) KCPDial(addr, salt string) (net.Conn, error) {
	c, err := kcpDial(addr, salt)
	if err != nil {
		return nil, err
	}
	kcpTune(c)
	return c, nil
}

// DialConf 在"服务端主动拨号"的连接上走一遍 conf 握手（/client/add 用）。
func (m *Manager) DialConf(c net.Conn, salt, vkey string) (*model.Client, bool, error) {
	return m.srv.dialConf(c, salt, vkey)
}

// SetClientNum 转发（main 里拿 lic.ClientNum 设）。
func (m *Manager) SetClientNum(n int) { m.srv.SetClientNum(n) }

// OnlineIDs 当前有活连接的客户端 Id 集合（/client/list 的 IsConnect 现算用）。
func (m *Manager) OnlineIDs() map[int]bool { return m.srv.OnlineIDs() }

// RuntimeInfo 取客户端运行态表里的 (Addr, Location)。ok=false 表示运行态表里
// 还没有这个客户端（用库里的值兜底）。
func (m *Manager) RuntimeInfo(id int) (addr, loc string, ok bool) {
	return m.srv.RuntimeInfo(id)
}

// SetConfigGetter 注入 setting.conf 的读取函数（上线通知用）。
func (m *Manager) SetConfigGetter(fn func(key string) string) { m.srv.SetConfigGetter(fn) }

// StartReverse 起反向拨号循环（/client/add 成功后，服务端继续拨客户端去要
// main/chan 连接，第 85 轮）。
func (m *Manager) StartReverse(cfg ReverseConfig) { m.srv.StartReverse(cfg) }

// StopReverse 停掉某个客户端的反向拨号循环。
func (m *Manager) StopReverse(id int) { m.srv.StopReverse(id) }

// CloseChans 关闭某客户端当前的 chan 连接（删除在线客户端收尾用）。
func (m *Manager) CloseChans(id int) { m.srv.CloseChans(id) }

// WaitChan 等某个客户端挂上 chan（最多 d）。
func (m *Manager) WaitChan(id int, d time.Duration) bool { return m.srv.WaitChan(id, d) }

// HasChan 这个客户端现在有没有 chan。
func (m *Manager) HasChan(id int) bool { return m.srv.hasChan(id) }

// Request 对指定客户端发一次远端通道请求（/file/* 等用）。
func (m *Manager) Request(clientID int, req, body []byte) ([]byte, error) {
	return m.srv.Request(clientID, req, body)
}

// network 返回该模式使用的网络类型。
func network(mode string) string {
	switch mode {
	case "kcp", "dns", "doh", "dot":
		return "udp"
	case "oss":
		return ""
	}
	return "tcp"
}

// bindAddr 复刻原程序的绑定地址：主机为空或 0.0.0.0 时绑通配地址（与 ss 里
// 看到的 :::port 一致），否则按给定主机绑。
func bindAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		return ":" + port
	}
	if _, err := strconv.Atoi(port); err != nil {
		return addr
	}
	return addr
}

// Start 绑定端口。已在运行返回 nil。
func (m *Manager) Start(l *model.Listener) error {
	netw := network(l.Mode)
	if netw == "" {
		// oss：不绑本地端口，只当 HTTP 客户端去轮询 OssUrl（第 82 轮）。
		if l.Mode != "oss" {
			return nil
		}
		m.mu.Lock()
		if _, ok := m.lns[l.Id]; ok {
			m.mu.Unlock()
			return nil
		}
		m.mu.Unlock()
		cl, err := ossStart(m, l)
		if err != nil {
			return err
		}
		m.mu.Lock()
		m.lns[l.Id] = cl
		m.mu.Unlock()
		return nil
	}
	m.mu.Lock()
	if _, ok := m.lns[l.Id]; ok {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()

	addr := bindAddr(l.ListenAddr)
	if l.Mode == "kcp" {
		ln, err := kcpListen(addr, l.EncryptSalt)
		if err != nil {
			return err
		}
		m.mu.Lock()
		m.lns[l.Id] = ln
		m.mu.Unlock()
		go func(l model.Listener) {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				kcpTuneConn(c)
				m.track(l.Id, c, true)
				go func(c net.Conn) {
					m.srv.serve(&l, c)
					m.track(l.Id, c, false)
				}(c)
			}
		}(*l)
		return nil
	}
	if netw == "udp" {
		if l.Mode == "dns" || l.Mode == "doh" || l.Mode == "dot" {
			cl, err := dnsStart(m, l, addr)
			if err != nil {
				return err
			}
			m.mu.Lock()
			m.lns[l.Id] = cl
			m.mu.Unlock()
			return nil
		}
		pc, err := net.ListenPacket("udp", addr)
		if err != nil {
			return err
		}
		m.mu.Lock()
		m.lns[l.Id] = pc
		m.mu.Unlock()
		go func() {
			buf := make([]byte, 4096)
			for {
				if _, _, err := pc.ReadFrom(buf); err != nil {
					return
				}
			}
		}()
		return nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.lns[l.Id] = ln
	m.mu.Unlock()
	// 每条接入连接走 core 握手（版本 → 会话密钥 → conf/main/chan）
	go func(l model.Listener) {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if v := os.Getenv("VSNAGLE"); v == "1" {
				// 对照档：把 Nagle 打开（Go 默认给 TCP 关掉）。目的是复现
				// "中间多一跳代理" 时客户端的表现——代理是 Python 裸 socket，
				// Nagle 默认开着，会把我们连续写出的几帧合成一个大段再转发；
				// 实测过代理时客户端**更愿意采纳 VerifyKey**、conf 只登记一次。
				if tc, ok := c.(*net.TCPConn); ok {
					_ = tc.SetNoDelay(false)
				}
			}
			m.track(l.Id, c, true)
			go func(raw net.Conn) {
				defer m.track(l.Id, raw, false)
				conn := raw
				if l.Mode == "tcp" || l.Mode == "ws" {
					// 先 Peek 6 字节分流监听端口上的 HTTP 下载/脚本分支；其余字节
					// 原样留给伪装/Upgrade/core 握手（prefixConn 保证不丢字节）。
					br := bufio.NewReaderSize(raw, 64<<10)
					head, err := br.Peek(6)
					if err != nil {
						_ = raw.Close()
						return
					}
					if isListenerQueryHead(head) {
						handleListenerQuery(raw, br, &l)
						_ = raw.Close()
						return
					}
					if isListenerScriptHead(head) {
						handleListenerScript(raw, br, &l)
						_ = raw.Close()
						return
					}
					conn = &prefixConn{Conn: raw, r: br}
				}
				if l.Mode == "ws" {
					// ws 模式先做一次 HTTP Upgrade，之后是裸 core 帧（见 ws.go）。
					// 非 Upgrade 的 HTTP 请求回假 nginx 页；其它非 HTTP 数据直接关。
					ws, err := upgradeWS(conn)
					if err != nil {
						if !errors.Is(err, errDisguise) {
							logx.Debugf("listener %d ws 升级失败: %v", l.Id, err)
						}
						_ = raw.Close()
						return
					}
					m.srv.serve(&l, ws)
					return
				}
				if l.Mode == "tcp" {
					// tcp 模式先嗅 6 字节：HTTP 探针（GET / POST）回假 nginx 页，
					// 否则把那 6 字节塞回去走 core 握手（第 83 轮，官方行为）。
					nc, ok := sniffDisguise(conn)
					if !ok {
						return
					}
					conn = nc
				}
				m.srv.serve(&l, conn)
			}(c)
		}
	}(*l)
	return nil
}

// track 记录/清理某监听器下活着的连接，Stop 时统一关闭。
func (m *Manager) track(id int, c net.Conn, add bool) {
	m.sessMu.Lock()
	defer m.sessMu.Unlock()
	if add {
		m.sess[id] = append(m.sess[id], c)
		return
	}
	list := m.sess[id]
	for i, x := range list {
		if x == c {
			m.sess[id] = append(list[:i], list[i+1:]...)
			break
		}
	}
}

// Stop 关闭监听器（含已接入的连接）。
func (m *Manager) Stop(id int) {
	m.mu.Lock()
	cl := m.lns[id]
	delete(m.lns, id)
	delete(m.conn, id)
	m.mu.Unlock()
	m.sessMu.Lock()
	cs := m.sess[id]
	delete(m.sess, id)
	m.sessMu.Unlock()
	for _, c := range cs {
		_ = c.Close()
	}
	if cl != nil {
		_ = cl.Close()
	}
}

// Running 判断是否已绑定。
func (m *Manager) Running(id int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.lns[id]
	return ok
}

// CloseAll 退出时清理。
func (m *Manager) CloseAll() {
	m.mu.Lock()
	ids := make([]int, 0, len(m.lns))
	for id := range m.lns {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.Stop(id)
	}
}

// ---- 隧道/代理端口 ----
//
// tunnel/add 会真的把代理端口听起来（port 占用就报
// "The port cannot be opened because it may has been occupied or is no longer allowed."）。
// core 数据面还没还原，这里只负责占端口与释放。

// SetPortHandler 注册"隧道端口接入后怎么转发"的处理器。
//
// tunnel/add 会先把端口打开（原程序就是这么做的：加完即运行中），start 再看到
// 端口已监听就跳过重新绑定——所以处理器必须在 OpenPort 这一层统一注入，
// 否则 add 打开的那个监听器 onConn 是 nil，接入的用户连接会被直接关掉。
func (m *Manager) SetPortHandler(f func(id int, c net.Conn)) {
	m.mu.Lock()
	m.portHandler = f
	m.mu.Unlock()
}

// OpenPort 尝试在 port 上监听 tcp；port 为 0 时由系统分配。
func (m *Manager) OpenPort(id, port int) (int, error) {
	m.mu.Lock()
	h := m.portHandler
	m.mu.Unlock()
	return m.OpenPortFunc(id, port, h)
}

// OpenPortFunc 同 OpenPort，但每条接入的用户连接交给 onConn 处理（隧道转发用）。
func (m *Manager) OpenPortFunc(id, port int, onConn func(clientID int, c net.Conn)) (int, error) {
	return m.OpenPortHost(id, "", port, onConn)
}

// bindAddr 是隧道端口的监听地址：host 空 → ":port"（所有网卡）；有 ServerIp →
// host + ":" + port 纯拼接（第 129 轮实测：ServerIp=1.2.3.4 时官方 net.Listen 报
// "listen tcp 1.2.3.4:48031: bind: cannot assign requested address"）。
func tunBindAddr(host string, port int) string {
	if host == "" {
		return ":" + strconv.Itoa(port)
	}
	return host + ":" + strconv.Itoa(port)
}

// OpenPortHost 同 OpenPortFunc，但可以指定监听地址（隧道 ServerIp）。
func (m *Manager) OpenPortHost(id int, host string, port int, onConn func(clientID int, c net.Conn)) (int, error) {
	if port < 0 || port > 65535 {
		return 0, errPortInvalid
	}
	ln, err := net.Listen("tcp", tunBindAddr(host, port))
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	if old := m.lns[-id]; old != nil { // 负数 key 不与监听器 Id 冲突
		_ = old.Close()
	}
	m.lns[-id] = ln
	m.mu.Unlock()
	clientID := id
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			logx.Debugf("端口 %d 接入用户连接 %v onConn=%v", port, c.RemoteAddr(), onConn != nil)
			if onConn == nil {
				_ = c.Close()
				continue
			}
			go onConn(clientID, c)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// OpenPortMode 按隧道模式开端口：udp 走 UDP 监听，其余走 TCP。
func (m *Manager) OpenPortMode(id, port int, network string) (int, error) {
	m.mu.Lock()
	h := m.portHandler
	m.mu.Unlock()
	if network == "udp" {
		return m.OpenPortUDPFunc(id, port, h)
	}
	return m.OpenPortFunc(id, port, h)
}

// OpenPortModeHost 同 OpenPortMode，多一个监听地址（隧道 ServerIp；空 = 所有网卡）。
func (m *Manager) OpenPortModeHost(id int, host string, port int, network string, onConn func(clientID int, c net.Conn)) (int, error) {
	if network == "udp" {
		return m.OpenPortUDPHost(id, host, port, onConn)
	}
	return m.OpenPortHost(id, host, port, onConn)
}

// OpenPortUDPFunc 同 OpenPortFunc，但监听 UDP（隧道 Mode=udp）。
//
// 每个"用户地址"会被当成一条接入连接（udpConn），交给 onConn——之后和 tcp 隧道
// 走同一套 ServeTunnel/ServeStream（官方对 udp 也是开 ConnType=udp 的流）。
func (m *Manager) OpenPortUDPFunc(id, port int, onConn func(clientID int, c net.Conn)) (int, error) {
	return m.OpenPortUDPHost(id, "", port, onConn)
}

// OpenPortUDPHost 同 OpenPortUDPFunc，可指定监听地址（ServerIp）。
func (m *Manager) OpenPortUDPHost(id int, host string, port int, onConn func(clientID int, c net.Conn)) (int, error) {
	if port < 0 || port > 65535 {
		return 0, errPortInvalid
	}
	var pc *net.UDPConn
	var err error
	if host == "" {
		pc, err = net.ListenUDP("udp", &net.UDPAddr{Port: port})
	} else {
		pc, err = net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP(host), Port: port})
	}
	if err != nil {
		return 0, err
	}
	ln := newUDPListener(pc)
	m.mu.Lock()
	if old := m.lns[-id]; old != nil {
		_ = old.Close()
	}
	m.lns[-id] = ln
	m.mu.Unlock()
	clientID := id
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if onConn == nil {
				_ = c.Close()
				continue
			}
			go onConn(clientID, c)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr).Port, nil
}

// ClosePort 释放隧道端口。
func (m *Manager) ClosePort(id int) {
	m.mu.Lock()
	ln := m.lns[-id]
	delete(m.lns, -id)
	m.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
}

// RunningPort 判断隧道端口是否在监听。
func (m *Manager) RunningPort(id int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.lns[-id]
	return ok
}

// errPortInvalid 端口越界。
var errPortInvalid = errors.New("port out of range")
