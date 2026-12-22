//go:build !windows

package dashboard

import "syscall"

// diskUsedPercent 返回 path 所在分区的已用百分比。
func diskUsedPercent(path string) int {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0
	}
	if st.Blocks == 0 {
		return 0
	}
	// 四舍五入（实测 16.6% → 17；截断会得到 16）
	return int(((st.Blocks-st.Bfree)*100 + st.Blocks/2) / st.Blocks)
}
