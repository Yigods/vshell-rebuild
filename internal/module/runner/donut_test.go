package runner

import (
	"bytes"
	"encoding/binary"
	"os"
	"testing"
)

func TestPluginExeTemplates(t *testing.T) {
	content := make([]byte, 100)
	for i := range content {
		content[i] = byte((i*13 + 5) % 251)
	}
	read := func(p string) []byte {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	base := "testdata/wincap/"
	for _, tc := range []struct {
		kind, arch, file string
	}{
		{"exe", "amd64", "amd64_k.exe.bin"},
		{"dll", "amd64", "amd64_k.dll.bin"},
		{"exe", "i386", "i386_k.exe.bin"},
	} {
		got, err := buildPluginPayload(tc.kind, tc.arch, content)
		if err != nil {
			t.Fatal(err)
		}
		want := read(base + tc.file)
		if !bytes.Equal(got, want) {
			n := len(got)
			if len(want) < n {
				n = len(want)
			}
			first := -1
			for i := 0; i < n; i++ {
				if got[i] != want[i] {
					first = i
					break
				}
			}
			t.Fatalf("%s/%s mismatch len got=%d want=%d first=%d", tc.kind, tc.arch, len(got), len(want), first)
		}
	}
	// .net: 检查结构与可解密
	out, err := buildPluginPayload("net", "amd64", content)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 13+pluginInstSize+pluginModSize+len(content)+pluginPadSize+len(pluginLoaderAMD64) {
		t.Fatalf("net len %d", len(out))
	}
	inst := out[13 : 13+pluginInstSize]
	if binary.LittleEndian.Uint32(inst[0:]) != uint32(4992+len(content)) {
		t.Fatal("inst len")
	}
	if binary.LittleEndian.Uint32(inst[0x234:]) != 3 {
		t.Fatal("entropy")
	}
	km := inst[4:20]
	kc := inst[20:36]
	encBody := out[13+pluginEncOff : 13+pluginInstSize+pluginModSize+len(content)]
	pt := donutEncrypt(km, kc, encBody)
	if binary.LittleEndian.Uint32(pt[0:]) != 52 {
		t.Fatalf("ApiCount %d", binary.LittleEndian.Uint32(pt[0:]))
	}
	if string(pt[4:4+len("ole32;oleaut32;wininet;mscoree;shell32")]) != "ole32;oleaut32;wininet;mscoree;shell32" {
		t.Fatal("DllNames")
	}
	off := pluginInstSize - pluginEncOff
	if binary.LittleEndian.Uint32(pt[off:]) != 2 {
		t.Fatalf("ModType %d", binary.LittleEndian.Uint32(pt[off:]))
	}
	if !bytes.Equal(pt[off+pluginModSize:], content) {
		t.Fatal("orig bytes mismatch")
	}
	// 对照一个带固定随机字段的 .net 样本，用样本的随机字段重建验证结构（跳过随机字段位置）
	if !bytes.Equal(out[len(out)-len(pluginLoaderAMD64):], pluginLoaderAMD64) {
		t.Fatal("loader tail")
	}
}

func TestPluginNetMatchesSampleWithInjectedRand(t *testing.T) {
	content := make([]byte, 100)
	for i := range content {
		content[i] = byte((i*13 + 5) % 251)
	}
	want, err := os.ReadFile("testdata/wincap/amd64_k.net.bin")
	if err != nil {
		t.Fatal(err)
	}
	inst := want[13 : 13+pluginInstSize]
	km := inst[4:20]
	kc := inst[20:36]
	iv := inst[0x28:0x30]
	// 解密 body 拿到 sig/mmk/mctr/domain
	body := want[13+pluginEncOff : 13+pluginInstSize+pluginModSize+len(content)]
	pt := donutEncrypt(append([]byte(nil), km...), append([]byte(nil), kc...), body)
	ptInst := append(append([]byte(nil), inst[:pluginEncOff]...), pt[:pluginInstSize-pluginEncOff]...)
	sig := ptInst[0x7f0:0x7f8]
	mmk := ptInst[0x8f8:0x908]
	mctr := ptInst[0x908:0x918]
	dy := pt[pluginInstSize-pluginEncOff : pluginInstSize-pluginEncOff+pluginModSize]
	domain := dy[0x10c : 0x10c+8]
	pad := want[13+pluginInstSize+pluginModSize+len(content) : 13+pluginInstSize+pluginModSize+len(content)+pluginPadSize]
	seq := [][]byte{append([]byte(nil), km...), append([]byte(nil), kc...), append([]byte(nil), iv...)}
	var byteIdx, letIdx int
	oldB, oldL := pluginRandBytes, pluginRandLetters
	defer func() { pluginRandBytes, pluginRandLetters = oldB, oldL }()
	pluginRandBytes = func(n int) []byte {
		if n == 16 && byteIdx < 2 {
			b := seq[byteIdx]
			byteIdx++
			return b
		}
		switch {
		case n == 8:
			byteIdx = 2
			return append([]byte(nil), iv...)
		case n == 16:
			b := mmk
			if letIdx > 0 {
				b = mctr
			}
			letIdx++
			return append([]byte(nil), b...)
		}
		// pad
		return append([]byte(nil), pad...)
	}
	calls := 0
	pluginRandLetters = func(n int) []byte {
		calls++
		if n == 8 && calls == 1 {
			return append([]byte(nil), sig...)
		}
		return append([]byte(nil), domain...)
	}
	got, err := buildPluginPayload("net", "amd64", content)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		n := len(got)
		if len(want) < n {
			n = len(want)
		}
		first := -1
		for i := 0; i < n; i++ {
			if got[i] != want[i] {
				first = i
				break
			}
		}
		t.Fatalf("net mismatch len got=%d want=%d first=%d gotb=%x wantb=%x", len(got), len(want), first, got[first], want[first])
	}
}
