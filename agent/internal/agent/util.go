package agent

import (
	"crypto/md5"
	"encoding/hex"
	"runtime"
	"time"
)

func md5HexString(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

const debugLog = false

func dbg(format string, args ...any) {}

func platformName() string {
	arch := runtime.GOARCH
	return runtime.GOOS + "_" + arch
}

func sleepSeconds(sec int) {
	if sec <= 0 {
		sec = 1
	}
	time.Sleep(time.Duration(sec) * time.Second)
}
