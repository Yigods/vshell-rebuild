// emu 模拟客户端走一遍握手 + 登记，把所有响应打出来，用来对比两个服务端。
// 用法：go run ./tools/emu <port> <salt> <vkey>
package main

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

func md5hex(s string) string { h := md5.Sum([]byte(s)); return hex.EncodeToString(h[:]) }

func codec(salt string) (cipher.AEAD, error) {
	b, err := aes.NewCipher([]byte(md5hex(salt)))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithNonceSize(b, 12)
}

func frame(a cipher.AEAD, pt []byte) []byte {
	n := []byte("0123456789ab")
	ct := a.Seal(nil, n, pt, nil)
	out := make([]byte, 4, 4+len(n)+len(ct))
	binary.LittleEndian.PutUint32(out, uint32(len(n)+len(ct)))
	out = append(out, n...)
	return append(out, ct...)
}

func readFrame(r *bufio.Reader, a cipher.AEAD) ([]byte, error) {
	h := make([]byte, 4)
	if _, err := io.ReadFull(r, h); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(h)
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return a.Open(nil, buf[:12], buf[12:], nil)
}

func main() {
	addr := "127.0.0.1:" + os.Args[1]
	salt, vkey := os.Args[2], os.Args[3]
	a, err := codec(salt)
	if err != nil {
		panic(err)
	}
	c, err := net.Dial("tcp", addr)
	if err != nil {
		panic(err)
	}
	defer c.Close()
	r := bufio.NewReader(c)
	ver := append([]byte{5, 0, 0, 0}, "4.9.3"...)
	t0 := time.Now()
	_, _ = c.Write(frame(a, ver))
	_, _ = c.Write(frame(a, ver))
	pt, err := readFrame(r, a)
	fmt.Printf("会话密钥 %v (%v) 用时 %v\n", string(pt), err, time.Since(t0))
	_, _ = c.Write(frame(a, []byte(md5hex(vkey))))
	pt, err = readFrame(r, a)
	fmt.Printf("sucs %v (%v)\n", string(pt), err)
	js := `{"Id":0,"IsConnect":false,"VerifyKey":"","Tp":"tcp","Addr":"","Remark":"","Status":false,` +
		`"LocalIP":"1.2.3.4","UserName":"root","HostName":"emu","Location":"","OsName":"linux_amd64",` +
		`"ProcessName":"emu.bin","PingCheckTime":0,"NoStore":false,"NoDisplay":false,"MaxConn":0,"NowConn":0}`
	body := append([]byte("conf"), make([]byte, 4)...)
	binary.LittleEndian.PutUint32(body[4:], uint32(len(js)))
	body = append(body, js...)
	_, _ = c.Write(frame(a, body))
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	t1 := time.Now()
	for i := 0; i < 4; i++ {
		pt, err = readFrame(r, a)
		fmt.Printf("响应 %d: %q 长度=%d 错误=%v 用时=%v\n", i, string(pt), len(pt), err, time.Since(t1))
		t1 = time.Now()
		if err != nil {
			return
		}
	}
}
