package core

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"vshell/rebuild/internal/logx"
)

// 帧格式（实测）：
//
//	[u32 LE 长度 N][12 字节 nonce][AES-256-GCM 密文 + 16 字节 tag]
//	key     = []byte(md5hex(salt))  ← 32 个 ascii 十六进制字符当 32 字节密钥
//
// 监听器的 EncryptSalt 为空时 salt 取空串（client/add 拨号就是这种情况）。
// 判断依据：抓包里 S>C 的第一条 60 字节帧能用 md5hex(salt) 过 GCM 认证，
// 明文是 32 个十六进制字符（会话密钥）。见 tools/hsprobe。
//
// **nonce[0] 的最高位是方向位**（第 44 轮 gdb 定位）：客户端的解码器会把
// `nonce[0] & 0x80` 和连接上的"哪一侧"标志比对，不一致就返回哨兵错误
// `wrong nonce direction`（sentinel 在客户端 .rodata 0x44c0f9；校验点
// 0x18c788 `ldrb w11,[x7]` + `ubfx x11,x11,#7,#1`）。
//
// 我们原来 nonce 全随机 ⇒ 这个位也是随机的 ⇒ 客户端"一半连接读不出会话密钥"
// （`读客户端密钥失败`），表现就是 conf 连接忽好忽坏。方向位由 VSNONCEDIR
// 控制（1 = 置 0x80，0 = 清掉），实测哪一侧见 nonceDir() 的注释。

// md5hex 返回 md5 的小写十六进制字符串（32 字节）。
func md5hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

type codec struct {
	key   []byte
	aead  cipher.AEAD
	dir   byte // nonce[0] 的方向位（0 或 0x80）
	plain bool // kcp 等「虚连接」模式：不加密、没有长度头（见 kcp.go / README 第 79 轮）
	// wantDir 非空指针时，open 会校验对端帧的方向位；-1 = 不校验（默认）。
	// 第 100 轮实测：拨号侧（服务端主动拨 listen 客户端）对端帧的方向位必须是
	// 0x80，给 0 官方读完第一帧就关连接；接入侧（客户端拨服务端）对端是 0。
	wantDir int
}

// newPlainCodec 返回一个「不加密不改帧」的 codec，给 kcp 这类虚连接用。
func newPlainCodec() *codec { return &codec{plain: true, wantDir: -1} }

// nonceDir 返回服务端→客户端帧的方向位。
//
// 客户端 `(*conn).Read` 的校验：连接标志位为 1 时要求 nonce[0] 最高位是 1，
// 为 0 时要求是 0。服务端发的帧方向位固定，实测（VSNONCEDIR=0/1 两轮对拍）
// 有效值是 0x80 —— 也就是"服务端发出的帧"打高位的这一侧。
func nonceDir() byte {
	if os.Getenv("VSNONCEDIR") == "0" {
		return 0
	}
	return 0x80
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
	return &codec{key: []byte(md5hex(salt)), aead: g, dir: nonceDir(), wantDir: -1}, nil
}

// encode 把明文加密成带长度头的一帧。plain 模式下原样返回（kcp 虚连接没有长度头）。
func (c *codec) encode(pt []byte) ([]byte, error) {
	if c.plain {
		return pt, nil
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := randRead(nonce); err != nil {
		return nil, err
	}
	// 最高位是方向位，其余位随机（客户端那边是同一套规则，见文件头注释）。
	nonce[0] = nonce[0]&0x7f | c.dir
	ct := c.aead.Seal(nil, nonce, pt, nil)
	buf := make([]byte, 4+len(nonce)+len(ct))
	binary.LittleEndian.PutUint32(buf, uint32(len(nonce)+len(ct)))
	copy(buf[4:], nonce)
	copy(buf[4+len(nonce):], ct)
	return buf, nil
}

// write 加密并写出一帧。
//
// 第 43 轮对照结论：**合成一次 write**。之前这里拆成 write(fd,4) + write(fd,body)
// 两次（依据是 strace 里官方服务端确实是两笔），但 Go 给 TCP 默认开 TCP_NODELAY，
// 两笔小写就是两个 TCP 段；真客户端有一半连接只读到 4 字节长度帧就哑掉（init 之
// 后的抓包：服务端先吐 `3c 00 00 00` 单独一段，客户端不再回自己的会话密钥）。
// 换成一次写之后（代理抓包里官方服务端那帧也是整段 64 字节一次到），ws/tcp 两种
// 模式的真客户端都能稳定走到 conf。要回到两笔写用 VSFRAMESPLIT=1。
func (c *codec) write(w io.Writer, pt []byte) error {
	if c.plain {
		_, err := w.Write(pt)
		return err
	}
	buf, err := c.encode(pt)
	if err != nil {
		return err
	}
	// 实验开关 VSWLAT（µs）：每次写帧之前先等一会儿，用来复现"中间多一跳代理"
	// 时的时序。实测真客户端**过代理时才肯开 chan**（同一套配置，直连 180 秒
	// 一次 chan 都没有，过代理 42 秒就有一个），而代理唯一的作用就是给每一笔
	// 加 1~2ms 延迟、把小 write 合并成块。
	if n := envMs("VSWLAT", 0); n > 0 {
		time.Sleep(time.Duration(n) * time.Microsecond)
	}
	// VSFRAMESPLIT=1：回到"长度头、载荷两次写"的老形态（对照用）。
	if os.Getenv("VSFRAMESPLIT") == "1" {
		if _, err = w.Write(buf[:4]); err != nil {
			return err
		}
		// 实验开关 VSSEGGAP（µs）：长度头和载荷之间再插一道缝。
		if n := envMs("VSSEGGAP", 0); n > 0 {
			time.Sleep(time.Duration(n) * time.Microsecond)
		}
		_, err = w.Write(buf[4:])
		return err
	}
	_, err = w.Write(buf)
	return err
}

// open 解密一帧 body。
func (c *codec) open(body []byte) ([]byte, error) {
	if c.plain {
		return body, nil
	}
	ns := c.aead.NonceSize()
	if len(body) < ns+c.aead.Overhead() {
		return nil, errors.New("frame too short")
	}
	if c.wantDir >= 0 && int(body[0]&0x80) != c.wantDir {
		return nil, errors.New("wrong nonce direction")
	}
	pt, err := c.aead.Open(nil, body[:ns], body[ns:], nil)
	if os.Getenv("VSFRAMEDUMP") != "" {
		// 打**明文**（加密后的 body 里前 12 字节是 nonce，看着是乱码，排查时没用）。
		logx.Debugf("帧 %dB %x / %q", len(body), body, pt)
	}
	return pt, err
}

// frameReader 保留"半帧"读取状态。
//
// 原来是 io.ReadFull(bufio.Reader)：read 中途超时（take() 把 loop 的读用
// SetReadDeadline(过去) 踢醒，读头读到一半就返回 timeout）时，读到的字节被
// 丢掉，下一次 read 从帧中间开始 → `frame too large: 3833681`（第 57 轮 soak
// 实录）→ 整条连接被判死。这里改成用 bufio 的 Read 自己攒，超时后状态留着，
// 下一次接着读。
type frameReader struct {
	cd   *codec
	r    *bufio.Reader
	hdr  [4]byte
	hn   int
	body []byte
	bn   int

	// kcp 虚连接：控制头里带的载荷长度（读完控制头后下一次 read 读它）。
	kcpBody int
}

// pending 是否读到了半帧。
func (f *frameReader) pending() bool { return f.hn > 0 || f.bn > 0 || f.kcpBody > 0 }

// isKCPFlag 判断 4 字节是不是虚连接的 flag（clse/conf/main/chan，全小写字母）。
func isKCPFlag(b []byte) bool {
	if len(b) != 4 {
		return false
	}
	for _, c := range b {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}

// readKCP 读一条虚连接消息。官方 kcp 线上没有 AEAD、也没有外层长度头，控制消息
// 按类型分形状（2026-12 relay 抓包，README 第 79 轮）：
//
//	4 字节 flag（clse/conf/main/chan，全小写字母）
//	5 字节控制帧：01 开流确认 / 06 开流 / 07 关流
//	13 字节控制帧：05 + u32 流号 + u32 已收 + u32 窗口
//	7 字节数据头：03/04 + u32 流号 + u16 len → 随后 len 字节载荷
//	7 字节心跳头：00/08 + 0xffffffff + u16 len(=0x1e) → 随后 30 字节时间戳
func (f *frameReader) readKCP() ([]byte, error) {
	if f.kcpBody > 0 {
		b := make([]byte, f.kcpBody)
		if _, err := io.ReadFull(f.r, b); err != nil {
			return nil, err
		}
		if os.Getenv("VSKCPLOG") == "1" {
			logx.Debugf("kcp 读 body %d 字节", len(b))
		}
		f.kcpBody = 0
		return b, nil
	}
	p, err := f.r.Peek(4)
	if err != nil {
		return nil, err
	}
	if isKCPFlag(p) {
		b := make([]byte, 4)
		if _, err := io.ReadFull(f.r, b); err != nil {
			return nil, err
		}
		return b, nil
	}
	var h [5]byte
	if _, err := io.ReadFull(f.r, h[:]); err != nil {
		return nil, err
	}
	if os.Getenv("VSKCPLOG") == "1" {
		logx.Debugf("kcp 读 type=0x%x ch=%d", h[0], binary.LittleEndian.Uint32(h[1:5]))
	}
	switch h[0] {
	case ctlReqData, ctlRespData, pingType, pongType:
		var ln [2]byte
		if _, err := io.ReadFull(f.r, ln[:]); err != nil {
			return nil, err
		}
		f.kcpBody = int(binary.LittleEndian.Uint16(ln[:]))
		return append(h[:], ln[:]...), nil
	case ctlAck:
		var ex [8]byte
		if _, err := io.ReadFull(f.r, ex[:]); err != nil {
			return nil, err
		}
		return append(h[:], ex[:]...), nil
	}
	out := make([]byte, 5)
	copy(out, h[:])
	return out, nil
}

// readKCPLenContent 读虚连接的 LenContent：[u32 LE 长度][数据]。
func (f *frameReader) readKCPLenContent() ([]byte, error) {
	var lb [4]byte
	if _, err := io.ReadFull(f.r, lb[:]); err != nil {
		return nil, err
	}
	n := int(binary.LittleEndian.Uint32(lb[:]))
	if n < 0 || n > 1<<20 {
		return nil, fmt.Errorf("kcp len too large: %d", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(f.r, b); err != nil {
		return nil, err
	}
	return b, nil
}

// readShortLen 读虚连接的 ShortLenContent：[u32 LE 长度][数据]（同 LenContent）。
func (f *frameReader) readShortLen() ([]byte, error) { return f.readKCPLenContent() }

func (f *frameReader) read() ([]byte, error) {
	if f.cd != nil && f.cd.plain {
		return f.readKCP()
	}
	for {
		if f.hn < 4 {
			m, err := f.r.Read(f.hdr[f.hn:])
			f.hn += m
			if f.hn < 4 {
				if err != nil {
					return nil, err
				}
				continue
			}
			n := int(binary.LittleEndian.Uint32(f.hdr[:]))
			if n == 0 {
				// 0 长度的"空帧"客户端偶尔会发（keepalive），当没事发生。
				f.hn = 0
				return nil, nil
			}
			if n > 1<<20 {
				f.hn = 0
				return nil, fmt.Errorf("frame too large: %d", n)
			}
			if cap(f.body) < n {
				f.body = make([]byte, n)
			} else {
				f.body = f.body[:n]
			}
			f.bn = 0
		}
		m, err := f.r.Read(f.body[f.bn:])
		f.bn += m
		if f.bn < len(f.body) {
			if err != nil {
				return nil, err
			}
			continue
		}
		body := f.body
		f.hn, f.bn = 0, 0
		return f.cd.open(body)
	}
}

// read 读一帧并解密（无状态版本，给测试用；线上走 session.rd）。
func (c *codec) read(r *bufio.Reader) ([]byte, error) {
	return (&frameReader{cd: c, r: r}).read()
}
