//go:build windows

package dashboard

// cpuTimes Windows 下先返回空，cpu 恒为 0。
func cpuTimes() ([2]uint64, bool) { return [2]uint64{}, false }
