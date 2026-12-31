//go:build linux

package agent

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

// runPluginPlatform 对齐原版 Linux PluginRun 行为：
//   - 普通 ELF/exe 文件：写临时可执行文件并运行，参数用空白切分，返回 stdout+stderr；
//   - .so（共享对象）：用 memfd_create 落在内存（无 memfd 时回退临时文件），
//     通过 LD_PRELOAD 让 /bin/ls 加载（原版探针：cmdline=/bin/ls，procArg 被忽略）；
//   - 输出为空时统一返回错误 "no stdOut"。
func runPluginPlatform(data []byte, name, procArg, _ string) (string, error) {
	ext := strings.ToLower(filepath.Ext(name))
	if ext == ".so" {
		return runPreloadPlugin(data)
	}
	return runTempExecPlugin(data, name, procArg)
}

func runTempExecPlugin(data []byte, name, procArg string) (string, error) {
	dir, err := os.MkdirTemp("", "vshl-plugin-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if name == "" {
		name = "plugin"
	}
	p := filepath.Join(dir, filepath.Base(name))
	if err := os.WriteFile(p, data, 0755); err != nil {
		return "", err
	}
	args := strings.Fields(procArg)
	cmd := exec.Command(p, args...)
	cmd.Dir = dir
	out, runErr := cmd.CombinedOutput()
	if runErr != nil && len(out) == 0 {
		return "", runErr
	}
	if len(out) == 0 {
		return "", pluginNoStdout()
	}
	return string(out), nil
}

// memfdCreate 调用 memfd_create（不设 CLOEXEC，fd 需传给子进程 /proc/self/fd/N）。
func memfdCreate(name string) (int, error) {
	var sysno uintptr
	switch runtime.GOARCH {
	case "amd64":
		sysno = 319
	case "386":
		sysno = 356
	case "arm":
		sysno = 385
	case "arm64":
		sysno = 279
	default:
		return -1, errors.New("memfd_create unsupported")
	}
	np, err := syscall.BytePtrFromString(name)
	if err != nil {
		return -1, err
	}
	fd, _, errno := syscall.Syscall(sysno, uintptr(unsafe.Pointer(np)), 0, 0)
	if errno != 0 {
		return -1, errno
	}
	return int(fd), nil
}

func runPreloadPlugin(data []byte) (string, error) {
	memfd := true
	fd, err := memfdCreate("plugin.so")
	if err != nil {
		memfd = false
	}
	var preload string
	var tmpFile string
	if memfd {
		off := 0
		for off < len(data) {
			n, werr := syscall.Write(fd, data[off:])
			if werr != nil {
				_ = syscall.Close(fd)
				return "", werr
			}
			if n <= 0 {
				_ = syscall.Close(fd)
				return "", errors.New("write memfd failed")
			}
			off += n
		}
		f := os.NewFile(uintptr(fd), "plugin.so")
		defer f.Close()
		cmd := exec.Command("/bin/ls")
		cmd.ExtraFiles = []*os.File{f} // 子进程 fd=3 → /proc/self/fd/3
		cmd.Env = setEnv(cmd.Env, "LD_PRELOAD", "/proc/self/fd/3")
		out, runErr := cmd.CombinedOutput()
		if runErr != nil && len(out) == 0 {
			return "", runErr
		}
		if len(out) == 0 {
			return "", pluginNoStdout()
		}
		return string(out), nil
	}
	// memfd 不可用回退临时文件
	dir, err := os.MkdirTemp("", "vshl-so-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	tmpFile = filepath.Join(dir, "plugin.so")
	if err := os.WriteFile(tmpFile, data, 0755); err != nil {
		return "", err
	}
	preload = tmpFile
	cmd := exec.Command("/bin/ls")
	cmd.Env = setEnv(cmd.Env, "LD_PRELOAD", preload)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil && len(out) == 0 {
		return "", runErr
	}
	if len(out) == 0 {
		return "", pluginNoStdout()
	}
	return string(out), nil
}
