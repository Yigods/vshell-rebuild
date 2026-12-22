package main

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
)

// dumpLog 读 mitm.log（"时间 方向 长度 hex"），逐帧解密打印。
func atoiSafe(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return -1
		}
		n = n*10 + int(s[i]-'0')
	}
	return n
}

func dumpLog(path, salt string) {
	f, err := os.Open(path)
	if err != nil {
		fmt.Println("打开失败:", err)
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	i := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		parts := strings.Fields(line)
		// 兼容 "时间 方向 长度 hex" 与 "时间 #cid 方向 长度 hex"
		ti := -1
		for i, p := range parts {
			if p == "C>S" || p == "S>C" {
				ti = i
				break
			}
		}
		if ti < 0 || len(parts) < ti+3 {
			continue
		}
		tag := parts[ti]
		if tag != parts[ti] {
			continue
		}
		cid := ""
		if ti > 0 && strings.HasPrefix(parts[ti-1], "#") {
			cid = parts[ti-1]
		}
		parts = []string{parts[0], tag, parts[ti+1], parts[ti+2]}
		raw, err := hex.DecodeString(parts[3])
		if err != nil {
			continue
		}
		var frames [][]byte
		var rest []byte
		if len(raw) == atoiSafe(parts[2]) {
			frames = [][]byte{raw} // mitm 已经按帧切好了
		} else {
			frames, rest = splitFrames(raw)
		}
		for _, p := range frames {
			i++
			pt, err := open(salt, p)
			if err != nil {
				fmt.Printf("%3d %s %s len=%3d <解不开>\n", i, cid, parts[1], len(p))
				continue
			}
			s := string(pt)
			printable := true
			for _, c := range pt {
				if c < 0x20 && c != '\n' && c != '\t' {
					printable = false
					break
				}
			}
			if printable && len(s) > 400 {
				s = s[:400] + "…"
			}
			if printable {
				fmt.Printf("%3d %s %s pt=%3d %q\n", i, cid, parts[1], len(pt), s)
			} else {
				fmt.Printf("%3d %s %s pt=%3d %x | %q\n", i, cid, parts[1], len(pt), pt, s)
			}
		}
		if len(rest) > 0 {
			fmt.Printf("    <残包 %d 字节>\n", len(rest))
		}
	}
}

// trySalts 用多个候选 salt 试着解开一段 payload，报告哪个能过认证。
func trySalts(payloadHex string, salts []string) {
	raw, _ := hex.DecodeString(payloadHex)
	fmt.Printf("样本 %d 字节\n", len(raw))
	for _, s := range salts {
		if pt, err := open(s, raw); err == nil {
			fmt.Printf("  salt=%q -> %q\n", s, pt)
		}
	}
}
