package agent

import (
	"bufio"
	"math/rand"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// P2P 被控提供端（p2pp 角色）打洞与数据面实现。
// 流程与 p2pm/udpc 协议规范一致：
//  1. 主会话收到服务端下发的 "udpc" 控制通知（LenContent(p2p_addr) + LenContent(md5_password32)）；
//  2. 本地绑定一个 UDP socket，向协调地址 p2p_addr 的 port/port+1/port+2 三个槽位发送注册串
//     "<md5Password>*#*p2pp*#*"，分别取回访问端三次映射后的公网地址 remoteAddr1/2/3；
//  3. 根据端口差 interval 做端口预测打洞与对称 NAT 端口区间探测，交互 p2pc/p2ps/p2pe 握手标记；
//  4. 打洞建立点对点直达后，在同一 UDP socket 上运行无额外加密块、FEC 150/3 的 KCP 服务，
//     并在 KCP 会话上启动与主通道兼容的 mux 会话，接收访问端开流并转发到本地目标服务。

var p2pProviderState = struct {
	mu   sync.Mutex
	busy map[string]bool
}{busy: make(map[string]bool)}

func handleUDPCNotify(addr string, key []byte) {
	if addr == "" || addr == ":" || len(key) == 0 {
		return
	}
	go runP2PProviderSession(addr, string(key))
}

func p2pNextAddr(addr string, step int) string {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	p, err := strconv.Atoi(portStr)
	if err != nil {
		return ""
	}
	return net.JoinHostPort(host, strconv.Itoa(p+step))
}

func p2pHostPortNum(addr string) (string, int) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0
	}
	p, _ := strconv.Atoi(portStr)
	return host, p
}

func p2pCalcInterval(a1, a2, a3 string) int {
	_, p1 := p2pHostPortNum(a1)
	_, p2 := p2pHostPortNum(a2)
	_, p3 := p2pHostPortNum(a3)
	if p1 == 0 || p2 == 0 || p3 == 0 {
		return 0
	}
	d12 := p2 - p1
	if d12 < 0 {
		d12 = -d12
	}
	d23 := p3 - p2
	if d23 < 0 {
		d23 = -d23
	}
	v := d12
	if d23 < v {
		v = d23
	}
	if p3-p1 < 0 {
		return -v
	}
	return v
}

func runP2PProviderSession(rAddr, keyStr string) {
	uniq := rAddr + "|" + keyStr
	p2pProviderState.mu.Lock()
	if p2pProviderState.busy[uniq] {
		p2pProviderState.mu.Unlock()
		return
	}
	p2pProviderState.busy[uniq] = true
	p2pProviderState.mu.Unlock()
	defer func() {
		p2pProviderState.mu.Lock()
		delete(p2pProviderState.busy, uniq)
		p2pProviderState.mu.Unlock()
	}()

	host, basePort := p2pHostPortNum(normalizeHostPort(rAddr, "0"))
	if host == "" || basePort == 0 || basePort+2 > 65535 {
		return
	}
	uc, err := net.ListenUDP("udp", &net.UDPAddr{IP: nil, Port: 0})
	if err != nil {
		return
	}
	keepOpen := false
	defer func() {
		if !keepOpen {
			_ = uc.Close()
		}
	}()

	targets := make([]*net.UDPAddr, 3)
	for i := 0; i < 3; i++ {
		ta, rerr := net.ResolveUDPAddr("udp", net.JoinHostPort(host, strconv.Itoa(basePort+i)))
		if rerr != nil {
			return
		}
		targets[i] = ta
	}
	regMsg := []byte(keyStr + "*#*p2pp*#*")
	for round := 0; round < 3; round++ {
		for _, ta := range targets {
			_, _ = uc.WriteToUDP(regMsg, ta)
		}
		time.Sleep(120 * time.Millisecond)
	}

	// 收集三个端口槽位返回的访问端映射地址
	remotes := make([]string, 3)
	remoteMap := map[string]int{targets[0].String(): 0, targets[1].String(): 1, targets[2].String(): 2}
	deadline := time.Now().Add(12 * time.Second)
	buf := make([]byte, 2048)
	for time.Now().Before(deadline) {
		_ = uc.SetReadDeadline(time.Now().Add(1 * time.Second))
		n, src, rerr := uc.ReadFromUDP(buf)
		if rerr != nil {
			continue
		}
		if idx, ok := remoteMap[src.String()]; ok && remotes[idx] == "" {
			remotes[idx] = strings.TrimSpace(string(buf[:n]))
		}
		if remotes[0] != "" && remotes[1] != "" && remotes[2] != "" {
			break
		}
	}
	// 缺失槽位以已获取的地址补齐，保证单侧回包缺失时仍可进入打洞尝试
	var first string
	for _, s := range remotes {
		if s != "" {
			first = s
			break
		}
	}
	if first == "" {
		return
	}
	for i := range remotes {
		if remotes[i] == "" {
			remotes[i] = first
		}
	}
	_ = uc.SetReadDeadline(time.Time{})

	peer, ok := p2pPunchNegotiate(uc, remotes[0], remotes[1], remotes[2])
	if !ok {
		return
	}
	keepOpen = runP2PProviderKCPMux(uc, peer)
}

func p2pPunchNegotiate(uc *net.UDPConn, r1, r2, r3 string) (string, bool) {
	interval := p2pCalcInterval(r1, r2, r3)
	stop := make(chan struct{})
	defer close(stop)

	// 1) 主预测地址定时发送连接探测 "p2pc"
	go func() {
		target := p2pNextAddr(r3, interval)
		if target == "" {
			target = r3
		}
		ua, err := net.ResolveUDPAddr("udp", target)
		if err != nil {
			return
		}
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				_, _ = uc.WriteToUDP([]byte("p2pc"), ua)
			}
		}
	}()

	// 2) 端口有跳变（对称型 NAT）时并行做预测端口区间扫描碰撞
	if interval != 0 {
		host, p3 := p2pHostPortNum(r3)
		minP, maxP := p3, p3+interval*50
		if minP > maxP {
			minP, maxP = maxP, minP
		}
		if minP < 1024 {
			minP = 1024
		}
		if maxP > 65535 {
			maxP = 65535
		}
		if maxP > minP {
			ports := make([]int, maxP-minP+1)
			for i := range ports {
				ports[i] = minP + i
			}
			rand.Shuffle(len(ports), func(i, j int) { ports[i], ports[j] = ports[j], ports[i] })
			nScan := len(ports)
			if nScan > 50 {
				nScan = 50
			}
			for i := 0; i < nScan; i++ {
				port := ports[i]
				go func(p int) {
					ua, err := net.ResolveUDPAddr("udp", net.JoinHostPort(host, strconv.Itoa(p)))
					if err != nil {
						return
					}
					time.Sleep(time.Duration(i%10) * 10 * time.Millisecond)
					t := time.NewTicker(2 * time.Second)
					defer t.Stop()
					for {
						select {
						case <-stop:
							return
						case <-t.C:
							_, _ = uc.WriteToUDP([]byte("p2pc"), ua)
						}
					}
				}(port)
			}
		}
	}

	// 3) 交互 p2pc / p2ps / p2pe 握手标记
	repliedAt := make(map[string]time.Time)
	var replyMu sync.Mutex
	deadline := time.Now().Add(15 * time.Second)
	buf := make([]byte, 64)
	for time.Now().Before(deadline) {
		_ = uc.SetReadDeadline(time.Now().Add(1 * time.Second))
		n, src, err := uc.ReadFromUDP(buf)
		if err != nil {
			continue
		}
		switch string(buf[:n]) {
		case "p2ps":
			for i := 0; i < 20; i++ {
				_, _ = uc.WriteToUDP([]byte("p2pe"), src)
			}
			_ = uc.SetReadDeadline(time.Time{})
			return src.String(), true
		case "p2pe":
			_ = uc.SetReadDeadline(time.Time{})
			return src.String(), true
		case "p2pc":
			srcStr := src.String()
			replyMu.Lock()
			last, seen := repliedAt[srcStr]
			if !seen || time.Since(last) > 5*time.Second {
				repliedAt[srcStr] = time.Now()
				replyMu.Unlock()
				go func(dst *net.UDPAddr) {
					for k := 0; k < 20; k++ {
						select {
						case <-stop:
							return
						default:
							_, _ = uc.WriteToUDP([]byte("p2ps"), dst)
							time.Sleep(150 * time.Millisecond)
						}
					}
				}(src)
			} else {
				replyMu.Unlock()
			}
		}
	}
	return "", false
}

func runP2PProviderKCPMux(uc *net.UDPConn, peerAddr string) bool {
	kl := newKCPListenerWithConn(uc, nil, 150, 3)
	defer kl.Close()

	type acceptRes struct {
		s *kcpSession
		e error
	}
	type resultBox struct {
		ch chan acceptRes
	}
	box := &resultBox{ch: make(chan acceptRes, 4)}
	go func() {
		for {
			s, e := kl.AcceptKCP()
			select {
			case box.ch <- acceptRes{s: s, e: e}:
			default:
			}
			if e != nil {
				return
			}
		}
	}()

	timer := time.NewTimer(25 * time.Second)
	defer timer.Stop()
	var sess *kcpSession
	for sess == nil {
		select {
		case r := <-box.ch:
			if r.e != nil || r.s == nil {
				return false
			}
			// 优先接受打洞得到的目标对端地址发起的 KCP 会话
			if r.s.RemoteAddr() != nil && r.s.RemoteAddr().String() != peerAddr {
				continue
			}
			sess = r.s
		case <-timer.C:
			return false
		}
	}
	defer sess.Close()

	// 对齐数据面 KCP 会话参数（流模式、1024 窗口、NoDelay(1,10,2,1)、MTU 1600、ACK 立即发）
	sess.SetStreamMode(true)
	sess.SetWindowSize(1024, 1024)
	sess.SetNoDelay(1, 10, 2, 1)
	sess.SetMtu(1600)
	sess.SetACKNoDelay(true)
	sess.SetWriteDelay(false)

	m := newMuxSession(sess, bufio.NewReaderSize(sess, 0x8000))
	m.setIdleTimeout(120 * time.Second)
	_ = m.serve()
	return true
}
