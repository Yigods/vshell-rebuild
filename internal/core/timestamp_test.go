package core

import (
	"testing"
	"time"
)

// 服务端 ping 时间戳必须与 Go time.RFC3339Nano 一致（长度随小数尾零变化，
// 典型 29/30 字节）；官方某些时刻是 29 字节（kcp_diff 曾抓到 1d00），
// 固定 .000000000 会永远 30 字节，和官方不一致。
func TestPingTimeMatchesRFC3339NanoRules(t *testing.T) {
	times := []struct {
		ns   int
		want int
	}{
		{123400000, 25}, // .1234Z
		{123456789, 30}, // .123456789Z
		{120000000, 23}, // .12Z（尾零去掉）
		{100000000, 22}, // .1Z
		{0, 20},         // 无小数
	}
	for _, tc := range times {
		tm := time.Date(2026, 12, 16, 5, 0, 0, tc.ns, time.UTC)
		got := formatPingTime(tm)
		if len(got) != tc.want {
			t.Fatalf("ns=%d formatPingTime=%q len=%d want len=%d", tc.ns, got, len(got), tc.want)
		}
		if got != tm.Format(time.RFC3339Nano) {
			t.Fatalf("ns=%d got=%q want RFC3339Nano %q", tc.ns, got, tm.Format(time.RFC3339Nano))
		}
	}
}
