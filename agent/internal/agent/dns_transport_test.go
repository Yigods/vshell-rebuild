package agent

import (
	"bytes"
	"encoding/base32"
	"encoding/binary"
	"strings"
	"testing"
)

func dnsNameWireLen(msg []byte) int {
	// 从 offset 12 起的 QNAME 线长度（含 root）
	off := 12
	start := off
	for off < len(msg) {
		l := int(msg[off])
		off++
		if l == 0 {
			return off - start
		}
		off += l
	}
	return -1
}

func TestDNSQueryEncode(t *testing.T) {
	payload := make([]byte, 8+1+20)
	for i := range payload {
		payload[i] = byte(i*7 + 3)
	}
	q := buildDNSQuery(0x1234, payload, "t.example.com")
	if binary.BigEndian.Uint16(q[0:2]) != 0x1234 || binary.BigEndian.Uint16(q[2:4]) != 0x0100 || binary.BigEndian.Uint16(q[4:6]) != 1 {
		t.Fatalf("bad header: % x", q[:12])
	}
	if binary.BigEndian.Uint16(q[len(q)-4:len(q)-2]) != 16 || binary.BigEndian.Uint16(q[len(q)-2:]) != 1 {
		t.Fatalf("bad qtype/qclass: % x", q[len(q)-4:])
	}
	// 解析 labels：还原 base32 payload 并核对后缀
	var labels []string
	off := 12
	for {
		l := int(q[off])
		off++
		if l == 0 {
			break
		}
		labels = append(labels, string(q[off:off+l]))
		off += l
	}
	if len(labels) < 4 {
		t.Fatalf("labels %v", labels)
	}
	suffix := labels[len(labels)-3:]
	if suffix[0] != "t" || suffix[1] != "example" || suffix[2] != "com" {
		t.Fatalf("suffix %v", suffix)
	}
	enc := ""
	for _, l := range labels[:len(labels)-3] {
		if len(l) > 63 {
			t.Fatalf("label too long %d", len(l))
		}
		enc += l
	}
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(enc))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !bytes.Equal(raw, payload) {
		t.Fatalf("payload roundtrip mismatch")
	}
}

func encodeTXTForTest(frames [][]byte) []byte {
	content := make([]byte, 0, 64)
	for _, f := range frames {
		var l [2]byte
		binary.BigEndian.PutUint16(l[:], uint16(len(f)))
		content = append(content, l[0], l[1])
		content = append(content, f...)
	}
	var rdata []byte
	for len(content) > 0 {
		n := len(content)
		if n > 255 {
			n = 255
		}
		rdata = append(rdata, byte(n))
		rdata = append(rdata, content[:n]...)
		content = content[n:]
	}
	if len(rdata) == 0 {
		rdata = []byte{0}
	}
	return rdata
}

func buildReplyForTest(id uint16, qname []byte, txt []byte) []byte {
	msg := make([]byte, 12)
	binary.BigEndian.PutUint16(msg[0:2], id)
	binary.BigEndian.PutUint16(msg[2:4], 0x8400)
	binary.BigEndian.PutUint16(msg[4:6], 1)
	binary.BigEndian.PutUint16(msg[6:8], 1)
	msg = append(msg, qname...)
	msg = append(msg, 0, 16, 0, 1) // QTYPE TXT QCLASS IN
	// answer: name pointer -> offset 12, TXT, IN, TTL 60, rdlen, rdata
	msg = append(msg, 0xc0, 0x0c, 0, 16, 0, 1, 0, 0, 0, 60)
	var l [2]byte
	binary.BigEndian.PutUint16(l[:], uint16(len(txt)))
	msg = append(msg, l[0], l[1])
	msg = append(msg, txt...)
	return msg
}

func TestDNSParseReply(t *testing.T) {
	payload := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9}
	q := buildDNSQuery(0xabcd, payload, "t.example.com")
	qname := q[12 : len(q)-4]
	frames := [][]byte{[]byte("frame-one-data"), []byte("second-frame"), {0xde, 0xad, 0xbe, 0xef}}
	reply := buildReplyForTest(0xabcd, qname, encodeTXTForTest(frames))
	got, err := parseDNSReply(reply, 0xabcd)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(got) != len(frames) {
		t.Fatalf("frames %d != %d", len(got), len(frames))
	}
	for i := range frames {
		if !bytes.Equal(got[i], frames[i]) {
			t.Fatalf("frame %d mismatch: %x vs %x", i, got[i], frames[i])
		}
	}
	// 空应答 rdata=[0x00]
	empty := buildReplyForTest(0xabcd, qname, []byte{0})
	got, err = parseDNSReply(empty, 0xabcd)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty reply: %v %v", got, err)
	}
	// ID 不匹配
	if _, err := parseDNSReply(reply, 0x1111); err == nil {
		t.Fatal("expected id mismatch error")
	}
}

func TestDNSMaxPayloadLen(t *testing.T) {
	for _, dom := range []string{"t.example.com", "ns.example.com", "a.b.c.d.e.f.example.org"} {
		maxL := dnsMaxPayloadLen(dom)
		if maxL < 9+50 {
			t.Fatalf("domain %q max payload too small: %d", dom, maxL)
		}
		q := buildDNSQuery(1, make([]byte, maxL), dom)
		if n := dnsNameWireLen(q); n < 0 || n > 255 {
			t.Fatalf("domain %q maxLen=%d name wire len=%d", dom, maxL, n)
		}
		if len(q) > 512 {
			t.Fatalf("domain %q query packet too large: %d", dom, len(q))
		}
		q2 := buildDNSQuery(1, make([]byte, maxL+1), dom)
		if n := dnsNameWireLen(q2); n <= 255 {
			t.Fatalf("domain %q maxLen=%d but +1 still fits (len=%d)", dom, maxL, n)
		}
	}
}
