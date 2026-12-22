//go:build capdump

package core

import (
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"sync/atomic"
	"time"
)

// SESSDUMP=path：把本进程发/收的每一个明文帧按
// "<unix_ns> <A|B> <idx> <role> <flags|- > <hex>" 记下来，
// 用来在不同服务器实现之间逐帧对齐（A=客户端→服务端，B=服务端→客户端）。
var capFile *os.File
var capIdx atomic.Uint64

func init() {
	p := os.Getenv("SESSDUMP")
	if p == "" {
		return
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		panic(err)
	}
	capFile = f
}

func capTag(s *session) string {
	if s == nil || s.roleNow() == "" {
		return "-"
	}
	return s.roleNow()
}

func capWrite(dir byte, s *session, pt []byte) {
	if capFile == nil {
		return
	}
	n := capIdx.Add(1)
	fmt.Fprintf(capFile, "%d %c %d %s %s\n", time.Now().UnixNano(), dir, n, capTag(s), hex.EncodeToString(pt))
}

func capRead(s *session, pt []byte) { capWrite('A', s, pt) }
func capSend(s *session, pt []byte) { capWrite('B', s, pt) }

// SesseDumpClose 供测试用。
func capClose() {
	if capFile != nil {
		_ = capFile.Sync()
	}
}

var _ = net.Conn(nil)
