package core

// kcp 传输层：原程序 kcp 模式就是 xtaci/kcp-go（v5.x）+ FEC(10,3)。
//
// 实测（第 79 轮，真客户端 payload 连我们监听的抓包解密）：
//
//	监听器侧 BlockCrypt = AES-CFB，key = md5hex(EncryptSalt)（32 字节 ascii 十六进制）
//	FEC: dataShards=10, parityShards=3
//	线上包格式: [16B nonce][4B crc32][8B FEC 头(seqid4+type2+size2)][24B KCP 头][data]
//
// 注意 `/api/client/add`（服务端主动拨号 tp=kcp）用的却是 salsa20BlockCrypt，
// key = EncryptSalt 零填充到 32 字节（第 78 轮实测官方拨号被这么解开的），
// 所以拨号那边的 crypt 单独留了一个函数。两边不一致是原程序自己的行为。

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"time"

	kcp "github.com/xtaci/kcp-go/v5"

	"vshell/rebuild/internal/logx"
)

// kcpSaltKey 复刻原程序把 salt 变 32 字节 key 的做法：零填充（长度 ≥32 截断）。
func kcpSaltKey(salt string) []byte {
	k := make([]byte, 32)
	copy(k, salt)
	return k
}

// kcpMD5Hex 是 md5(salt) 的十六进制小写串（与 core 帧加密用同一个 md5hex）。
// 单独写一份是为了不依赖调用顺序，语义上和 frame.go 的 md5hex 一致。
func kcpMD5Hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

// kcpListen 按原程序的参数开一个 kcp 监听：AES(md5hex(salt)) + FEC(10,3)。
func kcpListen(addr, salt string) (*kcp.Listener, error) {
	bc, err := kcp.NewAESBlockCrypt([]byte(kcpMD5Hex(salt)))
	if err != nil {
		return nil, err
	}
	return kcp.ListenWithOptions(addr, bc, 10, 3)
}

// kcpDial 按原程序 `/api/client/add` 的拨号参数连一个 kcp 对端：
// salsa20BlockCrypt，key = salt 零填充 32 字节 + FEC(10,3)。
func kcpDial(addr, salt string) (*kcp.UDPSession, error) {
	bc, err := kcp.NewSalsa20BlockCrypt(kcpSaltKey(salt))
	if err != nil {
		return nil, err
	}
	return kcp.DialWithOptions(addr, bc, 10, 3)
}

// kcpTuneConn 把 net.Conn 是 kcp 会话的那种做一遍调优。
func kcpTuneConn(c net.Conn) {
	if s, ok := c.(*kcp.UDPSession); ok {
		kcpTune(s)
	}
}

// kcpTune 是原程序对 kcp 会话做的调优（反编译 w06ecFm2rKLn.Ahc4Mk49C）：
// SetStreamMode(true) / 窗口 1024 / 读写缓冲 2048 / NoDelay(0,10,0,1) / ACKNoDelay。
func kcpTune(c *kcp.UDPSession) {
	if c == nil {
		return
	}
	c.SetStreamMode(true)
	c.SetWindowSize(1024, 1024)
	c.SetReadBuffer(2048)
	c.SetWriteBuffer(2048)
	c.SetNoDelay(0, 10, 0, 1)
	c.SetACKNoDelay(true)
}

// kcpHandshake 走 kcp 虚连接的握手（官方抓包，README 第 79 轮）：
//
//	C>S ShortLen("4.9.3") ×2
//	S>C 32B md5hex("4.9.3")（会话密钥，裸写）
//	C>S 32B 客户端密钥（md5hex(vkey)）
//	S>C "sucs"
//
// 之后客户端发 4 字节 role（conf/main/chan），后面的逻辑与 tcp 相同（载荷级别一致）。
func (s *session) kcpHandshake() error {
	for i := 0; i < 2; i++ {
		b, err := s.fr.readShortLen()
		if err != nil {
			return err
		}
		if string(b) != ProtoVersion {
			logx.Debugf("listener %d kcp 版本不符: %q", s.ln.Id, string(b))
			return fmt.Errorf("kcp version mismatch: %q", string(b))
		}
	}
	if err := s.rawWrite([]byte(s.srv.sessKey)); err != nil {
		return err
	}
	key := make([]byte, 32)
	if _, err := io.ReadFull(s.r, key); err != nil {
		return err
	}
	s.clientKey = string(key)
	s.geoLoc = GeoLookup(s.remoteIP)
	if d := sucsDelay(); d > 0 {
		time.Sleep(d)
	}
	if err := s.send([]byte(okFlag)); err != nil {
		return err
	}
	s.hsDone = time.Now()
	logx.Debugf("listener %d kcp 握手 %v key=%s", s.ln.Id, s.hsDone.Sub(s.born).Round(time.Millisecond), s.clientKey)
	if s.clientKey != "" {
		s.srv.resolve(s, s.clientKey, s.ln)
	}
	return nil
}
