// The MIT License (MIT)
//
// Copyright (c) 2015 xtaci
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

// THE GENERALIZED REED-SOLOMON FEC SCHEME
//
// Encoding:
// -----------
// Message:         | M1 | M2 | M3 | M4 |
// Generate Parity: | P1 | P2 |
// Encoded Codeword:| M1 | M2 | M3 | M4 | P1 | P2 |
//
// Decoding with Erasures:
// ------------------------
// Received:        | M1 | ?? | M3 | M4 | P1 | ?? |
// Erasures:        |    | E1 |    |    |    | E2 |
// Syndromes:       S1, S2, ...
// Error Locator:   Λ(x) = ...
// Correct Erasures:Determine values for E1 (M2) and E2 (P2).
// Corrected:       | M1 | M2 | M3 | M4 | P1 | P2 |

package agent

// 解码器（fecDecoder/shardHeap）按 github.com/xtaci/kcp-go/v5 v5.6.30 移植，编码器（fecEncoder）按
// v5.6.30 一致实现；原版二进制符号含 qA_Hrgvavu_.Len/Less/Swap/Push/Pop（= kcp-go v5.6.22+ 的 shardHeap）。
// MIT License, Copyright (c) 2015 xtaci；去掉外部依赖以保持重建版“纯 Go 标准库”，协议/线格式一致。

import (
	"container/heap"
	"encoding/binary"
	"log"
	"sync/atomic"
	"time"
)

// kcpFecLegacyPadDefault：本 agent 解服务端来包时按清零 padding 解码（服务端 encoder 已修复）。
var kcpFecLegacyPadDefault = false

const (
	fecHeaderSize      = 6
	fecHeaderSizePlus2 = fecHeaderSize + 2 // plus 2B data size
	typeData           = 0xf1
	typeParity         = 0xf2
	fecExpire          = 60000
	rxFECMulti         = 3 // FEC keeps rxFECMulti* (dataShard+parityShard) ordered packets in memory
	maxShardSets       = 3 // v5.6.30 解码器保留最近 3 个分片组的 shardHeap
)

// fecPacket is a decoded FEC packet
type fecPacket []byte

func (bts fecPacket) seqid() uint32 { return binary.LittleEndian.Uint32(bts) }
func (bts fecPacket) flag() uint16  { return binary.LittleEndian.Uint16(bts[4:]) }
func (bts fecPacket) data() []byte  { return bts[6:] }

// shardHeap holds a corelated set of datashards from the peers
type shardHeap struct {
	elements []fecPacket
	marks    map[uint32]struct{} // to avoid duplicates
}

func newShardHeap() *shardHeap {
	h := &shardHeap{
		marks: make(map[uint32]struct{}),
	}
	heap.Init(h)
	return h
}

func (h *shardHeap) Len() int { return len(h.elements) }

func (h *shardHeap) Less(i, j int) bool {
	return _itimediff(h.elements[j].seqid(), h.elements[i].seqid()) > 0
}

func (h *shardHeap) Swap(i, j int) { h.elements[i], h.elements[j] = h.elements[j], h.elements[i] }
func (h *shardHeap) Push(x interface{}) {
	h.elements = append(h.elements, x.(fecPacket))
	h.marks[x.(fecPacket).seqid()] = struct{}{}
}

func (h *shardHeap) Pop() interface{} {
	n := len(h.elements)
	x := h.elements[n-1]
	h.elements = h.elements[0 : n-1]
	delete(h.marks, x.seqid())
	return x
}

func (h *shardHeap) Has(sn uint32) bool {
	_, exists := h.marks[sn]
	return exists
}

// fecDecoder for decoding incoming packets
type fecDecoder struct {
	rxlimit      int // queue size limit
	dataShards   int
	parityShards int
	shardSize    int
	shardSet     map[uint32]*shardHeap // shardMap[initial shard id] = shardHeap

	// record the latest recovered shard id
	// the shards smaller than this one will be discarded
	minShardId uint32

	// caches
	decodeCache [][]byte
	flagCache   []bool

	// 原版 agent 的 encoder 不清 shardCache 尾部残留字节：按 slot 维护其 shardCache 镜像，
	// FEC 恢复时用镜像向量（本组数据 + 旧残留）参与 RS 运算，复刻对端实际算出的 parity。
	mirrors    [][]byte
	mirrorSeq  []uint32
	mirrorSet  []bool
	workIsData []bool
	workSeq    []uint32
	// slotKnown[k]：slot k 镜像缓冲的可信前缀长度。-1=整块可信；>=0 时仅 [0,slotKnown) 可信
	// （该 slot 曾有写入因丢包/无法恢复而没看到，之后的残留尾字节未知）。
	slotKnown  []int
	tmpPresent []bool
	// legacyPad=true：对端是原版（不清 padding）encoder，按镜像向量做 RS 恢复；
	// false：对端使用修复后的清零 padding encoder（本项目编码器 / 单测）。
	legacyPad bool

	// RS decoder
	codec rsEncoder

	// auto tune fec parameter
	autoTune   autoTune
	shouldTune bool
}

func newFECDecoder(dataShards, parityShards int) *fecDecoder {
	if dataShards <= 0 || parityShards <= 0 {
		return nil
	}

	dec := new(fecDecoder)
	dec.dataShards = dataShards
	dec.parityShards = parityShards
	dec.shardSize = dataShards + parityShards
	dec.shardSet = make(map[uint32]*shardHeap)
	codec, err := newRSCodec(dataShards, parityShards)
	if err != nil {
		return nil
	}
	dec.codec = codec
	dec.decodeCache = make([][]byte, dec.shardSize)
	dec.flagCache = make([]bool, dec.shardSize)
	dec.legacyPad = kcpFecLegacyPadDefault
	dec.initMirrors()
	return dec
}

// initMirrors 重置“原版 encoder shardCache”镜像（初始全 0，对应 encoder 刚 make 的缓冲）。
func (dec *fecDecoder) initMirrors() {
	dec.prepareMirrors(nil, nil, nil, nil)
}

// prepareMirrors 在 autotune 修改分片参数时调整镜像数组大小，但保留各 slot 已有内容
// （调参前收到的头几个 data 分片 slot = seq，调参后仍是同一 slot，残留必须保留）。
func (dec *fecDecoder) prepareMirrors(oldM [][]byte, oldSeq []uint32, oldSet []bool, oldKnown []int) {
	dec.mirrors = make([][]byte, dec.dataShards)
	dec.mirrorSeq = make([]uint32, dec.dataShards)
	dec.mirrorSet = make([]bool, dec.dataShards)
	dec.slotKnown = make([]int, dec.dataShards)
	for k := range dec.mirrors {
		dec.slotKnown[k] = -1
		if k < len(oldM) && oldM[k] != nil {
			dec.mirrors[k] = oldM[k]
			if k < len(oldSeq) {
				dec.mirrorSeq[k] = oldSeq[k]
			}
			if k < len(oldSet) {
				dec.mirrorSet[k] = oldSet[k]
			}
			if k < len(oldKnown) {
				dec.slotKnown[k] = oldKnown[k]
			}
		} else {
			dec.mirrors[k] = make([]byte, mtuLimit)
		}
	}
	dec.workIsData = make([]bool, dec.shardSize)
	dec.workSeq = make([]uint32, dec.shardSize)
	dec.tmpPresent = make([]bool, dec.dataShards)
}

// markMissSlot：slot k 发生了一次“没看到的写入”（丢包且未恢复），镜像尾部不再可信。
func (dec *fecDecoder) markMissSlot(k int) {
	if k >= 0 && k < len(dec.slotKnown) {
		dec.slotKnown[k] = 0
	}
}

// mirrorWrite 复刻原版 encoder 对 shardCache[slot] 的写入：只覆盖前缀，不清尾部残留。
// 仅接受比该 slot 已记录更新的 seqid（乱序旧包不覆盖）。
func (dec *fecDecoder) mirrorWrite(seqid uint32, vec []byte) {
	if dec.dataShards <= 0 || dec.shardSize <= 0 {
		return
	}
	slot := int(seqid % uint32(dec.shardSize))
	if slot >= dec.dataShards || len(vec) > len(dec.mirrors[slot]) {
		return
	}
	if dec.mirrorSet[slot] && _itimediff(seqid, dec.mirrorSeq[slot]) <= 0 {
		return
	}
	copy(dec.mirrors[slot], vec)
	dec.mirrorSeq[slot] = seqid
	dec.mirrorSet[slot] = true
	if dec.slotKnown[slot] >= 0 {
		// 已知写入覆盖前缀；[len(vec), ...) 是否仍未知由之前状态决定
		dec.slotKnown[slot] = len(vec)
	}
}

// decode a fec packet
func (dec *fecDecoder) decode(in fecPacket) (recovered [][]byte) {
	// sample to auto FEC tuner
	if in.flag() == typeData {
		dec.autoTune.Sample(true, in.seqid())
	} else {
		dec.autoTune.Sample(false, in.seqid())
	}

	// check if FEC parameters is out of sync
	if int(in.seqid())%dec.shardSize < dec.dataShards {
		if in.flag() != typeData { // expect typeData
			dec.shouldTune = true
		}
	} else {
		if in.flag() != typeParity {
			dec.shouldTune = true
		}
	}

	// if signal is out-of-sync, try to detect the pattern in the signal
	if dec.shouldTune {
		autoDS := dec.autoTune.FindPeriod(true)
		autoPS := dec.autoTune.FindPeriod(false)

		// edges found, we can tune parameters now
		if autoDS > 0 && autoPS > 0 && autoDS < 256 && autoPS < 256 {
			// and make sure it's different
			if autoDS != dec.dataShards || autoPS != dec.parityShards {
				dec.dataShards = autoDS
				dec.parityShards = autoPS
				dec.shardSize = autoDS + autoPS
				dec.shardSet = make(map[uint32]*shardHeap)
				codec, err := newRSCodec(autoDS, autoPS)
				if err != nil {
					return nil
				}
				dec.codec = codec
				dec.decodeCache = make([][]byte, dec.shardSize)
				dec.flagCache = make([]bool, dec.shardSize)
				dec.prepareMirrors(dec.mirrors, dec.mirrorSeq, dec.mirrorSet, dec.slotKnown)
				// 调参前已收到的数据分片可能不完整（丢包）而无从得知：未收到过的 slot 标为未知，
				// 直到后续收到该 slot 的完整写入并覆盖前缀。
				for k := 0; k < dec.dataShards; k++ {
					if !dec.mirrorSet[k] {
						dec.slotKnown[k] = 0
					}
				}
				dec.shouldTune = false
				if kcpDebug {
					log.Printf("kcp dbg: autotune dataShards=%d parityShards=%d", dec.dataShards, dec.parityShards)
				}
				//log.Println("autotune to :", dec.dataShards, dec.parityShards)
			}
		}
		return nil
	}

	// get shard
	shardId := dec.getShardId(in.seqid())
	if _itimediff(shardId, dec.minShardId) < 0 {
		return nil
	}
	if _itimediff(shardId, dec.minShardId) > 0 && dec.legacyPad {
		// 有更新的分片组到达：之前仍未收集齐的组里缺失的数据 slot 视为漏写（镜像尾部不可信）
		for gid, h := range dec.shardSet {
			if gid == shardId || _itimediff(gid, shardId) > 0 || h.Len() == 0 {
				continue
			}
			present := dec.tmpPresent[:dec.dataShards]
			for k := range present {
				present[k] = false
			}
			for _, e := range h.elements {
				if e.flag() == typeData {
					sl := int(e.seqid() % uint32(dec.shardSize))
					if sl < dec.dataShards {
						present[sl] = true
					}
				}
			}
			for k := 0; k < dec.dataShards; k++ {
				if !present[k] {
					dec.markMissSlot(k)
				}
			}
		}
	}

	shard, ok := dec.shardSet[shardId]
	if !ok {
		shard = newShardHeap()
		dec.shardSet[shardId] = shard
		atomic.AddUint64(&DefaultSnmp.FECShardSet, 1)
	}

	// de-duplicate
	if shard.Has(in.seqid()) {
		return nil
	}

	if dec.legacyPad && in.flag() == typeData {
		dec.mirrorWrite(in.seqid(), in.data())
	}

	// count
	if in.flag() == typeParity {
		atomic.AddUint64(&DefaultSnmp.FECParityShards, 1)
	}

	// insert the packet into the shard heap
	pkt := fecPacket(xmitBuf.Get().([]byte)[:len(in)])
	copy(pkt, in)
	shard.Push(pkt)

	// collected enough shards
	if shard.Len() >= dec.dataShards {
		var numDataShard, maxlen int

		// zero working set for decoding
		shards := dec.decodeCache
		shardsflag := dec.flagCache
		for k := range dec.decodeCache {
			shards[k] = nil
			shardsflag[k] = false
			dec.workIsData[k] = false
			dec.workSeq[k] = 0
		}

		// pop all packets from the shard heap
		for shard.Len() > 0 {
			pkt := shard.Pop().(fecPacket)
			seqid := pkt.seqid()
			slot := int(seqid % uint32(dec.shardSize))
			shards[slot] = pkt.data()
			shardsflag[slot] = true
			dec.workSeq[slot] = seqid
			if pkt.flag() == typeData {
				dec.workIsData[slot] = true
				numDataShard++
			}
			if len(pkt.data()) > maxlen {
				maxlen = len(pkt.data())
			}
		}

		// case 1: if there's no loss on data shards
		if numDataShard == dec.dataShards {
			// do nothing if all shards are present
			atomic.AddUint64(&DefaultSnmp.FECFullShardSet, 1)
		} else { // case 2: loss on data shards, but it's recoverable from parity shards
			// 若 legacy 镜像里某些 slot 曾被漏写且本组需要用到其尾字节，则恢复不可信，整组放弃
			// （交给 KCP 重传，避免把错误数据灌进 KCP 流）。
			trusted := true
			if dec.legacyPad {
				for k := 0; k < dec.dataShards; k++ {
					if dec.workIsData[k] && dec.slotKnown[k] >= 0 && maxlen > dec.slotKnown[k] {
						trusted = false
						break
					}
				}
			}
			if !trusted {
				if dec.legacyPad {
					for k := 0; k < dec.dataShards; k++ {
						if !dec.workIsData[k] {
							dec.markMissSlot(k)
						}
					}
				}
				atomic.AddUint64(&DefaultSnmp.FECErrs, 1)
			} else {
				// 对齐原版 encoder 的向量：数据分片用 mirror（本组数据 + 旧残留尾字节），
				// 缺失分片给空缓冲交给 RS 重建，parity 分片不足 maxlen 时补 0。
				for k := 0; k < dec.shardSize; k++ {
					if dec.legacyPad && k < dec.dataShards && dec.workIsData[k] && maxlen <= len(dec.mirrors[k]) {
						shards[k] = dec.mirrors[k][:maxlen]
						continue
					}
					if shards[k] != nil {
						dlen := len(shards[k])
						if dlen < maxlen {
							shards[k] = shards[k][:maxlen]
							// 兼容 Go 1.20（未内置 clear）：普通循环清零补齐的尾部
							tail := shards[k][dlen:]
							for i := range tail {
								tail[i] = 0
							}
						} else {
							shards[k] = shards[k][:maxlen]
						}
					} else if k < dec.dataShards {
						// prepare memory for the data recovery
						shards[k] = xmitBuf.Get().([]byte)[:0]
					}
				}

				// Reed-Solomon recovery
				if err := dec.codec.ReconstructData(shards); err == nil {
					baseSeq := shardId * uint32(dec.shardSize)
					for k := range shards[:dec.dataShards] {
						if !shardsflag[k] {
							if dec.legacyPad && len(shards[k]) >= 2 {
								// 恢复出的分片同步写回 mirror，保证后续组的残留尾字节一致
								dec.mirrorWrite(baseSeq+uint32(k), shards[k])
							}
							// recovered data should be recycled
							recovered = append(recovered, shards[k])
						}
					}
				} else {
					if dec.legacyPad {
						for k := 0; k < dec.dataShards; k++ {
							if !dec.workIsData[k] {
								dec.markMissSlot(k)
							}
						}
					}
					// record the error, and still keep the seqid monotonic increasing
					atomic.AddUint64(&DefaultSnmp.FECErrs, 1)
				}

				atomic.AddUint64(&DefaultSnmp.FECRecovered, uint64(len(recovered)))
			}
		}

	}

	// update the minimum shard id based on the current shard
	if _itimediff(shardId, dec.minShardId) > 0 {
		dec.minShardId = shardId
		atomic.StoreUint64(&DefaultSnmp.FECShardMin, uint64(dec.minShardId))
	}

	// discard shards that are too old
	dec.flushShards()

	return
}

// getShardId calculates the shard id based on the sequence id
func (dec *fecDecoder) getShardId(seqid uint32) uint32 {
	return seqid / uint32(dec.shardSize)
}

// release recycles buffered packets held by the decoder (Close 路径；v5.6.30 上游无 release，
// 这里保留同名方法以回收 xmitBuf 缓冲，语义与原 v5.6.16 的 release 等价)。
func (dec *fecDecoder) release() {
	for id, sh := range dec.shardSet {
		for _, p := range sh.elements {
			xmitBuf.Put([]byte(p))
		}
		delete(dec.shardSet, id)
	}
}

// flushShards removes shards that are too old from the shardSet
func (dec *fecDecoder) flushShards() {
	for shardId := range dec.shardSet {
		// discard shards that are too old
		if _itimediff(dec.minShardId, shardId) > maxShardSets {
			//println("flushing shard", shardId, "minShardId", dec.minShardId, _itimediff(dec.minShardId, shardId))
			delete(dec.shardSet, shardId)
		}
	}

	atomic.StoreUint64(&DefaultSnmp.FECShardSet, uint64(len(dec.shardSet)))
}

type (
	// fecEncoder for encoding outgoing packets
	fecEncoder struct {
		dataShards   int
		parityShards int
		shardSize    int
		paws         uint32 // Protect Against Wrapped Sequence numbers
		next         uint32 // next seqid

		shardCount int // count the number of datashards collected
		maxSize    int // track maximum data length in datashard

		headerOffset  int // FEC header offset
		payloadOffset int // FEC payload offset

		// caches
		shardCache     [][]byte
		encodeCache    [][]byte
		tsLatestPacket int64

		// RS encoder
		codec rsEncoder
	}
)

func newFECEncoder(dataShards, parityShards, offset int) *fecEncoder {
	if dataShards <= 0 || parityShards <= 0 {
		return nil
	}
	enc := new(fecEncoder)
	enc.dataShards = dataShards
	enc.parityShards = parityShards
	enc.shardSize = dataShards + parityShards
	enc.paws = 0xffffffff / uint32(enc.shardSize) * uint32(enc.shardSize)
	enc.headerOffset = offset
	enc.payloadOffset = enc.headerOffset + fecHeaderSize

	codec, err := newRSCodec(dataShards, parityShards)
	if err != nil {
		return nil
	}
	enc.codec = codec

	// caches
	enc.encodeCache = make([][]byte, enc.shardSize)
	enc.shardCache = make([][]byte, enc.shardSize)
	for k := range enc.shardCache {
		enc.shardCache[k] = make([]byte, mtuLimit)
	}
	return enc
}

// encodes the packet, outputs parity shards if we have collected quorum datashards
// notice: the contents of 'ps' will be re-written in successive calling
func (enc *fecEncoder) encode(b []byte, rto uint32) (ps [][]byte) {
	// The header format:
	// | FEC SEQID(4B) | FEC TYPE(2B) | SIZE (2B) | PAYLOAD(SIZE-2) |
	// |<-headerOffset                |<-payloadOffset
	enc.markData(b[enc.headerOffset:])
	binary.LittleEndian.PutUint16(b[enc.payloadOffset:], uint16(len(b[enc.payloadOffset:])))

	// copy data from payloadOffset to fec shard cache
	sz := len(b)
	enc.shardCache[enc.shardCount] = enc.shardCache[enc.shardCount][:sz]
	copy(enc.shardCache[enc.shardCount][enc.payloadOffset:], b[enc.payloadOffset:])
	enc.shardCount++

	// track max datashard length
	if sz > enc.maxSize {
		enc.maxSize = sz
	}

	//  Generation of Reed-Solomon Erasure Code
	now := time.Now().UnixMilli()
	if enc.shardCount == enc.dataShards {
		// generate the rs-code only if the data is continuous.
		if now-enc.tsLatestPacket < int64(rto) {
			// 注意：本 agent 的 encoder 故意保持原版“不清 shardCache 尾部残留”的行为，
			// 以便重建服务端的 legacyPad 镜像解码器（按原版残余模型恢复）能正确解出丢包分片；
			// 若未来服务端关闭镜像兼容，这里再加 clear(尾部) 对齐标准零填充。

			// construct equal-sized slice with stripped header
			cache := enc.encodeCache
			for k := range cache {
				cache[k] = enc.shardCache[k][enc.payloadOffset:enc.maxSize]
			}

			// encoding
			if err := enc.codec.Encode(cache); err == nil {
				ps = enc.shardCache[enc.dataShards:]
				for k := range ps {
					enc.markParity(ps[k][enc.headerOffset:])
					ps[k] = ps[k][:enc.maxSize]
				}
			}
		} else {
			// through we do not send non-continuous parity shard, we still increase the next value
			// to keep the seqid aligned with 0 start
			enc.next = (enc.next + uint32(enc.parityShards)) % enc.paws
		}

		// counters resetting
		enc.shardCount = 0
		enc.maxSize = 0
	}

	enc.tsLatestPacket = now

	return
}

func (enc *fecEncoder) markData(data []byte) {
	binary.LittleEndian.PutUint32(data, enc.next)
	binary.LittleEndian.PutUint16(data[4:], typeData)
	enc.next++
}

func (enc *fecEncoder) markParity(data []byte) {
	binary.LittleEndian.PutUint32(data, enc.next)
	binary.LittleEndian.PutUint16(data[4:], typeParity)
	// sequence wrap will only happen at parity shard
	enc.next = (enc.next + 1) % enc.paws
}
