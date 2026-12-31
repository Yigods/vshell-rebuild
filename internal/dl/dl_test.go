package dl

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func init() {
	// 单测跑在 rebuild/ 目录下
	if _, err := os.Stat(Dir); err != nil {
		Dir = filepath.Join("..", "..", Dir)
	}
}

// TestAssetsServeEveryArch 确认发行包里的模板能被按规则找到。
func TestAssetsServeEveryArch(t *testing.T) {
	cases := []struct{ kind, mode, arch string }{
		{"stage", "tcp", "linux_amd64"},
		{"stage", "ws", "linux_arm64"},
		{"stage", "tcp", "windows_amd64.exe"},
		{"stageless", "dns", "linux_arm64"},
		{"stageless", "ebpf_tcp", "linux_amd64"},
		{"shellcode", "tcp", "windows_amd64.bin"},
		{"dll", "oss", "windows_i386.dll"},
	}
	for _, c := range cases {
		if !Has(c.kind, c.mode, c.arch) {
			t.Errorf("缺少模板 %s/%s_%s", c.kind, c.mode, c.arch)
		}
	}
	if _, err := Load("stage", "tcp", "windows_amd64"); err == nil {
		t.Error("裸 arch 不应该命中，应与官方一样报 file does not exist")
	}
}

// TestPatchAddrPort 校验 stage 的地址/端口替换规则。
func TestPatchAddrPort(t *testing.T) {
	data, err := Load("stage", "tcp", "linux_amd64")
	if err != nil {
		t.Skip(err)
	}
	orig := append([]byte(nil), data...)
	if err := PatchAddrPort(data, "10.20.30.40:47806"); err != nil {
		t.Fatal(err)
	}
	if string(data) == string(orig) {
		t.Fatal("PatchAddrPort 没有改动任何字节")
	}
	for _, slot := range addrSlots {
		pat := []byte{slot, slot, slot, slot}
		if n := countOf(data, pat); n != 0 {
			t.Errorf("占位 0x%02x 残留 %d 处", slot, n)
		}
	}
	if n := countOf(data, portPlaceholder); n != 0 {
		t.Errorf("端口占位残留 %d 处", n)
	}
	// 再打一次补丁结果必须不变（幂等）
	snapshot := string(data)
	if err := PatchAddrPort(data, "10.20.30.40:47806"); err != nil {
		t.Fatal(err)
	}
	if string(data) != snapshot {
		t.Error("重复打补丁结果不稳定")
	}
}

// TestGenerateKinds 覆盖各 kind 的产物与格式。
func TestGenerateKinds(t *testing.T) {
	base := Req{
		Kind: "stageless", Mode: "tcp", Arch: "linux_arm64",
		ConnectAddr: "10.20.30.40:47806", Vkey: "0123456789abcdef",
		Salt: "SALTSALT", DisconnectTimeout: 30, PingInterval: 10,
	}
	d1, name, err := Generate(base)
	if err != nil {
		t.Skip(err)
	}
	if name != "tcp_linux_arm64" {
		t.Errorf("文件名 = %q", name)
	}
	cfg, _, err := Read(d1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server != "10.20.30.40:47806" || cfg.Vkey != "0123456789abcdef" || cfg.L || cfg.E {
		t.Errorf("配置槽内容不符: %+v", cfg)
	}

	// listen 模式：L=true 且心跳固定 30/10
	d2, _, err := Generate(Req{Kind: "listen", Mode: "tcp", Arch: "linux_arm64",
		Host: "1.2.3.4", Port: 8443, Vkey: "k", Salt: "s"})
	if err != nil {
		t.Skip(err)
	}
	cfg2, _, _ := Read(d2, 0)
	if !cfg2.L || cfg2.D != 30 || cfg2.H != 10 || cfg2.Server != "1.2.3.4:8443" {
		t.Errorf("listen 配置槽不符: %+v", cfg2)
	}

	// stage 只支持 tcp/ws
	if _, _, err := Generate(Req{Kind: "stage", Mode: "kcp", Arch: "linux_amd64"}); err == nil {
		t.Error("stage 应拒绝 kcp")
	} else if err.Error() != "Stage support TCP/WS only" {
		t.Errorf("错误文案 = %q", err.Error())
	}
}

// TestFormats 校验 .c / .raw.txt 生成规则。
func TestFormats(t *testing.T) {
	bin, err := Load("shellcode", "tcp", "windows_amd64.bin")
	if err != nil {
		t.Skip(err)
	}
	if err := PatchAddrPort(bin, "10.20.30.40:47806"); err != nil {
		t.Fatal(err)
	}
	hex := FormatHex(bin)
	if len(hex) != len(bin)*2 {
		t.Errorf("hex 长度 %d, 期望 %d", len(hex), len(bin)*2)
	}
	c := FormatC(bin)
	if string(c[:len(cPrefix)]) != cPrefix {
		t.Error(".c 前缀不符")
	}
	if string(c[len(c)-len(cSuffix):]) != cSuffix {
		t.Error(".c 后缀不符")
	}
	if n := len(c) - len(cPrefix) - len(cSuffix); n != len(bin)*4 {
		t.Errorf(".c 转义串长度 %d, 期望 %d", n, len(bin)*4)
	}
}

func countOf(data, pat []byte) int {
	n := 0
	for i := 0; i+len(pat) <= len(data); i++ {
		if string(data[i:i+len(pat)]) == string(pat) {
			n++
		}
	}
	return n
}

// TestHostValidationAndOrder 覆盖 Stage/Shellcode 的地址解析、host 长度上限与模板查找顺序。
func TestHostValidationAndOrder(t *testing.T) {
	cases := []struct {
		name string
		req  Req
		want string
	}{
		{"stage raw invalid", Req{Kind: "stage", Mode: "tcp", Arch: "linux_amd64", ConnectAddr: "badhost"}, "host format error"},
		{"stage raw bad port", Req{Kind: "stage", Mode: "tcp", Arch: "linux_amd64", ConnectAddr: "1.2.3.4:notaport"}, "port format error"},
		{"stage raw port overflow", Req{Kind: "stage", Mode: "tcp", Arch: "linux_amd64", ConnectAddr: "1.2.3.4:70000"}, "port format error"},
		{"stage ws no port", Req{Kind: "stage", Mode: "ws", Arch: "linux_amd64", ConnectAddr: "ws://1.2.3.4/ws"}, "host format error"},
		{"stage ws invalid url", Req{Kind: "stage", Mode: "ws", Arch: "linux_amd64", ConnectAddr: "ws://%/ws"}, "host format error"},
		{"stage host too long", Req{Kind: "stage", Mode: "tcp", Arch: "linux_amd64", ConnectAddr: strings.Repeat("a", 33) + ":80"}, "host too long"},
		{"stage template missing before host too long", Req{Kind: "stage", Mode: "tcp", Arch: "does_not_exist", ConnectAddr: strings.Repeat("a", 33) + ":80"},
			"open stage/tcp_does_not_exist: file does not exist"},
		{"shellcode host too long", Req{Kind: "shellcode", Mode: "tcp", Arch: "windows_amd64.bin", ConnectAddr: strings.Repeat("a", 33) + ":80"}, "host too long"},
		{"shellcode host too long before template", Req{Kind: "shellcode", Mode: "tcp", Arch: "does_not_exist", ConnectAddr: strings.Repeat("a", 33) + ":80"}, "host too long"},
		{"shellcode invalid before template", Req{Kind: "shellcode", Mode: "tcp", Arch: "does_not_exist", ConnectAddr: "badhost"}, "host format error"},
		{"stage c not synthesized", Req{Kind: "stage", Mode: "tcp", Arch: "windows_amd64.exe.c", ConnectAddr: "10.20.30.40:47806"},
			"open stage/tcp_windows_amd64.exe.c: file does not exist"},
	}
	for _, tc := range cases {
		if _, _, err := Generate(tc.req); err == nil || err.Error() != tc.want {
			t.Errorf("%s: err=%v, want %q", tc.name, err, tc.want)
		}
	}
	// 合法 ws URL 必须能生成（server 用 host/port 补丁，不保留 ws:// 前缀）。
	if _, _, err := Generate(Req{Kind: "stage", Mode: "ws", Arch: "linux_amd64", ConnectAddr: "ws://1.2.3.4:443/ws"}); err != nil {
		t.Errorf("ws stage: %v", err)
	}
}

// TestShellcodeTextTemplates 验证 shellcode .c/.raw.txt 是对文本模板做全局替换，
// 与官方模板产物一致；.bin 与 .exe 分别走原始字节占位替换。
func TestShellcodeTextTemplates(t *testing.T) {
	if _, err := Load("shellcode", "tcp", "windows_amd64.c"); err != nil {
		t.Skip(err)
	}
	host, port := "10.20.30.40", 47806
	buf := make([]byte, 32)
	copy(buf, host)
	escHost := func(b []byte) string {
		var sb strings.Builder
		for _, v := range b {
			sb.WriteString("\\x")
			const hx = "0123456789abcdef"
			sb.WriteByte(hx[v>>4])
			sb.WriteByte(hx[v&0xf])
		}
		return sb.String()
	}
	// 期望：直接对官方 .c 模板做参考实现同款替换。
	cTmpl, _ := Load("shellcode", "tcp", "windows_amd64.c")
	wantC := append([]byte(nil), cTmpl...)
	for i, slot := range addrSlots {
		old := []byte(escHost([]byte{slot, slot, slot, slot}))
		nw := []byte(escHost(buf[i*4 : i*4+4]))
		wantC = bytes.ReplaceAll(wantC, old, nw)
	}
	wantC = bytes.ReplaceAll(wantC, []byte(escHost([]byte{0xd9, 0x03})), []byte(escHost([]byte{byte(port >> 8), byte(port)})))
	gotC, nameC, err := Generate(Req{Kind: "shellcode", Mode: "tcp", Arch: "windows_amd64.c", ConnectAddr: host + ":47806"})
	if err != nil {
		t.Fatal(err)
	}
	if nameC != "tcp_windows_amd64.c" || !bytes.Equal(gotC, wantC) {
		t.Errorf("shellcode .c mismatch (len got=%d want=%d, name=%q)", len(gotC), len(wantC), nameC)
	}

	// .raw.txt 同样按官方文本模板替换。
	rTmpl, err := Load("shellcode", "tcp", "windows_amd64.raw.txt")
	if err != nil {
		t.Fatal(err)
	}
	wantR := append([]byte(nil), rTmpl...)
	hex2 := func(b byte) string { return fmt.Sprintf("%02x", b) }
	for i, slot := range addrSlots {
		old := []byte(hex2(slot) + hex2(slot) + hex2(slot) + hex2(slot))
		val := buf[i*4 : i*4+4]
		nw := []byte(hex2(val[0]) + hex2(val[1]) + hex2(val[2]) + hex2(val[3]))
		wantR = bytes.ReplaceAll(wantR, old, nw)
	}
	wantR = bytes.ReplaceAll(wantR, []byte("d903"), []byte(hex2(byte(port>>8))+hex2(byte(port))))
	gotR, _, err := Generate(Req{Kind: "shellcode", Mode: "tcp", Arch: "windows_amd64.raw.txt", ConnectAddr: host + ":47806"})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotR, wantR) {
		t.Errorf("shellcode .raw.txt mismatch (len got=%d want=%d)", len(gotR), len(wantR))
	}
}

// TestListenerConfigDNSProxy 验证 dns/doh/dot 的 proxy 恒等于监听器 DNSDomain（即使为空）。
func TestListenerConfigDNSProxy(t *testing.T) {
	req := Req{Kind: "stageless", Mode: "dns", Arch: "linux_amd64", PublicDNS: "8.8.8.8",
		DNSDomain: "", Proxy: "http://evil.example:8080", Vkey: "k", Salt: "s", DisconnectTimeout: 30, PingInterval: 10}
	data, _, err := Generate(req)
	if err != nil {
		t.Skip(err)
	}
	cfg, _, err := Read(data, 0)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server != "8.8.8.8" || cfg.Proxy != "" {
		t.Errorf("empty DNSDomain: cfg=%+v", cfg)
	}
	req.DNSDomain = "d.example.com"
	data, _, err = Generate(req)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, _ = Read(data, 0)
	if cfg.Proxy != "d.example.com" {
		t.Errorf("DNSDomain proxy=%q", cfg.Proxy)
	}
}

// TestMangleUPX 验证 UPX 特征擦除覆盖 PE stamp/魔数/节名/横幅正文。
func TestMangleUPX(t *testing.T) {
	in := []byte("HEAD 4.22\x00UPX! MID UPX! UPX! UPX0 UPX1 UPX2 " +
		"$Info: This file is packed with the UPX executable packer $\n\x00" +
		"$Id: UPX 4.24 Copyright (C) 1996-2024 the UPX Team. $\n\x00TAIL")
	orig := append([]byte(nil), in...)
	out := mangleUPX(in)
	if len(out) != len(orig) {
		t.Fatalf("len changed: %d -> %d", len(orig), len(out))
	}
	if bytes.Contains(out, []byte("UPX")) {
		t.Errorf("UPX fingerprint remains: %q", out)
	}
	// 前缀/尾部不变，只有被替换区域变化。
	if !bytes.HasPrefix(out, []byte("HEAD ")) || !bytes.HasSuffix(out, []byte("TAIL")) {
		t.Errorf("framework bytes changed: %q", out)
	}
	// 横幅结构仍在（前缀 + 结尾 " $" + 换行）。
	if !bytes.Contains(out, []byte("$Info: ")) || !bytes.Contains(out, []byte(" $\n")) {
		t.Errorf("banner structure damaged: %q", out)
	}
	// 随机可打印字节范围（横幅正文区域）。
	for _, body := range []string{"$Info: ", "$Id: "} {
		i := bytes.Index(out, []byte(body))
		if i < 0 {
			continue
		}
		start := i + len(body)
		end := bytes.Index(out[start:], []byte(" $"))
		if end < 0 {
			t.Fatalf("banner end not found for %s", body)
		}
		for _, b := range out[start : start+end] {
			if b < 0x21 || b > 0x7e {
				t.Errorf("non-printable banner byte 0x%02x", b)
			}
		}
	}
}
