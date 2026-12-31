package agent

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// 与 github.com/nknorg/encrypted-stream 兼容的加密流（AES-GCM，随机 nonce）。
// 依据：Kuna 反编译 X0Y4oFrFUW.PlWLjs_1H / F5sjY4 / YvtEFUKBqKY（0x112bae0/0x112d3a0/0x153af80）
// 与 130 原版实测：
//   - 流密钥 = ASCII(MD5-hex(listener.EncryptSalt))（32 字节 → AES-256-GCM）；salt=salttmp 实测命中；
//   - Config: MaxChunkSize=0xffff, Initiator=false（服务端为 responder）, SequentialNonce=false,
//     DisableNonceVerification=false；
//   - 每帧：4 字节 LE 长度(=nonce12+密文+tag16) + nonce + AES-GCM(明文)；nonce[0] 高 bit 标记角色
//     （initiator=true 清 0，false 置 1；接收端校验对端方向）。
//
// 只用于 agent 协议连接；HTTP/6 字节 token 下载分支仍是明文原始 conn。
const encMaxChunk = 0xffff

type encConn struct {
	net.Conn
	r         *bufio.Reader // 底层读取源（可以是带 Peek 缓冲的 bufio.Reader）
	aead      cipher.AEAD
	initiator bool
	rbuf      []byte
	rmu       sync.Mutex
	wmu       sync.Mutex
	closed    bool
}

func newEncConn(c net.Conn, r io.Reader, salt string, initiator bool) (*encConn, error) {
	key := []byte(md5HexString(salt)) // ASCII hex of md5(salt) → 32 bytes
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if r == nil {
		r = c
	}
	return &encConn{Conn: c, r: bufio.NewReaderSize(r, 0x8000), aead: aead, initiator: initiator}, nil
}

// Write 实现了 encrypted-stream 的分块加密写：每次 Write 的每个 ≤65535 块编码为一个长度前缀帧。
func (e *encConn) Write(b []byte) (int, error) {
	e.wmu.Lock()
	defer e.wmu.Unlock()
	written := 0
	for written < len(b) {
		n := len(b) - written
		if n > encMaxChunk {
			n = encMaxChunk
		}
		nonce := make([]byte, e.aead.NonceSize())
		if _, err := rand.Read(nonce); err != nil {
			return written, err
		}
		if e.initiator {
			nonce[0] &= 0x7f
		} else {
			nonce[0] |= 0x80
		}
		ct := e.aead.Seal(nil, nonce, b[written:written+n], nil)
		wire := make([]byte, 4, 4+len(nonce)+len(ct))
		binary.LittleEndian.PutUint32(wire, uint32(len(nonce)+len(ct)))
		wire = append(wire, nonce...)
		wire = append(wire, ct...)
		if _, err := e.Conn.Write(wire); err != nil {
			return written, err
		}
		written += n
	}
	return written, nil
}

// Read 读取并解密下一帧（明文跨 Read 调用缓冲）。
func (e *encConn) Read(p []byte) (int, error) {
	e.rmu.Lock()
	defer e.rmu.Unlock()
	if len(e.rbuf) == 0 {
		var hdr [4]byte
		if _, err := io.ReadFull(e.r, hdr[:]); err != nil {
			return 0, err
		}
		n := int(binary.LittleEndian.Uint32(hdr[:]))
		if n <= 0 || n > encMaxChunk+28 {
			return 0, fmt.Errorf("invalid encrypted frame size %d", n)
		}
		wire := make([]byte, n)
		if _, err := io.ReadFull(e.r, wire); err != nil {
			return 0, err
		}
		ns := e.aead.NonceSize()
		if n <= ns {
			return 0, fmt.Errorf("invalid ciphertext size %d", n)
		}
		nonce := wire[:ns]
		// 方向校验（DisableNonceVerification=false）：本端 initiator 时要求对端 nonce 高 bit = 1，否则 = 0。
		bit := nonce[0] >> 7
		if (e.initiator && bit != 1) || (!e.initiator && bit != 0) {
			return 0, errors.New("wrong nonce direction")
		}
		pt, err := e.aead.Open(nil, nonce, wire[ns:], nil)
		if err != nil {
			return 0, fmt.Errorf("decrypt failed: %w", err)
		}
		e.rbuf = pt
	}
	n := copy(p, e.rbuf)
	e.rbuf = e.rbuf[n:]
	return n, nil
}

func (e *encConn) Close() error {
	e.closed = true
	return e.Conn.Close()
}

// 保底接口：SetDeadline 等沿用嵌入的 net.Conn。
var _ net.Conn = (*encConn)(nil)
var _ = time.Time{}
