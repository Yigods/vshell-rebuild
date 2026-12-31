package remote

// Windows 终端/Shell 输出的 GBK↔UTF-8 转码。
//
// 浏览器 WebSocket 的 Text 帧要求严格 UTF-8；部分 Windows 客户端（以及自研 agent
// 的 cmd 管道）输出的是 OEM CP936(GBK)。这里对输出做自适应解码：先按 UTF-8 校验，
// 合法就原样透传（官方 ConPTY agent / 新 Delphi 客户端都是 UTF-8），不合法再按 GBK
// 解码；输入方向只在已判定为 GBK 模式时把 UTF-8 转回 GBK。
//
// gbk_table.bin 是 Python gbk 编解码生成的映射表：lead 0x81..0xFE ×
// trail 0x40..0xFE（跳过 0x7F），每项 uint16 LE = Unicode 码点，无效为 U+FFFD。

import (
	_ "embed"
	"encoding/binary"
	"strings"
	"sync"
)

//go:embed gbk_table.bin
var gbkTable []byte

func gbkIndex(b1, b2 byte) int {
	return (int(b1)-0x81)*190 + (int(b2) - 0x40 - b2Skip(int(b2)))
}

func b2Skip(b int) int {
	if b > 0x7F {
		return 1
	}
	return 0
}

// decodeGBK 把 GBK 字节串转成 UTF-8 字符串（非法序列按 U+FFFD）。
func decodeGBK(b []byte) string {
	var sb strings.Builder
	sb.Grow(len(b) * 3 / 2)
	for i := 0; i < len(b); {
		c := b[i]
		if c < 0x80 {
			sb.WriteByte(c)
			i++
			continue
		}
		if c >= 0x81 && c <= 0xFE && i+1 < len(b) {
			c2 := b[i+1]
			if c2 >= 0x40 && c2 <= 0xFE && c2 != 0x7F {
				off := gbkIndex(c, c2) * 2
				if off+2 <= len(gbkTable) {
					r := rune(binary.LittleEndian.Uint16(gbkTable[off : off+2]))
					sb.WriteRune(r)
					i += 2
					continue
				}
			}
		}
		sb.WriteRune('\uFFFD')
		i++
	}
	return sb.String()
}

// termOutputDecoder 是终端输出（stream→WS）的自适应解码器：
//   - UTF-8 模式（1）：合法 UTF-8 + ANSI 序列原样透传（跨块截断的多字节暂存）；
//   - GBK 模式（2）：CP936 字节流按块解码为 UTF-8（半个双字节暂存）。
type termOutputDecoder struct {
	mode    int // 0=未知（仅见过 ASCII）、1=UTF-8 透传、2=GBK→UTF-8
	pending []byte
	hasGBK  bool
	gbkPend byte
}

// Mode 返回当前识别到的模式（0=未知 / 1=UTF-8 透传 / 2=GBK→UTF-8）。
func (d *termOutputDecoder) Mode() int { return d.mode }

// Decode 解码一段输出字节，返回可安全发送的 UTF-8 文本（可能为空串）。
func (d *termOutputDecoder) Decode(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	switch d.mode {
	case 1:
		return d.decodeUTF8(b)
	case 2:
		return d.decodeGBK(b)
	}
	ascii := true
	for _, c := range b {
		if c >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return string(b)
	}
	probe := append(append([]byte(nil), d.pending...), b...)
	valid, incomplete := utf8Probe(probe)
	if valid {
		d.mode = 1
		d.pending = nil
		return d.decodeUTF8(probe)
	}
	if incomplete {
		d.pending = probe
		return ""
	}
	d.mode = 2
	d.pending = nil
	return d.decodeGBK(probe)
}

// utf8Probe 判断 buf 是否为（可能尾部不完整的）合法 UTF-8。
func utf8Probe(buf []byte) (valid, incomplete bool) {
	i := 0
	for i < len(buf) {
		c := buf[i]
		if c < 0x80 {
			i++
			continue
		}
		need := 0
		switch {
		case c&0xE0 == 0xC0:
			need = 2
		case c&0xF0 == 0xE0:
			need = 3
		case c&0xF8 == 0xF0:
			need = 4
		default:
			return false, false
		}
		if i+need > len(buf) {
			for j := i + 1; j < len(buf); j++ {
				if buf[j]&0xC0 != 0x80 {
					return false, false
				}
			}
			return false, true
		}
		for j := i + 1; j < i+need; j++ {
			if buf[j]&0xC0 != 0x80 {
				return false, false
			}
		}
		i += need
	}
	return true, false
}

// decodeUTF8 透传合法 UTF-8，块尾不完整序列暂存到下一块。
func (d *termOutputDecoder) decodeUTF8(b []byte) string {
	buf := append(append([]byte(nil), d.pending...), b...)
	d.pending = nil
	cut := len(buf)
	for back := 1; back <= 3 && back <= len(buf); back++ {
		c := buf[len(buf)-back]
		if c < 0x80 {
			cut = len(buf)
			break
		}
		if c&0xC0 == 0x80 {
			continue
		}
		need := 1
		switch {
		case c&0xE0 == 0xC0:
			need = 2
		case c&0xF0 == 0xE0:
			need = 3
		case c&0xF8 == 0xF0:
			need = 4
		}
		if back < need {
			cut = len(buf) - back
		} else {
			cut = len(buf)
		}
		break
	}
	if cut < len(buf) {
		d.pending = append([]byte(nil), buf[cut:]...)
		buf = buf[:cut]
	}
	return string(buf)
}

func (d *termOutputDecoder) decodeGBK(b []byte) string {
	var src []byte
	if d.hasGBK {
		src = make([]byte, 0, len(b)+1)
		src = append(src, d.gbkPend)
		src = append(src, b...)
		d.hasGBK = false
	} else {
		src = b
	}
	var sb strings.Builder
	sb.Grow(len(src) * 3 / 2)
	for i := 0; i < len(src); {
		c := src[i]
		if c < 0x80 {
			sb.WriteByte(c)
			i++
			continue
		}
		if c >= 0x81 && c <= 0xFE {
			if i+1 >= len(src) {
				d.gbkPend = c
				d.hasGBK = true
				break
			}
			c2 := src[i+1]
			if c2 >= 0x40 && c2 <= 0xFE && c2 != 0x7F {
				off := gbkIndex(c, c2) * 2
				if off+2 <= len(gbkTable) {
					sb.WriteRune(rune(uint16(gbkTable[off]) | uint16(gbkTable[off+1])<<8))
					i += 2
					continue
				}
			}
			sb.WriteRune('\uFFFD')
			i++
			continue
		}
		sb.WriteRune('\uFFFD')
		i++
	}
	return sb.String()
}

var (
	gbkEncOnce  sync.Once
	gbkEncTable map[rune][2]byte
)

func gbkEncodeTable() map[rune][2]byte {
	gbkEncOnce.Do(func() {
		m := make(map[rune][2]byte, 24000)
		for b1 := 0x81; b1 <= 0xFE; b1++ {
			for b2 := 0x40; b2 <= 0xFE; b2++ {
				if b2 == 0x7F {
					continue
				}
				off := gbkIndex(byte(b1), byte(b2)) * 2
				if off+2 > len(gbkTable) {
					continue
				}
				r := rune(uint16(gbkTable[off]) | uint16(gbkTable[off+1])<<8)
				if r == 0xFFFD || r == 0 {
					continue
				}
				if _, ok := m[r]; !ok {
					m[r] = [2]byte{byte(b1), byte(b2)}
				}
			}
		}
		gbkEncTable = m
	})
	return gbkEncTable
}

// encodeGBK 把 UTF-8 字符串编码为 GBK 字节；无法映射的字符用 '?' 代替。
func encodeGBK(s string) []byte {
	tbl := gbkEncodeTable()
	out := make([]byte, 0, len(s))
	for _, r := range s {
		if r < 0x80 {
			out = append(out, byte(r))
			continue
		}
		if b, ok := tbl[r]; ok {
			out = append(out, b[0], b[1])
			continue
		}
		out = append(out, '?')
	}
	return out
}
