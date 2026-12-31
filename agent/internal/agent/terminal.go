package agent

import (
	"os/exec"
	"runtime"
	"sync"
)

func shellExec(command string) (string, error) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/c", command)
		hideCmd(cmd)
	} else {
		cmd = exec.Command("/bin/sh", "-c", command)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		// 与原版一致：非零退出码（无论 stdout/stderr 是否有输出）统一按失败返回，
		// 由上层封装为 exit status N 错误，服务端返回 code=-1。
		return "", err
	}
	return string(out), nil
}

// handleTerminalRaw 处理 Terminal.Ws 的 raw 流：首条消息已是 terminal 信封，
// 后续双方直接收发原始字节（不加密、无长度前缀）。
func handleTerminalRaw(st *muxStream) {
	sh, err := startPTYShell()
	if err != nil {
		dbg("start pty: %v", err)
		st.sendFIN()
		return
	}
	var closeOnce sync.Once
	closeShell := func() { closeOnce.Do(func() { sh.Close() }) }
	finOnce := false
	sendFin := func() {
		if !finOnce {
			finOnce = true
			st.sendFIN()
		}
	}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rerr := sh.Read(buf)
			if n > 0 {
				if werr := st.writeRawStream(buf[:n]); werr != nil {
					break
				}
			}
			if rerr != nil {
				break
			}
		}
		sendFin()
		closeShell()
	}()
	buf := make([]byte, 4096)
	for {
		n, rerr := st.readRaw(buf)
		if n > 0 {
			if _, werr := sh.Write(buf[:n]); werr != nil {
				break
			}
		}
		if rerr != nil {
			break
		}
	}
	closeShell()
	sendFin()
}

type shellIO interface {
	Read([]byte) (int, error)
	Write([]byte) (int, error)
	Close()
}
