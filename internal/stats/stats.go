// Package stats 保存进程内的累加计数，供 /dashboard/info 使用。
//
// 为什么是"累加"而不是"当前条数"：实测原程序的 tcpC/udpCount 只增不减
// ——加两条 tcp 隧道后 tcpC=2，把隧道全删掉仍然还是 2（重启才归零）。
// 所以它们统计的是"启动以来创建过多少条该模式的隧道"。
package stats

import (
	"sync"
	"time"
)

var (
	mu     sync.Mutex
	tunnel = map[string]int{}
)

// CountTunnel 记录一次隧道创建（按模式累加）。
func CountTunnel(mode string) {
	mu.Lock()
	tunnel[mode]++
	mu.Unlock()
}

// Tunnel 取某模式隧道的累加数。
func Tunnel(mode string) int {
	mu.Lock()
	defer mu.Unlock()
	return tunnel[mode]
}

// 令牌桶模型（第 42 轮实测重写）。
//
// 原程序的 Rate.PyZh_GL 是**每个客户端一条**令牌桶的余量：
//
//	容量 = (clients.RateLimit ?: 16384) * 1024 字节   （RateLimit=0 表示不限速，用默认 16384 KiB/s）
//	新建客户端 → 桶是满的
//	该客户端每被服务一次远端请求（= 服务端给它开一个 16384 KiB 的窗口）→ 桶被预留光，变 0
//	回填速度 = RateLimit 字节/秒，RateLimit=0 时不回填，所以此后一直是 0
//
// 证据（官方 4.9.3，fresh 进程 + fresh 客户端）：
//   - 客户端刚上线、一次请求都没发：连读三次都是 16777216（不是"进程第一次读列表"才给满值）；
//   - 发一次 /file/ls（哪怕失败）之后立刻变 0，再读还是 0；
//   - 之前二十来轮看到的"t+10s 之后一路 0"其实是那些客户端**已经在跑请求**，不是时间因素。
//
// 旧实现按"进程第一次读列表 + 3 秒窗口"近似，会让长时间运行后新连上的客户端显示 0（官方是满值）。
var (
	rateMu   sync.Mutex
	rateSeen = map[int]time.Time{} // clientID → 本进程第一次"看见"它的时刻
	rateUsed = map[int]bool{}      // clientID → 桶是否已被预留光（服务过请求）
)

// rateWindow 是"桶还是满的"那段时间。实测原程序这个值很短（几百毫秒到几秒）：
// 同一进程里连续读列表，前几次读到 16777216，再往后就一直是 0；新接入的客户端
// 又会重新给一段满值。所以按**每个客户端各自**的窗口算。
const rateWindow = 3 * time.Second

// RateConnect 在客户端接入（conf 帧被接受）时调用：它的窗口从这一刻重新开始。
func RateConnect(clientID int) {
	rateMu.Lock()
	rateSeen[clientID] = time.Now()
	delete(rateUsed, clientID)
	rateMu.Unlock()
}

// RateDisconnect 断线时不改状态（窗口/预留都保留，跟原程序"离线行有时仍显示 0"一致）。
func RateDisconnect(clientID int) {}

// RateReserve 记录"该客户端被服务了一次请求"，桶从此视为空。
func RateReserve(clientID int) {
	rateMu.Lock()
	rateUsed[clientID] = true
	rateMu.Unlock()
}

// RateOf 返回该客户端当前的令牌桶余量（字节）。
//
// 容量 = (clients.RateLimit ?: 16384) * 1024。规则（第 42 轮实测，官方 4.9.3）：
//
//   - 刚接入 / 本进程第一次列到它之后的 rateWindow 内 → 满值；
//   - 之后、或被服务过一次请求之后 → 0（回填速度 RateLimit 字节/秒，
//     RateLimit=0 时等于不回填，所以长期是 0）。
//
// 注意桶是**每客户端一条**的：旧实现用一个进程级标志，导致长时间运行后再连上来的
// 客户端也显示 0（官方会给满值）。
func RateOf(clientID int, rateLimit int) int64 {
	now := time.Now()
	rateMu.Lock()
	seen, has := rateSeen[clientID]
	if !has {
		rateSeen[clientID] = now
		seen = now
	}
	used := rateUsed[clientID]
	rateMu.Unlock()
	if used || now.Sub(seen) >= rateWindow {
		return 0
	}
	return capacityOf(rateLimit)
}

// RateTimes 记录 conf 里 Rate 字段的形状（第 131 轮实测官方 8083）：
//
//	conf 里带 `"Rate": {...}`（空对象、任意值都算；非 null 的 JSON 对象）
//	    → 令牌桶直接是空的（PyZh_GL=0，相当于上线即被预留），之后也不再是满值；
//	conf 里没有 Rate / `"Rate": null`
//	    → 与旧模型一致：rateWindow 内满值 (RateLimit?:16384)*1024，之后 0。
//
// 实测：RateLimit=123 且带 Rate 对象 → 列表立刻 0（持续）；RateLimit=123 且
// Rate=null/缺省 → 满值 125952；RateLimit=0 且 Rate={} → 16777216。容量仍按
// **Read 时**最新的 RateLimit 算（conf 里 RateLimit 写入后再读一次列表即变）。
func RateSeenWithRate(clientID int, hasRateObj bool, rateLimit int) {
	rateMu.Lock()
	// 只在下发 conf 时 RateLimit 非 0 且带 Rate 对象才判空桶；RateLimit=0（不限速）
	// 时 Rate 对象不影响，仍是满值（第 131 轮 rate_normal 对拍）。
	if hasRateObj && rateLimit != 0 {
		rateUsed[clientID] = true
	} else {
		delete(rateUsed, clientID)
	}
	rateSeen[clientID] = time.Now()
	rateMu.Unlock()
}

func capacityOf(rateLimit int) int64 {
	if rateLimit == 0 {
		rateLimit = defaultRateLimitKB
	}
	return int64(rateLimit) * 1024
}

// defaultRateLimitKB 与 model.defaultRateLimitKB 同值（16384 KiB/s，不限速时的默认档）。
const defaultRateLimitKB = 16384
