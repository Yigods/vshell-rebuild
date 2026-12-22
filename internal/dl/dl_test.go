package dl

import (
	"os"
	"path/filepath"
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
