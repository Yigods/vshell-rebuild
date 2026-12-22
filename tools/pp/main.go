// pp 用一批候选密钥试解单帧，用来判断某条连接到底用的哪个盐。
// 用法：go run ./tools/pp <hexframe>
package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"

	"golang.org/x/crypto/chacha20poly1305"
)

func md5r(s string) []byte { x := md5.Sum([]byte(s)); return x[:] }
func md5x(s string) []byte { x := md5.Sum([]byte(s)); return []byte(hex.EncodeToString(x[:])) }
func sha1r(s string) []byte {
	x := sha1.Sum([]byte(s))
	return x[:]
}
func sha256r(s string) []byte { x := sha256.Sum256([]byte(s)); return x[:] }
func sha256x(s string) []byte {
	x := sha256.Sum256([]byte(s))
	return []byte(hex.EncodeToString(x[:]))
}

func main() {
	frame, _ := hex.DecodeString(os.Args[1])
	seeds := []string{"psalt", "pvkey1234567890", "", "4.9.3",
		"a89a6dc509abfd63bcbed973e249120e", "public"}
	seeds = append(seeds, os.Args[2:]...)
	fns := map[string]func(string) []byte{"raw": func(x string) []byte { return []byte(x) },
		"md5raw": md5r, "md5hex": md5x,
		"sha1raw": sha1r, "sha256raw": sha256r, "sha256hex": sha256x}
	for _, s := range seeds {
		for name, f := range fns {
			k := f(s)
			if len(k) != 16 && len(k) != 24 && len(k) != 32 {
				continue
			}
			b, err := aes.NewCipher(k)
			if err != nil {
				continue
			}
			for _, ns := range []int{12, 8} {
				a, err := cipher.NewGCMWithNonceSize(b, ns)
				if err != nil || len(frame) < ns+16 {
					continue
				}
				if pt, err := a.Open(nil, frame[:ns], frame[ns:], nil); err == nil {
					fmt.Printf("命中 seed=%q %s nonce=%d -> %q\n", s, name, ns, pt)
				}
			}
			if ca, err := chacha20poly1305.New(k); err == nil && len(frame) >= 28 {
				if pt, err := ca.Open(nil, frame[:12], frame[12:], nil); err == nil {
					fmt.Printf("命中-chacha seed=%q %s -> %q\n", s, name, pt)
				}
			}
		}
	}
	fmt.Println("完")
}
