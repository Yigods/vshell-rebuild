//go:build !linux || !proto_ebpf

package agent

import "errors"

// 非 Linux 平台无 eBPF 支持；仅在配置 e=true 时提示（正向模板在 Linux 专用）。
func startEBPFForListen(listenAddr string) ([]string, error) {
	return nil, errors.New("ebpf only supported on linux")
}
