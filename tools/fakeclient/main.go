// fakeclient 是一个**讲 core 接入协议的模拟客户端**。
//
// 真客户端（下载到的 v 可执行文件）是一条短命、节奏难捉摸的连接流：20~79ms 就
// 断、ping 交换只做一半，数据面测试要靠长窗口撞运气。这个工具把"客户端"这一
// 侧自己实现出来，于是：
//
//	① 连接可以一直挂着（主动每 2s 发一次 ping 续命），chan 供给变成确定的；
//	② 收到的请求信封原样打印/落盘，可以逐字段核对服务端到底发了什么；
//	③ 应答内容由 -reply 决定，服务端解析结果的正确性也能单独验证。
//
// 用法（对官方或重建版都行，参数只用 -addr 区分）：
//
//	go run ./tools/fakeclient -addr 127.0.0.1:8083 -vkey tvkey1234567890 -salt tsalt \
//	    -conf -chan -reply '{"data":"hi"}'
//
// 控制台逐行输出：
//
//	conf ok verify=<16 hex>            ← 客户端自报完成，服务端分配的 VerifyKey
//	role chan (role+0s)                ← chan 连接挂上
//	REQ ch=1 <json>                    ← 收到的请求信封
//	SEND ch=1 len=13                   ← 已回应答
package main

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"
)

// ---- 与 internal/core 完全一致的帧编解码 ----

func md5hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

type codec struct {
	aead cipher.AEAD
}

func newCodec(salt string) (*codec, error) {
	blk, err := aes.NewCipher([]byte(md5hex(salt)))
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	return &codec{aead: g}, nil
}

func (c *codec) encode(pt []byte) []byte {
	nonce := make([]byte, c.aead.NonceSize())
	for i := range nonce {
		nonce[i] = byte(time.Now().UnixNano() >> (i * 3))
	}
	// 方向位（第 44 轮 gdb 定位）：客户端→服务端 nonce[0] 最高位必须是 0，
	// 服务端→客户端是 1。官方收到 0x80 的客户端帧会回 `wrong nonce direction`
	// 并丢掉整条连接（官方日志实录）。原来这里随机，一半帧会被官方拒。
	nonce[0] &= 0x7f
	ct := c.aead.Seal(nil, nonce, pt, nil)
	buf := make([]byte, 4+len(nonce)+len(ct))
	binary.LittleEndian.PutUint32(buf, uint32(len(nonce)+len(ct)))
	copy(buf[4:], nonce)
	copy(buf[4+len(nonce):], ct)
	return buf
}

// write 一次 write 发一帧（长度头 + 载荷一起写）。
//
// 官方服务端**按单次 Read 收帧**：头、体分两次写时它偶尔只读到 4 字节就当作
// 坏帧把连接关掉（实测现象是"发完 conf 角色一直等不到 \x01"）。因此这里统一
// 合并成一次写；首包（版本×2 + 密钥）也必须三帧一起写。
func (c *codec) write(w io.Writer, pt []byte) error {
	_, err := w.Write(c.encode(pt))
	return err
}

func (c *codec) read(r *bufio.Reader) ([]byte, error) {
	var l [4]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(l[:])
	if n == 0 {
		return nil, nil
	}
	if n > 1<<20 {
		return nil, fmt.Errorf("frame too large: %d", n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	ns := c.aead.NonceSize()
	if len(body) < ns+c.aead.Overhead() {
		return nil, fmt.Errorf("frame too short")
	}
	return c.aead.Open(nil, body[:ns], body[ns:], nil)
}

// ---- 选项 ----

type opts struct {
	addr     string
	vkey     string
	salt     string
	doConf   bool
	doChan   bool
	chans    int
	doMain   bool
	ver      string
	reply    string
	keep     time.Duration
	pingInt  time.Duration
	dumpDir  string
	tag      string
	host     string
	confjson string
	ws       bool
	wsDelay  time.Duration
}

var (
	verFrame []byte
	o        opts
	dumpSeq  int
	dumpMu   sync.Mutex
	writeMu  sync.Mutex
	logStart = time.Now()
)

func printf(format string, a ...any) {
	fmt.Printf("%6.3fs "+format+"\n", append([]any{time.Since(logStart).Seconds()}, a...)...)
}

// decodeVer 解析 -ver：形如 00000000|4.9.3 或 hex:00000000|4.9.3。
func decodeVer(s string) []byte {
	i := strings.IndexByte(s, '|')
	if i < 0 {
		return []byte(s)
	}
	pre := s[:i]
	if strings.HasPrefix(pre, "hex:") {
		b, _ := hex.DecodeString(strings.TrimPrefix(pre, "hex:"))
		return append(b, []byte(s[i+1:])...)
	}
	return append([]byte(pre), []byte(s[i+1:])...)
}

// dialRetry 反复建连直到握手成功。
//
// 官方对首包要求很挑：三帧（版本×2+密钥）一次 write 过来它才认，但即使这样也有
// 约 15% 的连接它会不写 sucs 直接关掉（真客户端遇到这种就是立刻重连，它的两条
// 版本帧+密钥是每 ~100ms 重发一次的）。所以这里也照它的样子重试。

// wsUpgrade 发 GET /ws + Upgrade 头，校验服务端回 101，并把剩余字节留在 r 里。
func wsUpgrade(c net.Conn, r *bufio.Reader) error {
	key := make([]byte, 16)
	for i := range key {
		key[i] = byte(time.Now().UnixNano() >> (i % 8))
	}
	req := "GET /ws HTTP/1.1\r\n" +
		"Host: " + o.addr + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + base64.StdEncoding.EncodeToString(key) + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := c.Write([]byte(req)); err != nil {
		return err
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		return fmt.Errorf("ws 升级: %w", err)
	}
	if resp.StatusCode != 101 {
		return fmt.Errorf("ws 升级: 状态码 %d", resp.StatusCode)
	}
	_ = c.SetReadDeadline(time.Time{})
	printf("ws 升级 %d", resp.StatusCode)
	return nil
}

func dialRetry(tag string) (net.Conn, *codec, *bufio.Reader, error) {
	var err error
	for i := 0; i < 30; i++ {
		var c net.Conn
		var cd *codec
		var r *bufio.Reader
		c, cd, r, err = dial()
		if err == nil {
			if i > 0 {
				printf("%s 第 %d 次建连成功", tag, i+1)
			}
			return c, cd, r, nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return nil, nil, nil, err
}

// dial 建连并走完握手，返回加解密器、连接、读缓冲。
func dial() (net.Conn, *codec, *bufio.Reader, error) {
	c, err := net.DialTimeout("tcp", o.addr, 2*time.Second)
	if err != nil {
		return nil, nil, nil, err
	}
	cd, err := newCodec(o.salt)
	if err != nil {
		c.Close()
		return nil, nil, nil, err
	}
	r := bufio.NewReaderSize(c, 64<<10)
	// ws 模式：先做一次 HTTP Upgrade（VShell 的 ws 伪装头），之后照样说裸 core 帧。
	// 服务端不认真做这层 Upgrade 的话，ws 监听器收到的是 `GET /ws ...` 的 ASCII，
	// 一帧 core 都解不出来（第 43 轮的实测现象：客户端永远离线）。
	if o.ws {
		if err := wsUpgrade(c, r); err != nil {
			c.Close()
			return nil, nil, nil, err
		}
		// 官方的 ws 升级有个坑：Upgrade 之后它换了一个新的读缓冲，**紧跟请求头**
		// 到达的帧会被丢掉（同一个 TCP 段里一起发就永远等不到回话）。真客户端
		// 是升级完隔几百微秒才发版本帧，所以没事。这里补一个小延时对齐。
		if o.wsDelay > 0 {
			time.Sleep(o.wsDelay)
		}
	}
	// ① 三帧**拼成一次 write**：版本帧 ×2 + 客户端密钥。
	//
	// 这一步是能否接入的关键（实测）：官方把首包当成"版本×2+密钥"一起来解，
	// 密钥那帧要是等它回过会话密钥再单独发，连接会被直接关掉（strace 里只看到
	// 一次 read(82) 然后 close，不写会话密钥）。三帧一起发时 4ms 内就回 sucs。
	ver := cd.encode(verFrame)
	kf := cd.encode([]byte(md5hex(o.vkey)))
	batch := append(append(ver, ver...), kf...)
	if os.Getenv("VSROLEBATCH") == "1" {
		// 把角色帧也塞进首包（实测官方有时只读首包里的帧）
		batch = append(batch, cd.encode([]byte("conf"))...)
	}
	// VSKEYLATE=1：只发两帧版本，等收到服务端的会话密钥再发自己的密钥（真客户端的
	// 顺序）。官方 ws 监听器对"三帧一包"不回话，用这个开关对齐。
	lateKey := os.Getenv("VSKEYLATE") == "1"
	if lateKey {
		batch = append(append([]byte{}, ver...), ver...)
	}
	if _, err := c.Write(batch); err != nil {
		c.Close()
		return nil, nil, nil, err
	}
	// ② 收会话密钥 + sucs
	t0 := time.Now()
	_ = c.SetReadDeadline(t0.Add(3 * time.Second))
	for {
		pt, err := cd.read(r)
		if err != nil {
			c.Close()
			return nil, nil, nil, fmt.Errorf("等 sucs: %w", err)
		}
		if string(pt) == "sucs" {
			break
		}
		printf("会话密钥 %q", string(pt))
		if lateKey {
			writeMu.Lock()
			_, _ = c.Write(kf)
			writeMu.Unlock()
		}
	}
	printf("握手完成 (+%v)", time.Since(t0).Round(time.Millisecond))
	return c, cd, r, nil
}

// send 加密发一帧。
func send(c net.Conn, cd *codec, pt []byte) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	if os.Getenv("VSFRAMEDBG") == "1" {
		printf("SEND %d 明文=%q", len(pt), pt)
	}
	return cd.write(c, pt)
}

// sendTwo 把控制头和一帧数据拼成一次 write。
func sendTwo(c net.Conn, cd *codec, hdr, body []byte) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	buf := append(cd.encode(hdr), cd.encode(body)...)
	_, err := c.Write(buf)
	return err
}

// register 走 conf 连接自报，拿回服务端分配的 VerifyKey。
//
// 官方会把**大部分**连接直接丢掉（实测 conf 角色这步成功前常要先失败三五次：
// 它回了会话密钥，但读到角色帧就关连接，连 \x01 都不回）。真客户端也是这么
// 对付的——立刻重连。所以整个流程包一层重试。
func register() string {
	for attempt := 1; attempt <= 40; attempt++ {
		vk, err := registerOnce()
		if err == nil {
			if attempt > 1 {
				printf("conf 第 %d 次尝试成功", attempt)
			}
			printf("conf ok verify=%q", vk)
			return vk
		}
		if attempt%10 == 0 {
			printf("conf 第 %d 次失败: %v", attempt, err)
		}
		// 必须留间隔：连着重连（间隔 <1ms）时官方会把后续连接一律丢掉，
		// 看起来像"角色帧永不回应"；拉到 120ms 后成功率高很多。
		time.Sleep(500 * time.Millisecond)
	}
	printf("conf 始终失败")
	return ""
}

func registerOnce() (string, error) {
	c, cd, r, err := dial()
	if err != nil {
		return "", err
	}
	defer c.Close()
	if os.Getenv("VSCONFONE") == "1" {
		// 变体：角色帧和自报 JSON 合成一帧发（"conf"+[u32 len]+JSON）
		js, _ := json.Marshal(clientJSON())
		body := append([]byte("conf"), 0, 0, 0, 0)
		binary.LittleEndian.PutUint32(body[4:], uint32(len(js)))
		body = append(body, js...)
		if err := send(c, cd, body); err != nil {
			return "", err
		}
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		vk := ""
		for i := 0; i < 4; i++ {
			pt, err := cd.read(r)
			if err != nil {
				return "", fmt.Errorf("自报应答: %w", err)
			}
			if len(pt) == 16 {
				vk = string(pt)
				break
			}
		}
		return vk, nil
	}
	if os.Getenv("VSROLEBATCH") != "1" {
		if err := send(c, cd, []byte("conf")); err != nil {
			return "", err
		}
		if os.Getenv("VSFRAMEDBG") == "1" {
			printf("已发 conf 角色帧(%d 字节密文)", len(cd.encode([]byte("conf"))))
		}
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	pt, err := cd.read(r)
	if err != nil { // 服务端的 \x01
		return "", fmt.Errorf("角色应答: %w", err)
	}
	if os.Getenv("VSFRAMEDBG") == "1" {
		printf("conf 角色应答 %q", string(pt))
	}
	js := marshalClient()
	body := append([]byte("conf"), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(body[4:], uint32(len(js)))
	body = append(body, js...)
	if err := send(c, cd, body); err != nil {
		return "", err
	}
	return readVerifyKey(c, cd, r)
}

// hostName 客户端自报的主机名（-host 可覆盖；服务端按主机名去重，多客户端测试
// 必须给不同的名字，否则会并成同一行）。
func hostName() string {
	if o.host != "" {
		return o.host
	}
	return "fakeclient"
}

// clientJSON 返回客户端自报信息（字段名取自真客户端抓包）。
func clientJSON() map[string]any {
	in := map[string]any{
		"ConnType": "v", "VerifyKey": o.vkey, "HostName": hostName(), "UserName": "root",
		"OsName": "linux", "Arch": "arm64", "LocalIp": "127.0.0.1", "OsVersion": "6.1.0",
		"Cpu": "8", "Mem": "8589934592", "Disk": "107374182400", "Admin": "1",
		"OnlineTime": time.Now().Format("2006-01-02 15:04:05"), "Remark": hostName(),
		"Version": "4.9.3",
	}
	// FCTP：试"客户端自报 Tp"时服务端怎么存（官方/重建两边对照用）。
	if tp := os.Getenv("FCTP"); tp != "" {
		in["Tp"] = tp
	}
	// FCOS/FCARCH：假装成别的平台，用来对拍"按客户端平台校验插件扩展名"这类逻辑。
	if v := os.Getenv("FCOS"); v != "" {
		in["OsName"] = v
	}
	if v := os.Getenv("FCARCH"); v != "" {
		in["Arch"] = v
	}
	if o.confjson != "" {
		var extra map[string]any
		if json.Unmarshal([]byte(o.confjson), &extra) == nil {
			for k, v := range extra {
				in[k] = v
			}
			if v, ok := extra["HostName"].(string); ok && v != "" {
				in["HostName"] = v
			}
		}
	}
	return in
}

// marshalClient 把自报信息序列化。
func marshalClient() []byte {
	js, _ := json.Marshal(clientJSON())
	return js
}

// isKey 判断一帧是不是服务端下发的 VerifyKey（字母数字，非 \x01）。
// 长度下限放到 4：服务端会把**监听器的 Vkey 原样回显**当 VerifyKey（官方/重建
// 都是），测试里用小 vkey（如 6 位）时 8 的下限会把回显漏判成"没拿到 key"。
func isKey(b []byte) bool {
	if len(b) < 4 || len(b) > 32 {
		return false
	}
	for _, c := range b {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}

// readVerifyKey 读服务端的 \x01 和 VerifyKey。
func readVerifyKey(c net.Conn, cd *codec, r *bufio.Reader) (string, error) {
	_ = c.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
	vk := ""
	for i := 0; i < 4; i++ {
		pt, err := cd.read(r)
		if err != nil {
			return "", fmt.Errorf("自报应答: %w", err)
		}
		if isKey(pt) {
			vk = string(pt)
			break
		}
		if os.Getenv("VSFRAMEDBG") == "1" {
			printf("自报应答帧 %d 字节: %q", len(pt), pt)
		}
	}
	return vk, nil
}

// dump 把请求载荷落盘（-dumpdir 时），返回文件名。
func dump(ch uint32, body []byte) string {
	if o.dumpDir == "" {
		return ""
	}
	dumpMu.Lock()
	dumpSeq++
	n := dumpSeq
	dumpMu.Unlock()
	name := fmt.Sprintf("%s/%s-ch%d-%d.bin", o.dumpDir, o.tag, ch, n)
	_ = os.MkdirAll(o.dumpDir, 0o755)
	if err := os.WriteFile(name, body, 0o644); err != nil {
		return ""
	}
	return name
}

// serveChan 反复维持一条 chan 连接：服务端每处理完一次请求就会把连接收掉
// （原程序的 chan 也是用完即弃），所以断了就重连，直到 -keep 到期。
func serveChan(idx int) {
	deadline := time.Now().Add(o.keep)
	for i := 0; time.Now().Before(deadline); i++ {
		serveChanOnce(idx)
		time.Sleep(30 * time.Millisecond)
	}
	printf("chan#%d 保持期结束", idx)
}

// serveChanOnce 跑一条 chan 连接：陪 ping、应答开流、收请求、回应答。
func serveChanOnce(idx int) {
	c, cd, r, err := dialRetry(fmt.Sprintf("chan#%d", idx))
	if err != nil {
		printf("chan#%d 连接失败: %v", idx, err)
		return
	}
	defer c.Close()
	roleAt := time.Now()
	if err := send(c, cd, []byte("chan")); err != nil {
		printf("chan#%d 发 role 失败: %v", idx, err)
		return
	}
	printf("role chan#%d", idx)

	// 主动 ping 续命（真客户端 ~5s 一次；重建版要求 3s 内有过 ping）
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		// 先立刻发一次（真客户端 role 之后 3ms 就发），再按间隔续命：
		// 服务端只认"role 之后很快 ping 过"的 chan，晚 400ms 才 ping 的会被
		// 当成"出生即死"直接丢掉。
		sendPing(c, cd)
		tk := time.NewTicker(o.pingInt)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				sendPing(c, cd)
			}
		}
	}()

	if o.keep > 0 {
		_ = c.SetReadDeadline(time.Now().Add(o.keep))
	}
	var pending uint32             // 上次收到的分片数（用于拼长响应）
	streams := map[uint32]string{} // 流号 → "tcp"/"udp"/"socks5"/"terminal"/"screen"（隧道/终端）
	for {
		pt, err := cd.read(r)
		if err != nil {
			printf("chan#%d 结束 (+%v): %v", idx, time.Since(roleAt).Round(time.Millisecond), err)
			return
		}
		// 7 字节延迟帧
		if len(pt) == 7 && binary.LittleEndian.Uint32(pt[1:5]) == 0xffffffff {
			n := binary.LittleEndian.Uint16(pt[5:7])
			if int(n) > 0 {
				if body, e := cd.read(r); e == nil {
					if pt[0] == 0x00 {
						// 回 08 把服务端时间原样送回，客户端据此算时差
						resp := make([]byte, 7)
						resp[0] = 0x08
						copy(resp[1:5], pt[1:5])
						binary.LittleEndian.PutUint16(resp[5:], uint16(len(body)))
						_ = sendTwo(c, cd, resp, body)
					}
				}
			}
			continue
		}
		if len(pt) == 5 {
			switch pt[0] {
			case 0x06: // 开流请求 → 回 01
				ch := binary.LittleEndian.Uint32(pt[1:])
				printf("OPEN ch=%d (role+%v)", ch, time.Since(roleAt).Round(time.Millisecond))
				ack := make([]byte, 5)
				ack[0] = 0x01
				binary.LittleEndian.PutUint32(ack[1:], ch)
				_ = send(c, cd, ack)
				continue
			case 0x07: // 关流
				printf("CLOSE ch=%d", binary.LittleEndian.Uint32(pt[1:]))
				continue
			case 0x01:
				continue
			}
			if pt[0] == msgTypeOK {
				continue
			}
		}
		// 13 字节 ack：服务端报窗口 → 真客户端会回 01 表示接受
		if len(pt) == 13 && pt[0] == 0x05 {
			ch := binary.LittleEndian.Uint32(pt[1:])
			ack := make([]byte, 5)
			ack[0] = 0x01
			binary.LittleEndian.PutUint32(ack[1:], ch)
			_ = send(c, cd, ack)
			continue
		}
		// 7 字节数据头 + 一帧数据
		if len(pt) == 7 && (pt[0] == 0x03 || pt[0] == 0x04) {
			ch := binary.LittleEndian.Uint32(pt[1:5])
			n := binary.LittleEndian.Uint16(pt[5:7])
			body, err := cd.read(r)
			if err != nil {
				printf("chan#%d 读数据失败: %v", idx, err)
				return
			}
			// 已经是隧道/终端流：之后每一帧都是裸数据（没有 u32 长度前缀），
			// 直接原样回显，别走下面的"首片 → 请求"逻辑。
			if kind, ok := streams[ch]; ok {
				eh := make([]byte, 7)
				eh[0] = 0x03
				// 第 74 轮：官方只有收到 03（末片）才把流数据写给用户侧，04 会被攒着。
				// 真客户端小包都是 03，所以默认回 03；FCECHO4=1 回到旧的 04。
				if os.Getenv("FCECHO4") == "1" {
					eh[0] = 0x04
				}
				binary.LittleEndian.PutUint32(eh[1:5], ch)
				binary.LittleEndian.PutUint16(eh[5:7], uint16(len(body)))
				if err := sendTwo(c, cd, eh, body); err != nil {
					printf("%s ch=%d 回显失败: %v", kind, ch, err)
					return
				}
				printf("%s ch=%d 回显 %d 字节: % x", kind, ch, len(body), body[:min(len(body), 48)])
				continue
			}
			if int(n) != len(body) {
				printf("数据长度不符 头=%d 实际=%d", n, len(body))
			}
			payload := body
			if pt[0] == 0x03 {
				// 首片：前 4 字节是数据长度
				if len(payload) >= 4 {
					dlen := binary.LittleEndian.Uint32(payload)
					printf("REQ ch=%d dlen=%d", ch, dlen)
					payload = payload[4:]
				}
				// 隧道/终端流的参数帧：JSON 里 ConnType 是 tcp/udp/socks5/terminal/screen。
				// 这类流之后都是**裸数据帧**（没有 u32 长度前缀、没有 ->| 标记），
				// 要原样回显给服务端，而不是当成请求回一包 JSON。
				if kind := streamKind(payload); kind != "" {
					streams[ch] = kind
					printf("STREAM %s ch=%d", kind, ch)
					if f := dump(ch, payload); f != "" {
						printf("DUMP %s", f)
					}
					prettyPayload(payload)
					continue
				}
				if f := dump(ch, payload); f != "" {
					printf("DUMP %s", f)
				}
				prettyPayload(payload)
				// OSS 上传请求（Type=OSS）要真把对象 PUT 出去，否则"上传成功"永远是
				// 服务端自说自话。真客户端是读本地文件再 PUT，这里用一段由对象名
				// 派生的固定内容，让 e2e 能验证服务端到底把哪四个参数、哪个路径交过来。
				if ep, ak, sk, bkt, obj, ok := ossReq(payload); ok {
					ossPut(ep, ak, sk, bkt, obj)
				}
				if os.Getenv("FCNOREPLY") == "1" {
					printf("NOREPLY ch=%d", ch)
					continue
				}
				replyOne(c, cd, ch, replyFor(payload))
				continue
			}
			pending++
			if f := dump(ch, payload); f != "" {
				printf("DUMP ch%d-%d %s", ch, pending, f)
			}
			continue
		}
		printf("?? 收到未知帧 %d 字节 % x", len(pt), pt[:min(len(pt), 12)])
	}
}

// streamKind 判断首片载荷是不是"隧道/终端流"的参数帧，是就返回它的类型。
// 依据（抓包）：隧道参数是 {"ConnType":"tcp","Host":…,"Req":{"Pass":"v","Type":"",…}}，
// 终端是 {"ConnType":"terminal",…,"Req":{"Pass":"v","Type":"terminal","Z1":"terminal"}}；
// 而普通请求的 ConnType 恒为 "v"。
func streamKind(p []byte) string {
	var v struct {
		ConnType string
		Req      struct{ Type string }
	}
	if json.Unmarshal(p, &v) != nil {
		return ""
	}
	// udp5 = socks5 cmd=3（UDP ASSOCIATE）开的那条流。**默认不算流**：官方 4.9.3 收到
	// 这条流的裸数据回显会以 exit 2 退出（第 127 轮实测），所以默认按"普通请求"回
	// `->|<reply>|<-`（官方会把这段原文原样发回 UDP 用户）；FCUDP5=1 才当流回显。
	if v.ConnType == "udp5" {
		if os.Getenv("FCUDP5") == "1" {
			return "udp5"
		}
		return ""
	}
	switch v.ConnType {
	case "tcp", "udp", "socks5", "terminal", "screen":
		return v.ConnType
	}
	return ""
}

const msgTypeOK = 0x01

// sendPing 发一次延迟探测（7 字节头 + 8 字节时间戳）。
func sendPing(c net.Conn, cd *codec) {
	hdr := make([]byte, 7)
	hdr[0] = 0x00
	binary.LittleEndian.PutUint32(hdr[1:], 0xffffffff)
	binary.LittleEndian.PutUint16(hdr[5:], 8)
	ts := make([]byte, 8)
	binary.LittleEndian.PutUint64(ts, uint64(time.Now().UnixNano()))
	_ = sendTwo(c, cd, hdr, ts)
}

// prettyPayload 尽量把载荷按 JSON 打出来（不是 JSON 就按十六进制/文本）。
func prettyPayload(p []byte) {
	var v any
	if err := json.Unmarshal(p, &v); err == nil {
		out, _ := json.MarshalIndent(v, "  ", " ")
		printf("  JSON %s", string(out))
		return
	}
	if isMostlyText(p) {
		s := string(p)
		if len(s) > 400 {
			s = s[:400] + "..."
		}
		printf("  TEXT %q", s)
		return
	}
	n := len(p)
	if n > 64 {
		n = 64
	}
	printf("  BIN  %d 字节 % x", len(p), p[:n])
}

func isMostlyText(p []byte) bool {
	if len(p) == 0 {
		return true
	}
	ok := 0
	for _, b := range p {
		if b == '\n' || b == '\r' || b == '\t' || (b >= 0x20 && b < 0x7f) {
			ok++
		}
	}
	return ok*10 >= len(p)*9
}

// replyOne 回一次应答：03 头 + [u32 长度]["->|"]json["|<-"]，再补一帧 05 ack。
// replyFor 按请求类型挑应答：真客户端对"改型"操作（touch/edit/mkdir/rm/mv/
// modifytime/wget）只回 "1"，其它（ls/cat/…）回正文。第 67 轮实测：官方对这类
// 接口的应答**必须**是 "1"，否则回 {'code':-1,'message':'fail'}。
func replyFor(payload []byte) string {
	if os.Getenv("FCREPLY1") == "0" {
		return o.reply
	}
	var m struct {
		Req struct{ Type string }
	}
	if json.Unmarshal(payload, &m) == nil {
		switch m.Req.Type {
		case "D", "J", "E", "I", "K", "L", "OSS":
			return "1"
		}
	}
	return o.reply
}

func replyOne(c net.Conn, cd *codec, ch uint32, reply string) {
	// 真客户端在回 03 之前会先发两条 05（流控窗口上报，抓包实录：05 <ch> 0 <win>
	// 两条，再 03 应答、再 07 关流）。fakeclient 原来不发这两条 —— 官方对它回的
	// 应答判成 `fail`（/api/file/touch 等 simple 接口），补上对齐。
	if os.Getenv("FCMOD05") != "0" {
		for _, rc := range []uint32{0, 0} {
			a := make([]byte, 13)
			a[0] = 0x05
			binary.LittleEndian.PutUint32(a[1:], ch)
			binary.LittleEndian.PutUint32(a[5:], rc)
			binary.LittleEndian.PutUint32(a[9:], 191996)
			_ = send(c, cd, a)
		}
	}
	data := []byte(reply)
	buf := make([]byte, 0, 4+len(data)+8)
	buf = append(buf, 0, 0, 0, 0)
	buf = append(buf, "->|"...)
	buf = append(buf, data...)
	buf = append(buf, "|<-"...)
	// 首片 u32 长度字段 = **去掉 u32 之后的正文长度**（"->|"+data+"|<-"）。
	// 第 67 轮实测：官方按它取正文——填 len(data) 时官方把 `->|1|<-` 截成 `->`
	// 判成 `fail`（/api/file/touch）；填 len-4 时官方回 success。真客户端也是这个口径
	// （抓包：应答 11 字节 = u32(7) + "->|" + "1" + "|<-"）。
	// FCU32=data|frame 保留实验口。
	switch os.Getenv("FCU32") {
	case "data":
		binary.LittleEndian.PutUint32(buf, uint32(len(data)))
	case "frame":
		binary.LittleEndian.PutUint32(buf, uint32(len(buf)))
	default:
		binary.LittleEndian.PutUint32(buf, uint32(len(buf)-4))
	}
	hdr := make([]byte, 7)
	hdr[0] = 0x03
	binary.LittleEndian.PutUint32(hdr[1:5], ch)
	binary.LittleEndian.PutUint16(hdr[5:7], uint16(len(buf)))
	var err error
	if os.Getenv("FCSENDSEP") == "1" {
		// 变体：03 控制头和正文分两笔写（看官方是否对写边界敏感）
		if err = send(c, cd, hdr); err == nil {
			err = send(c, cd, buf)
		}
	} else {
		err = sendTwo(c, cd, hdr, buf)
	}
	if err != nil {
		printf("chan 回应答失败: %v", err)
		return
	}
	// 末片发完还要关流（07），服务端收到 07 才认为这次请求结束——
	// 少了这一步服务端会一直卡在读循环里（表现为请求永远不返回）。
	fin := make([]byte, 5)
	fin[0] = 0x07
	binary.LittleEndian.PutUint32(fin[1:], ch)
	if err := send(c, cd, fin); err != nil {
		printf("chan 关流失败: %v", err)
		return
	}
	printf("SEND ch=%d len=%d 并关流", ch, len(buf))
}

// serveMain 跑一条 main 连接（部分接口用 main 而不是 chan）。
func serveMain(idx int) {
	c, cd, r, err := dialRetry(fmt.Sprintf("main#%d", idx))
	if err != nil {
		printf("main#%d 连接失败: %v", idx, err)
		return
	}
	defer c.Close()
	if err := send(c, cd, []byte("main")); err != nil {
		return
	}
	printf("role main#%d", idx)
	if o.keep > 0 {
		_ = c.SetReadDeadline(time.Now().Add(o.keep))
	}
	for {
		pt, err := cd.read(r)
		if err != nil {
			printf("main#%d 结束: %v", idx, err)
			return
		}
		printf("main#%d 收到 %d 字节 %q", idx, len(pt), pt[:min(len(pt), 16)])
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func main() {
	flag.StringVar(&o.addr, "addr", "127.0.0.1:8083", "服务端地址")
	flag.StringVar(&o.vkey, "vkey", "tvkey1234567890", "客户端 VerifyKey（对应监听器的 Vkey）")
	flag.StringVar(&o.salt, "salt", "tsalt", "监听器的 EncryptSalt")
	flag.BoolVar(&o.doConf, "conf", true, "先走一条 conf 连接自报（让客户端在线）")
	flag.BoolVar(&o.doChan, "chan", true, "开一条 chan 连接")
	flag.IntVar(&o.chans, "chans", 1, "并发保持几条 chan 连接（原程序 chan 用完即弃，多开能减少等待）")
	flag.BoolVar(&o.doMain, "main", false, "再开一条 main 连接")
	flag.StringVar(&o.ver, "ver", "000000004.9.3", "版本帧明文（4 字节前缀+版本号，-hex: 前缀用十六进制）")
	flag.StringVar(&o.reply, "reply", `{"code":0,"msg":"ok"}`, "收到请求时回的 JSON")
	flag.BoolVar(&o.ws, "ws", false, "先做 HTTP Upgrade（ws 监听器）")
	flag.DurationVar(&o.wsDelay, "wsdelay", 20*time.Millisecond, "ws 升级后到发第一帧的间隔（官方升级后会丢紧跟的帧）")
	flag.DurationVar(&o.keep, "keep", 60*time.Second, "chan/main 连接保持多久")
	flag.DurationVar(&o.pingInt, "ping", 2*time.Second, "主动 ping 间隔")
	flag.StringVar(&o.dumpDir, "dump", "/tmp/fc", "请求载荷落盘目录（空=不落）")
	flag.StringVar(&o.tag, "tag", "fc", "落盘文件名前缀")
	flag.StringVar(&o.host, "host", "fakeclient", "客户端自报的 HostName（多客户端测试用不同值）")
	flag.StringVar(&o.confjson, "confjson", "", "覆盖/追加 conf JSON 字段（JSON 对象，第 131 轮字段矩阵用）")
	flag.Parse()

	verFrame = decodeVer(o.ver)
	printf("vkey=%q key=%s salt=%q ver=%x", o.vkey, md5hex(o.vkey), o.salt, verFrame)
	if o.doConf {
		register()
	}
	if o.doMain {
		go serveMain(1)
	}
	if o.doChan {
		n := o.chans
		if n < 1 {
			n = 1
		}
		for i := 2; i <= n; i++ {
			go serveChan(i)
		}
		serveChan(1)
	}
}

// ossReq 判断请求信封是不是 downloadtooss（Type=OSS），是就取出
// Endpoint/AccessKeyId/AccessKeySecret/BucketName/对象路径。
//
// 请求体是 `{"Req":{"Pass":"v","Type":"OSS","Z1":…,"Z2":…,"Z3":…,"Z4":…,"Z5":…}}`，
// 依据是官方 FileController.DownloadToOSS 的反汇编（4 个 OSS 参数 + path+"/"+target
// 依次填进 ReqBody 的 Z1~Z5，见 internal/module/remote/file.go 的注释）。
func ossReq(p []byte) (ep, ak, sk, bkt, obj string, ok bool) {
	var v struct {
		Req struct{ Type, Z1, Z2, Z3, Z4, Z5 string }
	}
	if json.Unmarshal(p, &v) != nil || v.Req.Type != "OSS" {
		return
	}
	return v.Req.Z1, v.Req.Z2, v.Req.Z3, v.Req.Z4, v.Req.Z5, true
}

// ossPut 把对象 PUT 到 OSS 端点。URL 按 path-style 拼：<endpoint>/<bucket>/<对象>。
// 失败只打印不中断（服务端关心的是应答，不是我们这边的网络）。
func ossPut(ep, ak, sk, bkt, obj string) {
	url := strings.TrimSuffix(ep, "/") + "/" + bkt + "/" + strings.TrimPrefix(obj, "/")
	body := "OSS-" + path.Base(obj) + "-42"
	req, err := http.NewRequest("PUT", url, strings.NewReader(body))
	if err != nil {
		printf("OSS 造请求失败: %v", err)
		return
	}
	// 真客户端会签名；桩端点不校验，这里只把头带上以便抓包可见。
	req.Header.Set("Authorization", "OSS "+ak+":"+sk)
	req.Header.Set("Content-Type", "application/octet-stream")
	cl := &http.Client{Timeout: 5 * time.Second}
	resp, err := cl.Do(req)
	if err != nil {
		printf("OSS PUT %s 失败: %v", url, err)
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	printf("OSS PUT %s %d body=%d", url, resp.StatusCode, len(body))
}
