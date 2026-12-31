package main

import (
	"sync"

	"core/internal/agent"
)

var startOnce sync.Once

// init 在 DLL 加载时启动 agent（原版 c-shared DLL 的导出符号 _cgo_dummy_export 由 Go runtime 提供）。
func init() {
	startOnce.Do(func() {
		go agent.Run()
	})
}

func main() {}
