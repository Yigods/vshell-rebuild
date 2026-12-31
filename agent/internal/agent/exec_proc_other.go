//go:build !windows

package agent

import (
	"os"
	"os/exec"
)

// hideCmd 非 Windows 平台无需隐藏子进程窗口。
func hideCmd(cmd *exec.Cmd) {}

// platformSelfDelete 非 Windows 平台直接删除自身可执行文件。
func platformSelfDelete(exe string) error {
	return os.Remove(exe)
}
