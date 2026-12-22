// Package dashboard 仪表盘模块：客户端/监听/隧道计数、授权信息、系统负载。
package dashboard

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"

	"vshell/rebuild/internal/config"
	"vshell/rebuild/internal/core"
	"vshell/rebuild/internal/httpx"
	"vshell/rebuild/internal/lic"
	"vshell/rebuild/internal/store"
)

// Module 仪表盘。
type Module struct {
	st      *store.Store
	au      *httpx.Auth
	cfg     *config.Config
	lic     *lic.Info
	run     *core.Manager
	version string
}

// New 构造模块。
func New(st *store.Store, au *httpx.Auth, cfg *config.Config, info *lic.Info, run *core.Manager, version string) *Module {
	return &Module{st: st, au: au, cfg: cfg, lic: info, run: run, version: version}
}

// Register 注册路由。
func (m *Module) Register(mux *http.ServeMux) {
	mux.HandleFunc("/api/dashboard/info", m.au.Guard(m.info))
}

// info 字段集与线上 /dashboard/info 完全一致（键名不得改）。
func (m *Module) info(w http.ResponseWriter, r *http.Request) {
	load1, load5, load15 := loadAvg()
	memPct, swapPct := memPercent()
	// disk 用的是**当前工作目录**所在文件系统的占用率（实测 17%，对应 /w；而 "/" 只有 2%），
	// cpu 是非阻塞采样（第一次调用固定 0），都不是内存值——之前这里误把 memPct 当 cpu 用了。
	diskDir := "."
	cpuPct := cpuPercent()

	licTime, clientNum, vip := "", "0", false
	if m.lic != nil {
		licTime = m.lic.LimitedTime
		clientNum = fmt.Sprint(m.lic.ClientNum)
		vip = m.lic.Vip
	}

	httpx.OKSorted(w, map[string]any{
		"clientCount":         m.st.Count("clients"),
		"clientNum":           clientNum,
		"clientOnlineCount":   m.onlineCount(),
		"cpu":                 cpuPct,
		"disk":                diskUsedPercent(diskDir),
		"exportFlowCount":     0,
		"flowStoreInterval":   "",
		"hostCount":           m.st.Count("hosts"),
		"httpProxyCount":      0,
		"httpProxyPort":       "",
		"httpsProxyPort":      "",
		"icmp":                0,
		"icmpmsg":             0,
		"inletFlowCount":      0,
		"io_recv":             0,
		"io_send":             0,
		"ip":                  0,
		"ipLimit":             "",
		"licTime":             licTime,
		"listenerCount":       m.st.Count("listeners"),
		"listenerOnlineCount": m.st.CountOnline("listeners", "Status"),
		"load":                fmt.Sprintf(`{"load1":%g,"load5":%g,"load15":%g}`, load1, load5, load15),
		"logLevel":            m.cfg.GetDefault(config.LogLevel, "7"),
		"logPath":             m.cfg.Get(config.LogPath),
		"p2pCount":            0,
		"p2pPort":             "",
		"secretCount":         0,
		"socks5Count":         m.st.CountTunnelsByMode("socks5"),
		"swap_mem":            swapPct,
		"tcp":                 tcpEstablished(),
		"tcpC":                m.st.CountTunnelsByMode("tcp"),
		"tcpCount":            0,
		"udp":                 0,
		"udpCount":            m.st.CountTunnelsByMode("udp"),
		"udplite":             0,
		"version":             m.version,
		"vip":                 vip,
		"virtual_mem":         memPct,
		"web_basic_auth":      m.cfg.Bool(config.WebBasicAuth, true),
		"web_port":            m.cfg.GetDefault(config.WebPort, "8083"),
	})
}

// tcpEstablished 数 /proc/net/tcp 与 /proc/net/tcp6 里状态 01(ESTABLISHED) 的行数，
// 也就是 **整个网络命名空间**内已建立的 TCP 套接字个数（来源是 gopsutil 的
// net.Connections("tcp") 再按状态过滤）。
//
// 三条实测证据（官方 4.9.3）：
//   - 常态是 2：因为每次 /dashboard/info 请求自身就是一条回环连接，客户端与服务端
//     两侧在 /proc/net/tcp 里各占一行 → 2。本进程之外的连接不产生 ESTABLISHED 行时
//     一直是 2，所以早先误判成"常量"。
//   - 另外挂 5 条回环连接（两侧共 10 行）→ 变成 12；IPv6 的 5 条 → 同样 12，说明
//     tcp6 一起数。
//   - 只有 LISTEN 的监听套接字不计入（bind 一个再听，值仍是 2）。
//
// 同组的 udp/udplite/icmp/ip 恒 0：gopsutil 的 udp 行状态是 "NONE"，过不了
// ESTABLISHED 过滤，udplite/icmp/ip 在 Linux 上没有对应的 /proc/net 文件（返回 nil）。
// 实测 bind 一个 UDP、再来一个 connect 过的 UDP 且发过包，udp 依然是 0。
func tcpEstablished() int {
	n := 0
	for _, p := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for i, line := range strings.Split(string(b), "\n") {
			if i == 0 { // 表头
				continue
			}
			f := strings.Fields(line)
			if len(f) > 3 && f[3] == "01" {
				n++
			}
		}
	}
	return n
}

func loadAvg() (float64, float64, float64) {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, 0, 0
	}
	var a, b2, c float64
	_, _ = fmt.Sscanf(string(b), "%f %f %f", &a, &b2, &c)
	return a, b2, c
}

func memPercent() (int, int) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	var total, free, buffers, cached, sreclaim, shmem, swapTotal, swapFree float64
	for _, line := range strings.Split(string(b), "\n") {
		var key string
		var val float64
		if _, err := fmt.Sscanf(line, "%s %f", &key, &val); err != nil {
			continue
		}
		switch strings.TrimSuffix(key, ":") {
		case "MemTotal":
			total = val
		case "MemFree":
			free = val
		case "Buffers":
			buffers = val
		case "Cached":
			cached = val
		case "SReclaimable":
			sreclaim = val
		case "Shmem":
			shmem = val
		case "SwapTotal":
			swapTotal = val
		case "SwapFree":
			swapFree = val
		}
	}
	// virtual_mem 用的是 gopsutil 的 VirtualMemory().Used 口径：
	//   Used = Total - Free - Buffers - Cached - SReclaimable（**不加 Shmem**）
	// 第 132 轮实测：容器内存占比在 63.4% 时官方 63、我们原来多加了 Shmem（28644kB）
	// 变成 63.78% 四舍五入 64，差 1 个点；去掉 Shmem 后与官方一致。
	// 四舍五入：实测 7.96% 时官方显示 8（截断会得到 7）
	pct := func(used, all float64) int {
		if all <= 0 {
			return 0
		}
		return int(used*100/all + 0.5)
	}
	_ = shmem
	used := total - free - buffers - cached - sreclaim
	return pct(used, total), pct(swapTotal-swapFree, swapTotal)
}

var (
	cpuMu   sync.Mutex
	cpuPrev [2]uint64 // user+sys 的上一采样
)

// cpuPercent 非阻塞采样：没有上一帧时返回 0（原程序第一次调用恒为 0），
// 之后按两次采样的差值算占用率。
func cpuPercent() int {
	cur, ok := cpuTimes()
	if !ok {
		return 0
	}
	cpuMu.Lock()
	prev, had := cpuPrev, cpuPrev[0]|cpuPrev[1] != 0
	cpuPrev = cur
	cpuMu.Unlock()
	if !had {
		return 0
	}
	total := (cur[0] + cur[1]) - (prev[0] + prev[1])
	idle := cur[1] - prev[1]
	if total == 0 {
		return 0
	}
	return int((total - idle) * 100 / total)
}

// onlineCount 在线客户端数：现算（官方库里的 IsConnect 列恒为 0，见 core.OnlineIDs）。
func (m *Module) onlineCount() int {
	if m.run == nil {
		return 0
	}
	ids := m.run.OnlineIDs()
	n := 0
	for id := range ids {
		if _, err := m.st.Client(id); err == nil {
			n++
		}
	}
	return n
}
