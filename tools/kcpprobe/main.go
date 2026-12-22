// kcpprobe —— kcp 虚连接的探针：握手 + conf 登记 + role 连接上发任意字节序列。
//
//	kcp 监听器参数（第 79 轮实测）：AES blockcrypt(key=md5hex(salt)) + FEC(10,3)
//	握手：C>S ShortLen("4.9.3") ×2 → S>C 32B 会话密钥 → C>S 32B 客户端密钥 → S>C "sucs"
//	之后线上是「虚连接」裸字节流（没有 AEAD、没有外层长度头）：
//	  4 字节 flag（clse/conf/main/chan）
//	  5/13 字节控制帧、7 字节数据/心跳头 + 载荷
//
// 用法（容器内）：
//
//	go run ./tools/kcpprobe -addr 127.0.0.1:25555 -salt s -vkey k -role chan \
//	    -conf HostName=kcpprobe -seq 0601000000 -wait 800
package main

import (
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"crypto/md5"

	kcp "github.com/xtaci/kcp-go/v5"
)

func md5hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

func dial(addr, salt string) (*kcp.UDPSession, error) {
	bc, err := kcp.NewAESBlockCrypt([]byte(md5hex(salt)))
	if err != nil {
		return nil, err
	}
	c, err := kcp.DialWithOptions(addr, bc, 10, 3)
	if err != nil {
		return nil, err
	}
	c.SetStreamMode(true)
	c.SetWindowSize(1024, 1024)
	c.SetReadBuffer(2048)
	c.SetWriteBuffer(2048)
	c.SetNoDelay(0, 10, 0, 1)
	c.SetACKNoDelay(true)
	return c, nil
}

func shortLen(s []byte) []byte {
	out := make([]byte, 4+len(s))
	out[0] = byte(len(s))
	out[1] = byte(len(s) >> 8)
	out[2] = byte(len(s) >> 16)
	out[3] = byte(len(s) >> 24)
	copy(out[4:], s)
	return out
}

// handshake 走完 kcp 握手，返回已就绪的连接。
func handshake(addr, salt, vkey string) (*kcp.UDPSession, error) {
	c, err := dial(addr, salt)
	if err != nil {
		return nil, err
	}
	for i := 0; i < 2; i++ {
		if _, err := c.Write(shortLen([]byte("4.9.3"))); err != nil {
			return nil, err
		}
	}
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	key := make([]byte, 32)
	if _, err := io.ReadFull(c, key); err != nil {
		return nil, fmt.Errorf("读会话密钥: %v", err)
	}
	if _, err := c.Write([]byte(md5hex(vkey))); err != nil {
		return nil, err
	}
	// 官方回 sucs 前要做 IP 归属地查询（opendata.baidu.com），网络慢时会拖过 3 秒
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil {
		return nil, fmt.Errorf("读 sucs: %v", err)
	}
	if string(buf) != "sucs" {
		return nil, fmt.Errorf("sucs 不对: %q", buf)
	}
	_ = c.SetReadDeadline(time.Time{})
	return c, nil
}

// drain 读一段时间内的所有字节。
func drain(c *kcp.UDPSession, d time.Duration) []byte {
	var out []byte
	end := time.Now().Add(d)
	for {
		remain := time.Until(end)
		if remain <= 0 {
			break
		}
		_ = c.SetReadDeadline(time.Now().Add(remain))
		b := make([]byte, 65536)
		n, err := c.Read(b)
		if n > 0 {
			out = append(out, b[:n]...)
		}
		if err != nil {
			break
		}
	}
	_ = c.SetReadDeadline(time.Time{})
	return out
}

// register 用一条 conf 连接登记一个客户端（HostName=host），返回是否成功。
func register(addr, salt, vkey, host string) error {
	c, err := handshake(addr, salt, vkey)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.Write([]byte("conf")); err != nil {
		return err
	}
	drain(c, 300*time.Millisecond)
	js := []byte(`{"HostName":"` + host + `"}`)
	if _, err := c.Write([]byte("conf")); err != nil {
		return err
	}
	if _, err := c.Write(shortLen(js)); err != nil {
		return err
	}
	out := drain(c, 800*time.Millisecond)
	if len(out) == 0 {
		return fmt.Errorf("conf 没有应答")
	}
	return nil
}

func main() {
	addr := flag.String("addr", "127.0.0.1:25555", "kcp 监听地址")
	salt := flag.String("salt", "", "监听器 EncryptSalt")
	vkey := flag.String("vkey", "", "监听器 Vkey")
	host := flag.String("host", "", "conf 登记的 HostName（空就不登记）")
	role := flag.String("role", "chan", "main / chan / conf / 空")
	seq := flag.String("seq", "", "逗号分隔的十六进制字节串（依次发）")
	wait := flag.Int("wait", 800, "发完后读多少毫秒")
	flag.Parse()

	if *host != "" {
		if err := register(*addr, *salt, *vkey, *host); err != nil {
			fmt.Println("REG-ERR", err)
			os.Exit(1)
		}
	}
	c, err := handshake(*addr, *salt, *vkey)
	if err != nil {
		fmt.Println("HS-ERR", err)
		os.Exit(1)
	}
	defer c.Close()
	if *role != "" {
		if _, err := c.Write([]byte(*role)); err != nil {
			fmt.Println("ROLE-ERR", err)
			os.Exit(1)
		}
		drain(c, 300*time.Millisecond)
	}
	if *seq != "" {
		for _, h := range strings.Split(*seq, ",") {
			b, err := hex.DecodeString(strings.TrimSpace(h))
			if err != nil {
				fmt.Println("HEX-ERR", err)
				os.Exit(1)
			}
			if _, err := c.Write(b); err != nil {
				fmt.Println("SEND-ERR", err)
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	out := drain(c, time.Duration(*wait)*time.Millisecond)
	fmt.Printf("OUT %s\n", hex.EncodeToString(out))
}
