package tunnel

import "testing"

func TestS5ReplyPayload(t *testing.T) {
	// 正常应答帧：[u32 LE len]["->|1|<-"]，len = 7
	normal := append([]byte{7, 0, 0, 0}, []byte("->|1|<-")...)
	if d, crash := s5ReplyPayload(normal); crash || string(d) != "->|1|<-" {
		t.Fatalf("normal: %q crash=%v", d, crash)
	}
	// 声明长度比实际短：只取声明的字节（与官方切片语义一致）
	short := append([]byte{2, 0, 0, 0}, []byte("abcdef")...)
	if d, crash := s5ReplyPayload(short); crash || string(d) != "ab" {
		t.Fatalf("short: %q crash=%v", d, crash)
	}
	// FCUDP5=1 裸回显：开头是 socks5 UDP 头 00 00 00 01 → LE 长度 16MB，越界
	raw := append([]byte{0, 0, 0, 1}, []byte{127, 0, 0, 1, 0x27, 0x0f, 'E', '0'}...)
	if d, crash := s5ReplyPayload(raw); !crash || string(d) != string(raw[4:]) {
		t.Fatalf("raw: %q crash=%v", d, crash)
	}
	// 不足 4 字节也属于官方会越界的输入
	if _, crash := s5ReplyPayload([]byte{1, 2}); !crash {
		t.Fatal("len<4 should crash")
	}
}

func TestQuirkEnabled(t *testing.T) {
	t.Setenv("VSQUIRK", "")
	if quirkEnabled("udp5") {
		t.Fatal("empty VSQUIRK should disable")
	}
	for _, v := range []string{"udp5", "all", "1", "foo, udp5", "udp5,bar"} {
		t.Setenv("VSQUIRK", v)
		if !quirkEnabled("udp5") {
			t.Fatalf("VSQUIRK=%q should enable udp5", v)
		}
	}
	for _, v := range []string{"foo", "udp", "udp55"} {
		t.Setenv("VSQUIRK", v)
		if quirkEnabled("udp5") {
			t.Fatalf("VSQUIRK=%q should not enable udp5", v)
		}
	}
}
