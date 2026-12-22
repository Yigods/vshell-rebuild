package core

import (
	"encoding/binary"
	"testing"
)

func TestOSSTunnelSealOpenAndPeerName(t *testing.T) {
	tun := &ossTunnel{key: []byte(md5hex("s2salt"))}
	pt := encodeOSSPacket(42, []ossMsg{{typ: 1, a: 7, data: []byte("xyz")}})
	ct := tun.seal(pt)
	if len(ct) < 16+len(pt) {
		t.Fatalf("sealed too short: %d", len(ct))
	}
	got, ok := tun.open(ct)
	if !ok || string(got) != string(pt) {
		t.Fatalf("open=%q ok=%v", got, ok)
	}
	// 篡改密文必须失败
	ct[len(ct)-1] ^= 0xff
	if _, ok := tun.open(ct); ok {
		t.Fatal("tampered ciphertext should fail")
	}
	// 频道名合法性：必须是 host:port
	if !ossValidPeer("127.0.0.1:8080") || ossValidPeer("../x") || ossValidPeer("127.0.0.1") {
		t.Fatal("peer name validation wrong")
	}
}

func TestEncodeOSSPacket(t *testing.T) {
	// encodeOSSPacket 输出 [u32 crc][消息...]；消息头含 cid/typ/f2/a/c/d/len/data
	b := encodeOSSPacket(42, []ossMsg{{typ: 1, a: 7, data: []byte("xyz")}})
	if len(b) != 4+24+3 {
		t.Fatalf("packet len=%d", len(b))
	}
	if binary.LittleEndian.Uint32(b[:4]) == 0 {
		t.Fatal("crc field should be filled for non-empty packet")
	}
	if binary.LittleEndian.Uint32(b[4:8]) != 42 || binary.LittleEndian.Uint32(b[24:28]) != 3 {
		t.Fatal("packet header fields mismatch")
	}
}
