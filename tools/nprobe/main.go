// nprobe：通知/定位触发顺序探针。按阶段（conf/main/chan）逐条建连，
// 每步打印时间戳，配合抓包桩观察官方 B 站定位与钉钉/企业微信通知的触发点。
package main

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

func md5hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

type codec struct{ aead cipher.AEAD }

func newCodec(salt string) *codec {
	blk, _ := aes.NewCipher([]byte(md5hex(salt)))
	g, _ := cipher.NewGCM(blk)
	return &codec{g}
}

func (c *codec) encode(pt []byte) []byte {
	nonce := make([]byte, c.aead.NonceSize())
	for i := range nonce {
		nonce[i] = byte(time.Now().UnixNano() >> (i * 3))
	}
	nonce[0] &= 0x7f
	ct := c.aead.Seal(nil, nonce, pt, nil)
	buf := make([]byte, 4+len(nonce)+len(ct))
	binary.LittleEndian.PutUint32(buf, uint32(len(nonce)+len(ct)))
	copy(buf[4:], nonce)
	copy(buf[4+len(nonce):], ct)
	return buf
}

func (c *codec) read(r *bufio.Reader) ([]byte, error) {
	var l [4]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(l[:])
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	ns := c.aead.NonceSize()
	return c.aead.Open(nil, body[:ns], body[ns:], nil)
}

type conn struct {
	c  net.Conn
	cd *codec
	r  *bufio.Reader
}

var (
	addr, salt, vkey, host, confvk, confloc, confaddr string
	ioMu                                              = make(chan struct{}, 1)
	t0                                                = time.Now()
)

func logf(f string, a ...any) {
	fmt.Printf("%7.3fs "+f+"\n", append([]any{time.Since(t0).Seconds()}, a...)...)
}

func dial() (*conn, error) {
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return nil, err
	}
	cd := newCodec(salt)
	r := bufio.NewReaderSize(c, 64<<10)
	verFrame := []byte{0x05, 0x00, 0x00, 0x00}
	verFrame = append(verFrame, []byte("4.9.3")...)
	ver := cd.encode(verFrame)
	kf := cd.encode([]byte(md5hex(vkey)))
	batch := append(append(ver, ver...), kf...)
	if _, err := c.Write(batch); err != nil {
		c.Close()
		return nil, err
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		pt, err := cd.read(r)
		if err != nil {
			c.Close()
			return nil, err
		}
		if string(pt) == "sucs" {
			break
		}
	}
	_ = c.SetReadDeadline(time.Time{})
	logf("handshake ok")
	return &conn{c, cd, r}, nil
}

func sendFrame(cn *conn, pt []byte) error {
	ioMu <- struct{}{}
	_, err := cn.c.Write(cn.cd.encode(pt))
	<-ioMu
	return err
}

func doConf() *conn {
	for i := 0; i < 20; i++ {
		cn, err := dial()
		if err != nil {
			time.Sleep(300 * time.Millisecond)
			continue
		}
		if err := sendFrame(cn, []byte("conf")); err != nil {
			cn.c.Close()
			continue
		}
		_ = cn.c.SetReadDeadline(time.Now().Add(2 * time.Second))
		pt, err := cn.cd.read(cn.r)
		if err != nil || (len(pt) != 1 || pt[0] != 1) {
			cn.c.Close()
			time.Sleep(300 * time.Millisecond)
			continue
		}
		js, _ := json.Marshal(map[string]any{
			"ConnType": "v", "VerifyKey": confvk, "HostName": host, "UserName": "root",
			"Location": confloc, "Addr": confaddr,
			"OsName": "linux", "Arch": "arm64", "LocalIp": "127.0.0.1", "OsVersion": "6.1.0",
			"Cpu": "8", "Mem": "8589934592", "Disk": "107374182400", "Admin": "1",
			"OnlineTime": time.Now().Format("2006-01-02 15:04:05"), "Remark": host,
			"Version": "4.9.3",
		})
		body := append([]byte("conf"), 0, 0, 0, 0)
		binary.LittleEndian.PutUint32(body[4:], uint32(len(js)))
		body = append(body, js...)
		if err := sendFrame(cn, body); err != nil {
			cn.c.Close()
			continue
		}
		vk := ""
		for i := 0; i < 4; i++ {
			pt, err := cn.cd.read(cn.r)
			if err != nil {
				break
			}
			logf("conf resp frame len=%d %q", len(pt), string(pt))
			if len(pt) >= 4 && len(pt) <= 32 {
				ok := true
				for _, c := range pt {
					if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
						ok = false
					}
				}
				if ok {
					vk = string(pt)
					break
				}
			}
		}
		_ = cn.c.SetReadDeadline(time.Time{})
		logf("conf ok verify=%q", vk)
		return cn
	}
	logf("conf failed")
	return nil
}

func holdRole(role string, keep time.Duration) {
	for i := 0; i < 20; i++ {
		cn, err := dial()
		if err != nil {
			time.Sleep(300 * time.Millisecond)
			continue
		}
		if err := sendFrame(cn, []byte(role)); err != nil {
			cn.c.Close()
			continue
		}
		logf("role %s sent", role)
		// keep alive: read until keep ends, reply ping
		deadline := time.Now().Add(keep)
		go func() {
			time.Sleep(keep)
			cn.c.Close()
		}()
		for time.Now().Before(deadline) {
			_ = cn.c.SetReadDeadline(deadline)
			pt, err := cn.cd.read(cn.r)
			if err != nil {
				break
			}
			if len(pt) >= 5 && pt[0] == 0x00 {
				// echo server time so chan stays alive
				sendFrameRaw(cn, pt)
			}
		}
		logf("role %s done", role)
		return
	}
	logf("role %s failed", role)
}

func sendFrameRaw(cn *conn, pt []byte) {
	// ping reply frame: 08 + 4 bytes ts + 2 bytes len + 8 bytes body copied
	if len(pt) == 7+8 {
		resp := make([]byte, 7+8)
		resp[0] = 0x08
		copy(resp[1:7], pt[1:7])
		copy(resp[7:], pt[7:])
		sendFrame(cn, resp)
	}
}

func main() {
	flag.StringVar(&addr, "addr", "127.0.0.1:19097", "addr")
	flag.StringVar(&salt, "salt", "tsalt", "salt")
	flag.StringVar(&vkey, "vkey", "tvkey1234567890", "vkey")
	flag.StringVar(&host, "host", "np1", "host")
	flag.StringVar(&confvk, "confvk", "", "VerifyKey reported in conf JSON (default=vkey)")
	flag.StringVar(&confloc, "confloc", "", "Location reported in conf JSON")
	flag.StringVar(&confaddr, "confaddr", "", "Addr reported in conf JSON")
	conf := flag.Bool("conf", true, "do conf")
	keepConf := flag.Bool("keepconf", true, "keep conf conn open")
	doMain := flag.Bool("main", false, "open main")
	doChan := flag.Bool("chan", false, "open chan")
	order := flag.String("order", "", "comma list: main,chan (overrides flags if set)")
	delay := flag.Duration("delay", 500*time.Millisecond, "delay between phases")
	keep := flag.Duration("keep", 2*time.Second, "role keep")
	flag.Parse()
	if !flagPassed("confvk") {
		confvk = vkey
	}
	os.WriteFile("/tmp/nprobe_start", []byte(fmt.Sprintf("%d", time.Now().UnixMilli())), 0644)
	var confConn *conn
	if *conf {
		confConn = doConf()
		if confConn != nil && !*keepConf {
			confConn.c.Close()
			confConn = nil
		}
	}
	_ = confConn
	steps := []string{}
	if *order != "" {
		for _, s := range []byte(*order) {
			_ = s
		}
	}
	// simple split
	parseSteps := func(s string) []string {
		out := []string{}
		cur := ""
		for _, ch := range s {
			if ch == ',' {
				if cur != "" {
					out = append(out, cur)
				}
				cur = ""
			} else {
				cur += string(ch)
			}
		}
		if cur != "" {
			out = append(out, cur)
		}
		return out
	}
	if *order != "" {
		steps = parseSteps(*order)
	} else {
		if *doMain {
			steps = append(steps, "main")
		}
		if *doChan {
			steps = append(steps, "chan")
		}
	}
	for _, s := range steps {
		if s == "main" {
			time.Sleep(*delay)
			holdRole("main", *keep)
		} else if s == "chan" {
			time.Sleep(*delay)
			holdRole("chan", *keep)
		}
	}
	time.Sleep(300 * time.Millisecond)
}

func flagPassed(name string) bool {
	found := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}
