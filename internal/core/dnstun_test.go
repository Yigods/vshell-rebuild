package core

import (
	"encoding/binary"
	"testing"
)

func TestDNSParseQueryRoundTrip(t *testing.T) {
	// 构造最小 DNS 查询：ID=0x1234，标准查询，QDCOUNT=1，名字 a.b.c，QTYPE=16(QTXT)
	pkt := []byte{0x12, 0x34, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	pkt = append(pkt, 1, 'a', 1, 'b', 1, 'c', 0)
	pkt = append(pkt, 0, 16, 0, 1)
	p := parseDNSQuery(pkt)
	if !p.ok || p.qtype != 16 {
		t.Fatalf("parse ok=%v qtype=%d qend=%d", p.ok, p.qtype, p.qEnd)
	}
	if got := byteStrs(p.labels); len(got) != 3 || got[0] != "a" || got[2] != "c" {
		t.Fatalf("labels=%v", got)
	}
	rec := encodeDNSRecord(7, dnsMsg{typ: dnsTypeData, f2: dnsF2Data, a: 1, c: 0, d: 1,
		data: []byte("hello")})
	if len(rec) != 26+5 {
		t.Fatalf("record len=%d", len(rec))
	}
	reply := dnsBuildReply(pkt, p.qEnd, nil, 0x8400, rec, true)
	if len(reply) <= p.qEnd {
		t.Fatalf("reply too short")
	}
	if binary.BigEndian.Uint16(reply[0:2]) != 0x1234 {
		t.Fatalf("reply id mismatch")
	}
	if binary.BigEndian.Uint16(reply[6:8]) != 1 {
		t.Fatalf("reply ANCOUNT != 1")
	}
	// 截断/畸形包不能 panic
	for _, b := range [][]byte{nil, {1}, {0, 1, 2}, append(append([]byte{}, pkt[:12]...), 0xC0, 0x0C)} {
		_ = parseDNSQuery(b)
	}
}

func TestDNSNameCompressionAndSkip(t *testing.T) {
	pkt := []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	pkt = append(pkt, 1, 'x', 1, 'y', 1, 'z', 0)
	labels, end, ok := parseQName(pkt, 12)
	if !ok || end != len(pkt) || len(labels) != 3 || string(labels[2]) != "z" {
		t.Fatalf("labels=%q end=%d ok=%v", byteStrs(labels), end, ok)
	}
	// 名字后跟 4 字节 QTYPE/QCLASS 时，skipDNSName 要恰好吃掉名字部分
	withq := append(append([]byte{}, pkt...), 0, 16, 0, 1)
	if o, ok := skipDNSName(withq, 12); !ok || o != end {
		t.Fatalf("skip=%d want=%d ok=%v", o, end, ok)
	}
	if o, ok := skipDNSName([]byte{1, 'a', 0, 9}, 0); !ok || o != 3 {
		t.Fatalf("skip=%d ok=%v", o, ok)
	}
	if _, ok := skipDNSName([]byte{5, 'a'}, 0); ok {
		t.Fatal("truncated name should fail")
	}
	// 压缩指针按 2 字节跳过
	if o, ok := skipDNSName([]byte{0xC0, 0x0C}, 0); !ok || o != 2 {
		t.Fatalf("ptr skip=%d ok=%v", o, ok)
	}
}
