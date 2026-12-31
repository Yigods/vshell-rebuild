//go:build !windows

package agent

func tryRunAsWindowsService(runFn func()) bool { return false }
