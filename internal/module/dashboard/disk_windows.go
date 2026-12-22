//go:build windows

package dashboard

import "golang.org/x/sys/windows"

// diskUsedPercent 返回 path 所在卷的已用百分比。
func diskUsedPercent(path string) int {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0
	}
	var free, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, &total, &totalFree); err != nil || total == 0 {
		return 0
	}
	return int((total - free) * 100 / total)
}
