package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"fmt"
)

func md5hex(s string) string {
	x := md5.Sum([]byte(s))
	return hex.EncodeToString(x[:])
}

// seal/open：key = md5hex(secret) 的 32 字节 ascii，AES-256-GCM，nonce 12 前缀
func open(secret string, data []byte) ([]byte, error) {
	blk, err := aes.NewCipher([]byte(md5hex(secret)))
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	if len(data) < g.NonceSize()+g.Overhead() {
		return nil, fmt.Errorf("short")
	}
	return g.Open(nil, data[:g.NonceSize()], data[g.NonceSize():], nil)
}

func seal(secret string, pt []byte) ([]byte, error) {
	blk, _ := aes.NewCipher([]byte(md5hex(secret)))
	g, _ := cipher.NewGCM(blk)
	nonce := make([]byte, g.NonceSize())
	// 用递增 nonce 便于对比
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	return g.Seal(nil, nonce, pt, nil), nil
}

// splitFrames 按 [u32 LE len][payload] 切帧
func splitFrames(b []byte) ([][]byte, []byte) {
	var out [][]byte
	for len(b) >= 4 {
		n := int(binary.LittleEndian.Uint32(b[:4]))
		if n > len(b)-4 {
			break
		}
		out = append(out, b[4:4+n])
		b = b[4+n:]
	}
	return out, b
}
