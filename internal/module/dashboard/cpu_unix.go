//go:build linux || darwin

package dashboard

import (
	"os"
	"strconv"
	"strings"
)

// cpuTimes 取 (user+sys, idle) 的 jiffies 累计值（linux：/proc/stat 第一行）。
func cpuTimes() ([2]uint64, bool) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return [2]uint64{}, false
	}
	fields := strings.Fields(string(b))
	if len(fields) < 5 || fields[0] != "cpu" {
		return [2]uint64{}, false
	}
	var out [2]uint64
	for i := 1; i < len(fields) && i <= 8; i++ {
		v, err := strconv.ParseUint(fields[i], 10, 64)
		if err != nil {
			return [2]uint64{}, false
		}
		if i == 4 { // idle
			out[1] += v
		} else if i <= 3 || i >= 7 { // user/nice/system + irq/softirq
			out[0] += v
		}
	}
	return out, true
}
