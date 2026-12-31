package agent

// kcp-go 移植层共享的全局量（对应原库 pkg.go / snmp.go 的最小实现）。

import (
	"sync"
	"sync/atomic"
)

const mtuLimit = kcpMTULimit

var xmitBuf sync.Pool

func init() {
	xmitBuf.New = func() any { return make([]byte, mtuLimit) }
}

type kcpSnmp struct {
	OutSegs          uint64
	InSegs           uint64
	RetransSegs      uint64
	FastRetransSegs  uint64
	EarlyRetransSegs uint64
	LostSegs         uint64
	RepeatSegs       uint64
	FECShortShards   uint64
	InErrs           uint64
	InCsumErrors     uint64
	InPkts           uint64
	InBytes          uint64
	OutPkts          uint64
	OutBytes         uint64
	FECParityShards  uint64
	FECErrs          uint64
	FECRecovered     uint64
	FECFullShardSet  uint64
	FECShardSet      uint64
	FECShardMin      uint64
	KCPInErrors      uint64
	BytesSent        uint64
	BytesReceived    uint64
	ActiveOpens      uint64
	PassiveOpens     uint64
	CurrEstab        uint64
	MaxConn          uint64
}

var DefaultSnmp = &kcpSnmp{}

var _ = atomic.AddUint64
