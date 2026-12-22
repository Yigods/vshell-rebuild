// 握手帧密钥/算法探测：用 AEAD 认证成功与否来判定「密钥派生 + 算法 + 布局」。
package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"golang.org/x/crypto/chacha20poly1305"
)

var (
	vkey   = "zzzzzzzzzzzzzzzz"
	salt   = "ssssssss"
	server = "127.0.0.1:18892"
	typ    = "tcp"
)

// 抓包里 S>C 的第一条 3c 帧（60 字节 payload）
const sampleHex = "99479dd9869548303bedf9db086f4982b35b6447cc2c60c6dc8d50c8a85bbb868b1738b99bd1520529faaac94fbfbee8352832e80639c2906afddda6"

func h16(s string) []byte  { x := md5.Sum([]byte(s)); return x[:] }
func h20(s string) []byte  { x := sha1.Sum([]byte(s)); return x[:] }
func h32(s string) []byte  { x := sha256.Sum256([]byte(s)); return x[:] }
func hx16(s string) []byte { return []byte(hex.EncodeToString(h16(s))) } // 32 ascii
func hx32(s string) []byte { return []byte(hex.EncodeToString(h32(s))) } // 64 ascii

var parts = []string{vkey, salt, "4.9.3", "vshell", "VShell", server, typ, "zz", "s"}

// 生成候选 key：所有 1~3 段的拼接，用 "", ":", "|" 连接，再取 md5/sha1/sha256/raw。
func candidates() map[string][]byte {
	out := map[string][]byte{}
	seps := []string{"", ":", "|", "-"}
	bodies := map[string]string{}
	for _, a := range parts {
		bodies[a] = a
		for _, s1 := range seps {
			for _, b := range parts {
				if a == b {
					continue
				}
				bodies[a+s1+b] = a + s1 + b
			}
		}
	}
	// 三段（只取 vkey/salt/版本/地址的组合，避免组合爆炸）
	tri := []string{vkey, salt, "4.9.3", "vshell"}
	for _, a := range tri {
		for _, b := range tri {
			for _, c := range tri {
				if a == b || b == c {
					continue
				}
				for _, s1 := range seps {
					for _, s2 := range seps {
						bodies[a+s1+b+s2+c] = a + s1 + b + s2 + c
					}
				}
			}
		}
	}
	add := func(name string, b []byte) {
		switch len(b) {
		case 16, 24, 32:
			out[name] = b
		}
	}
	for body := range bodies {
		add("md5("+body+")", h16(body))
		add("sha1[:16]("+body+")", h20(body)[:16])
		add("sha1[:20]("+body+")", h20(body)[:20])
		add("sha256("+body+")", h32(body))
		add("md5hex("+body+")", hx16(body))
		add("raw("+body+")", []byte(body))
	}
	// 二次哈希
	for body := range bodies {
		add("md5(md5("+body+"))", h16(hex.EncodeToString(h16(body))))
		add("md5hex(md5hex("+body+"))", hx16(hex.EncodeToString(h16(body))))
		add("sha256(md5("+body+"))", h32(hex.EncodeToString(h16(body))))
		add("md5(sha256("+body+")", h16(hex.EncodeToString(h32(body))))
	}
	return out
}

func ads(data []byte) map[string][]byte {
	m := map[string][]byte{}
	m["nil"] = nil
	var le, be [4]byte
	binary.LittleEndian.PutUint32(le[:], uint32(len(data)))
	binary.BigEndian.PutUint32(be[:], uint32(len(data)))
	m["lenLE"] = le[:]
	m["lenBE"] = be[:]
	m["vkey"] = []byte(vkey)
	m["salt"] = []byte(salt)
	return m
}

func tryAESGCM(k, data, ad []byte, nonceLen int) ([]byte, bool) {
	blk, err := aes.NewCipher(k)
	if err != nil {
		return nil, false
	}
	g, err := cipher.NewGCMWithNonceSize(blk, nonceLen)
	if err != nil || len(data) < g.NonceSize()+g.Overhead() {
		return nil, false
	}
	n := data[:g.NonceSize()]
	pt, err := g.Open(nil, n, data[g.NonceSize():], ad)
	if err != nil {
		return nil, false
	}
	return pt, true
}

func tryChaCha(k, data, ad []byte) ([]byte, bool) {
	aead, err := chacha20poly1305.New(k)
	if err != nil || len(data) < aead.NonceSize()+aead.Overhead() {
		return nil, false
	}
	n := data[:aead.NonceSize()]
	pt, err := aead.Open(nil, n, data[aead.NonceSize():], ad)
	if err != nil {
		return nil, false
	}
	return pt, true
}

func decodeCapture() {
	salt := "ssssssss"
	// conn#1 的完整交互（顺序）
	frames := []struct {
		tag string
		hex string
	}{
		{"C>S", "2500000037121c8ad5a3ec590b90fc76f0d724fc05842f9b9ec9a75d13590c88d9133abfe98ebc003425000000596f2de6ad43e9175b60a85c4bfd37e5ac082177a4c02dc655d20fbbad4797bf93e2e2b91d"},
		{"S>C", "3c00000099479dd9869548303bedf9db086f4982b35b6447cc2c60c6dc8d50c8a85bbb868b1738b99bd1520529faaac94fbfbee8352832e80639c2906afddda6"},
		{"C>S", "3c0000005927cbf7d9a12c1689c19d85616cb7d9f98762cb8004222fa5c06aeebddd89d077bb57ac897f781cdd8e1e6e824c1de424295b918f82f0b840e86522"},
		{"S>C", "20000000846102d8db7578a01ff65aa41b0222392768346c54e2db9ae471fd28cd17a73b"},
		{"C>S", "2000000033842bbeb5830b5efae4e39e561afc6c1f6a1888148733080f4fce57cfd616d2"},
		{"S>C", "1d000000dcd6b771b0053b08c2368ec762daf35762b1f7d69b684c33973027eb11"},
		{"C>S", "4a0100002c93d4d8bd85e54f8305bd0100d867a5c46aaf253f894b1bf023b4360b2ebefeff9192a136cb3c6c64e1bb54af337f7d8cb8ba22771d85095c0d36ed8627f070b4ddb23a694da8700c10c3dcbaa508419e381d9320eaaf2a19a34c71e766662cc5f10f8ff4e0c9e798f5c2d792c413e75ec8f1ee4873c8ade68a6804148de0ceb85a0849a6872a98c4f56cee58d6c34705c6e06748495d495f14901ec8bcf97b656c25ffd98b3f86106e93757ee36391d52b2057ffd9705caf735af87f150b574dff2a05cab6f18d0da6f33149df4756372471a30df0acd95d40af47e628c7cf269bf135c25518ace7bb6868525a5ab343ea5a2a24c0c60c4374d2310e919a2c6dce56d716b0e71edc1ac8b7722295156cc4c6431c9ad2dd8fe8a9ec0d324efc1741026850e561d1cb20cb88c808543836731bc8561dd3f9a107418bd8b6595e20343fe8b3805324f329"},
		{"S>C", "1d000000fe65cf8ebf6ef9b8160415123e5f29c0a378622d9b3b4ae39f486a95292c000000c842fef81faa6e33526ab6fd884f99c0c2adaf62a634c5c8cc8a9318ca03b0bfddb1b824acacc1b8dbd0602b"},
	}
	kSalt := md5hex(salt)
	fmt.Printf("md5hex(salt) = %s\n", kSalt)
	serverKey, clientKey := "", ""
	for _, f := range frames {
		raw, _ := hex.DecodeString(f.hex)
		fr, _ := splitFrames(raw)
		for _, p := range fr {
			line := fmt.Sprintf("%s len=%3d", f.tag, len(p))
			done := false
			if pt, err := open(salt, p); err == nil {
				line += fmt.Sprintf("  [salt] %q", pt)
				done = true
				if len(pt) == 32 {
					if f.tag == "S>C" && serverKey == "" {
						serverKey = string(pt)
					}
					if f.tag == "C>S" && clientKey == "" {
						clientKey = string(pt)
					}
				}
			}
			if serverKey != "" {
				if pt, err := open(serverKey, p); err == nil {
					line += fmt.Sprintf("  [srvKey] %q", pt)
					done = true
				}
			}
			if clientKey != "" {
				if pt, err := open(clientKey, p); err == nil {
					line += fmt.Sprintf("  [cliKey] %q", pt)
					done = true
				}
			}
			if !done {
				line += "  <失败>"
			}
			fmt.Println(line)
		}
	}
	fmt.Printf("serverKey=%s clientKey=%s\n", serverKey, clientKey)
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "salts" {
		trySalts(os.Args[2], []string{"", "s", "ss", "ssssssss", "zzzzzzzz", "zzzzzzzzzzzzzzzz",
			"nnnnnnnnnnnnnnnn", "4.9.3", "vshell", "public", "salt", "vkey", "12345678", "1234567890123456"})
		return
	}
	if len(os.Args) > 2 && os.Args[1] == "dump" {
		salt := "ssssssss"
		if len(os.Args) > 3 {
			salt = os.Args[3]
		}
		dumpLog(os.Args[2], salt)
		return
	}
	decodeCapture()
	if false {
		data, _ := hex.DecodeString(strings.TrimSpace(sampleHex))
		ks := candidates()
		fmt.Printf("样本 %d 字节，候选 key %d 个\n", len(data), len(ks))
		hits := 0
		for name, k := range ks {
			for adName, ad := range ads(data) {
				if pt, ok := tryChaCha(k, data, ad); ok {
					fmt.Printf("命中 ChaCha20-Poly1305 key=%s ad=%s 明文=%q\n", name, adName, pt)
					hits++
				}
				for _, nl := range []int{12, 16} {
					if pt, ok := tryAESGCM(k, data, ad, nl); ok {
						fmt.Printf("命中 AES-GCM key=%s ad=%s nonce=%d 明文=%q\n", name, adName, nl, pt)
						hits++
					}
				}
			}
		}
		fmt.Println("命中数", hits)
	}
}
