package remote

import "testing"

func TestGBKRoundTrip(t *testing.T) {
	s := "中文测试 ABC 你好世界"
	enc := encodeGBK(s)
	if string(enc) == s {
		t.Fatal("expected GBK bytes to differ from UTF-8")
	}
	if got := decodeGBK(enc); got != s {
		t.Fatalf("decodeGBK=%q want %q", got, s)
	}
}

func TestTermOutputDecoderAdaptive(t *testing.T) {
	// 合法 UTF-8（官方 ConPTY agent）原样透传，包括中文和 ANSI。
	var d termOutputDecoder
	s := "\x1b[32m你好\x1b[0m"
	if got := d.Decode([]byte(s)); got != s || d.Mode() != 1 {
		t.Fatalf("utf8 passthrough got %q mode=%d", got, d.Mode())
	}
	// GBK 分块输入（半个汉字跨块）能拼回 UTF-8 并进入 GBK 模式。
	var g termOutputDecoder
	gbk := encodeGBK("中文输出")
	var out string
	for _, b := range gbk {
		out += g.Decode([]byte{b})
	}
	if out != "中文输出" || g.Mode() != 2 {
		t.Fatalf("gbk stream got %q mode=%d", out, g.Mode())
	}
}

func TestScreenUnsupportedTp(t *testing.T) {
	for _, tp := range []string{"dns", "doh", "dot", "oss"} {
		if !screenUnsupportedTp(tp) {
			t.Fatalf("%s should be rejected", tp)
		}
	}
	for _, tp := range []string{"", "tcp", "ws", "kcp"} {
		if screenUnsupportedTp(tp) {
			t.Fatalf("%s should be supported", tp)
		}
	}
}
