//go:build !windows

package agent

// windowsDrivesString 在非 Windows 平台无意义，返回空串。
func windowsDrivesString() string { return "" }
