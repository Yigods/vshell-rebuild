package tunnel

import (
	"encoding/binary"
	"os"
	"strings"
)

// quirkEnabled 解析 VSQUIRK 环境变量（逗号分隔的 quirk 名；"all"/"1" 表示全开）。
// 默认全部关闭：rebuild 在官方会崩的输入上保持稳定。
func quirkEnabled(name string) bool {
	v := os.Getenv("VSQUIRK")
	if v == "" {
		return false
	}
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		if p == name || p == "all" || p == "1" {
			return true
		}
	}
	return false
}

// s5ReplyPayload 解析 clients 在 udp5 流里回的应答帧正文。
//
// 官方 4.9.3（第 127/131 轮实测）：正文按 `[u32 LE len][payload]` 解，只把
// 声明的 len 字节发给 UDP 用户；声明长度超过实际剩余字节时直接越界 panic，
// 进程以 exit 2 静默退出（recover 打印一句 `0.0.0.0 ` 到日志后退出）。
// 触发条件：客户端把 udp5 当普通流回显裸数据帧（FCUDP5=1），裸数据开头是
// socks5 UDP 头 `00 00 00 01`，按 LE 读就是 16MB，必然越界。
//
// 返回 (发给 UDP 的数据, 是否属于官方会崩的越界输入)。默认 rebuild 安全降级：
// 越界时截到实际剩余长度（等价于旧实现的"去掉 4 字节前缀"）；打开
// `VSQUIRK=udp5` 才复刻官方 exit 2 行为。
func s5ReplyPayload(b []byte) (data []byte, crash bool) {
	if len(b) < 4 {
		return b, true
	}
	n := int(binary.LittleEndian.Uint32(b[:4]))
	if n < 0 || n > len(b)-4 {
		return b[4:], true
	}
	return b[4 : 4+n], false
}
