// fakesrv 是协议研究用的最小服务端：只做握手、登记、并把收到的每一帧打出来。
// 用法：go run ./tools/fakesrv -port 19070 -salt psalt
package main

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net"
	"sync/atomic"
	"time"
)

var seq int64

func md5hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

type codec struct {
	key  []byte
	aead cipher.AEAD
}

func newCodec(salt string) *codec {
	k := []byte(md5hex(salt))
	b, err := aes.NewCipher(k)
	if err != nil {
		panic(err)
	}
	a, err := cipher.NewGCMWithNonceSize(b, 12)
	if err != nil {
		panic(err)
	}
	return &codec{key: k, aead: a}
}

func (c *codec) write(w io.Writer, pt []byte) error {
	n := make([]byte, 12)
	rand.Read(n)
	ct := c.aead.Seal(nil, n, pt, nil)
	frame := append(n, ct...)
	hdr := make([]byte, 4)
	binary.LittleEndian.PutUint32(hdr, uint32(len(frame)))
	if _, err := w.Write(append(hdr, frame...)); err != nil {
		return err
	}
	return nil
}

func (c *codec) read(r *bufio.Reader) ([]byte, error) {
	h := make([]byte, 4)
	if _, err := io.ReadFull(r, h); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(h)
	if n > 1<<20 {
		return nil, fmt.Errorf("帧太长 %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	if len(buf) < 12 {
		return nil, fmt.Errorf("帧太短")
	}
	return c.aead.Open(nil, buf[:12], buf[12:], nil)
}

func main() {
	port := flag.Int("port", 19070, "监听端口")
	varA := flag.String("a", "", "变体：keyfirst/extra01/noclose")
	salt := flag.String("salt", "psalt", "加密盐")
	flag.Parse()
	ln, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", *port))
	if err != nil {
		panic(err)
	}
	va = *varA
	fmt.Println("监听", *port, "变体", va)
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		n := atomic.AddInt64(&seq, 1)
		go serve(int(n), c, newCodec(*salt))
	}
}

var va string

func serve(id int, c net.Conn, cd *codec) {
	defer c.Close()
	r := bufio.NewReader(c)
	tag := func(s string) { fmt.Printf("%s #%02d %s\n", time.Now().Format("15:04:05.000"), id, s) }
	tag("open")
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	switch va {
	case "acptkey", "acptkeysucs", "dup":
		_ = cd.write(c, []byte(md5hex("4.9.3")))
		tag("先发会话密钥")
	}
	if va == "acptkeysucs" {
		_ = cd.write(c, []byte("sucs"))
		tag("先发 sucs")
	}
	var key string
	got := 0
	for {
		pt, err := cd.read(r)
		if err != nil {
			tag("读失败 " + err.Error())
			return
		}
		if len(pt) == 9 && string(pt[4:]) == "4.9.3" {
			tag("版本帧")
			if got == 0 && va != "acptkey" && va != "acptkeysucs" {
				if err := cd.write(c, []byte(md5hex("4.9.3"))); err != nil {
					return
				}
				tag("发会话密钥")
			}
			if got == 1 && va == "dup" {
				_ = cd.write(c, []byte(md5hex("4.9.3")))
				tag("再发一次会话密钥")
			}
			got++
			continue
		}
		key = string(pt)
		tag("客户端密钥 " + key)
		break
	}
	if va != "acptkeysucs" {
		_ = cd.write(c, []byte("sucs"))
		tag("发 sucs")
	}
	_ = c.SetReadDeadline(time.Time{})
	for {
		pt, err := cd.read(r)
		if err != nil {
			tag("结束 " + err.Error())
			return
		}
		switch {
		case string(pt) == "conf":
			tag("角色 conf")
			_ = cd.write(c, []byte{1})
			body, err := cd.read(r)
			if err != nil {
				return
			}
			tag("conf JSON " + string(body))
			_ = cd.write(c, []byte{1})
			k := fmt.Sprintf("%016x", rand.Int63())
			_ = cd.write(c, []byte(k))
			tag("发 VerifyKey " + k)
			switch va {
			case "extra01":
				_ = cd.write(c, []byte{1})
				tag("多发一个 01")
			case "noclose":
				_ = c.SetReadDeadline(time.Now().Add(60 * time.Second))
				for {
					pt, err := cd.read(r)
					if err != nil {
						tag("noclose 结束 " + err.Error())
						return
					}
					tag(fmt.Sprintf("noclose 收到 %d 字节 %x", len(pt), pt))
				}
			}
			time.Sleep(50 * time.Millisecond)
			return
		case string(pt) == "main" || string(pt) == "chan":
			tag("角色 " + string(pt))
		case len(pt) == 7:
			tag(fmt.Sprintf("7 字节控制 %x", pt))
			if pt[0] == 0 {
				_ = cd.write(c, pt)
				tag("回显 ping")
			}
		default:
			tag(fmt.Sprintf("其他 %d 字节 %x", len(pt), pt))
		}
	}
}
