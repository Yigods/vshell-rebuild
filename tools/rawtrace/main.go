// rawtrace：按真实客户端的顺序往监听器发帧，然后把服务端回的每一帧解密打出来，
// 用来对比官方与重建版在「握手之后到底谁先说话」上的差别。
//
//	go run ./tools/rawtrace -addr 127.0.0.1:27097 -vkey tvkey1234567890 -salt tsalt -wait 3s
package main

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"
)

func md5hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

func codec(salt string) cipher.AEAD {
	blk, err := aes.NewCipher([]byte(md5hex(salt)))
	if err != nil {
		panic(err)
	}
	g, err := cipher.NewGCM(blk)
	if err != nil {
		panic(err)
	}
	return g
}

func seal(g cipher.AEAD, pt []byte) []byte {
	nonce := make([]byte, g.NonceSize())
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	ct := g.Seal(nil, nonce, pt, nil)
	buf := make([]byte, 4+len(nonce)+len(ct))
	binary.LittleEndian.PutUint32(buf, uint32(len(nonce)+len(ct)))
	copy(buf[4:], nonce)
	copy(buf[4+len(nonce):], ct)
	return buf
}

// -dec 模式：把给定的 payload 十六进制串按候选密钥逐个尝试解密。
func decMode(payloads []string, keys []string) {
	for _, hx := range payloads {
		raw, err := hex.DecodeString(hx)
		if err != nil {
			fmt.Println("bad hex:", hx, err)
			continue
		}
		for _, k := range keys {
			for _, cand := range keyCandidates(k) {
				blk, err := aes.NewCipher(cand.key)
				if err != nil {
					continue
				}
				g, err := cipher.NewGCM(blk)
				if err != nil {
					continue
				}
				// 非随机数位置/长度都试一遍：前 12、后 12、前 16
				layouts := []struct {
					name  string
					nonce []byte
					ct    []byte
				}{
					{"nonce12@head", raw[:12], raw[12:]},
					{"nonce12@tail", raw[len(raw)-12:], raw[:len(raw)-12]},
				}
				if len(raw) > 16+g.Overhead() {
					layouts = append(layouts, struct {
						name  string
						nonce []byte
						ct    []byte
					}{"nonce16@head", raw[:16], raw[16:]})
				}
				for _, L := range layouts {
					if len(L.ct) < g.Overhead() {
						continue
					}
					gg := g
					if len(L.nonce) != g.NonceSize() {
						if gg, err = cipher.NewGCMWithNonceSize(blk, len(L.nonce)); err != nil {
							continue
						}
					}
					if pt, err := gg.Open(nil, L.nonce, L.ct, nil); err == nil {
						fmt.Printf("%s/%s payload=%dB 明文=%q\n", cand.desc, L.name, len(raw), string(pt))
					}
				}
			}
		}
	}
}

// streamMode 读代理日志（"C>S 12.3ms 82 <hex>"），按 [4B len][payload] 切帧后逐帧解密。
func streamMode(path, salt string) {
	blk, err := aes.NewCipher([]byte(md5hex(salt)))
	if err != nil {
		panic(err)
	}
	g, err := cipher.NewGCM(blk)
	if err != nil {
		panic(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Println("read:", err)
		return
	}
	// 每个方向各自留一份残余缓冲：代理日志是按 read/write 边界切的行，一帧
	// 可能被拆到两行里，跨行必须接着上次剩下的字节继续切。
	//
	// **残余缓冲要按连接分开**：代理日志里同时有多条连接在交错写行，只按方向
	// 存残余的话，A 连接剩下的半个帧会跟 B 连接的帧拼在一起，解出来全是"解密
	// 失败"。这里用 "--- conn N" 切段，段号一起当 key。
	res := map[string][]byte{}
	conn := "0"
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		// "--- conn 3" 是代理在每条新连接上打的段头，切段用
		if len(f) >= 3 && f[0] == "---" && f[1] == "conn" {
			conn = f[2]
			fmt.Println(line)
			continue
		}
		if len(f) < 4 || (f[0] != "C>S" && f[0] != "S>C") {
			if strings.TrimSpace(line) != "" {
				fmt.Println(line)
			}
			continue
		}
		raw, err := hex.DecodeString(f[3])
		if err != nil {
			continue
		}
		k := conn + "/" + f[0]
		buf := append(res[k], raw...)
		for len(buf) >= 4 {
			n := int(binary.LittleEndian.Uint32(buf))
			if n <= 0 || 4+n > len(buf) {
				break
			}
			body := buf[4 : 4+n]
			buf = buf[4+n:]
			pt, err := g.Open(nil, body[:12], body[12:], nil)
			if err != nil {
				fmt.Printf("%s %8s 帧%3dB 解密失败\n", f[0], f[1], n)
				continue
			}
			txt := string(pt)
			// 限长是为了不把整段文件内容糊到终端上；调 json 的时候要看到全貌，
			// 用 -full 关掉截断。
			if len(pt) > 60 && os.Getenv("RTFULL") == "" {
				txt = txt[:60] + "..."
			}
			if n == 7 || (n > 6 && len(pt) == 7+30) {
				fmt.Printf("%s %8s 帧%3dB 控制 %x\n", f[0], f[1], n, pt)
				continue
			}
			fmt.Printf("%s %8s 帧%3dB %q\n", f[0], f[1], n, txt)
		}
		res[k] = buf
	}
}

func main() {
	stream := flag.String("stream", "", "代理日志文件（逐帧解密）")
	streamSalt := flag.String("stream-salt", "", "该日志用的 EncryptSalt")
	dec := flag.String("dec", "", "要解密的 payload 十六进制串（逗号分隔）")
	keys := flag.String("keys", "tsalt,psalt", "候选 salt（逗号分隔）")
	addr := flag.String("addr", "127.0.0.1:27097", "监听器地址")
	vkey := flag.String("vkey", "tvkey1234567890", "VerifyKey")
	salt := flag.String("salt", "tsalt", "EncryptSalt")
	wait := flag.Duration("wait", 3*time.Second, "读多久")
	ver := flag.String("ver", "4.9.3", "版本号")
	flag.Parse()

	if *stream != "" {
		streamMode(*stream, *streamSalt)
		return
	}
	if *dec != "" {
		decMode(strings.Split(*dec, ","), strings.Split(*keys, ","))
		return
	}
	g := codec(*salt)
	c, err := net.Dial("tcp", *addr)
	if err != nil {
		fmt.Println("dial:", err)
		os.Exit(1)
	}
	defer c.Close()
	t0 := time.Now()
	// 三帧一次写：版本 ×2（明文，4 字节长度前缀）+ 客户端密钥（加密帧）
	verFrame := make([]byte, 4+len(*ver))
	binary.LittleEndian.PutUint32(verFrame, uint32(len(*ver)))
	copy(verFrame[4:], *ver)
	keyFrame := seal(g, []byte(md5hex(*vkey)))
	c.Write(append(append(verFrame, verFrame...), keyFrame...))

	br := bufio.NewReader(c)
	readOne := func() ([]byte, bool) {
		var h [4]byte
		if _, err := io.ReadFull(br, h[:]); err != nil {
			return nil, false
		}
		n := binary.LittleEndian.Uint32(h[:])
		buf := make([]byte, n)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, false
		}
		return buf, true
	}
	deadline := time.Now().Add(*wait)
	for time.Now().Before(deadline) {
		c.SetReadDeadline(deadline)
		buf, ok := readOne()
		if !ok {
			fmt.Printf("%6.1fms 读结束\n", float64(time.Since(t0).Microseconds())/1000)
			return
		}
		pt, err := g.Open(nil, buf[:12], buf[12:], nil)
		if err != nil {
			fmt.Printf("%6.1fms S>C %3d 字节 解密失败: %v raw=%x\n",
				float64(time.Since(t0).Microseconds())/1000, len(buf), err, buf[:min(16, len(buf))])
			continue
		}
		fmt.Printf("%6.1fms S>C %3d 字节 明文 %q\n",
			float64(time.Since(t0).Microseconds())/1000, len(buf), string(pt))
	}
}

type keyCand struct {
	desc string
	key  []byte
}

// keyCandidates 给出一个候选串的各种密钥派生方式（都试一遍）。
func keyCandidates(s string) []keyCand {
	out := []keyCand{}
	if n := len(s); n == 16 || n == 24 || n == 32 {
		out = append(out, keyCand{"raw(" + s + ")", []byte(s)})
	}
	m := md5.Sum([]byte(s))
	out = append(out, keyCand{"md5raw(" + s + ")", m[:]})
	out = append(out, keyCand{"md5hex(" + s + ")", []byte(hex.EncodeToString(m[:]))})
	sh := sha256.Sum256([]byte(s))
	out = append(out, keyCand{"sha256raw(" + s + ")", sh[:]})
	return out
}

func isHex(s string) bool {
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
