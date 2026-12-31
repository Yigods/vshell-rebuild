package core

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vshell/rebuild/internal/dl"
	"vshell/rebuild/internal/model"
)

func TestTryServeStageWindowsAmd64(t *testing.T) {
	oldDir := dl.Dir
	if _, err := os.Stat("../../_assets/stage"); err == nil {
		dl.Dir = "../../_assets"
	} else if _, err := os.Stat("_assets/stage"); err == nil {
		dl.Dir = "_assets"
	}
	t.Cleanup(func() { dl.Dir = oldDir })

	ln := &model.Listener{
		Id: 1, Mode: "tcp", ListenAddr: "0.0.0.0:28090",
		ConnectAddr: "100.104.230.76:28090",
		Vkey:        "VkTestStage12345", EncryptSalt: "StTestSalt1234",
		PingInterval: 20, DisconnectTimeout: 60,
	}
	// 40 字节请求：magic + 大端端口 + 32 字节 host（服务端不校验 host/port）。
	// 请求头里的 host:port 与监听器 ConnectAddr 故意不同：官方直连 stage 用请求里
	// 携带的 host:port 填配置槽（不是 ConnectAddr）。
	pkt := append([]byte("w64   "), byte(0x12), byte(0x34))
	host := []byte("9.8.7.6")
	pkt = append(pkt, host...)
	pkt = append(pkt, bytes.Repeat([]byte{0}, 32-len(host))...)

	srvConn, cliConn := net.Pipe()
	defer cliConn.Close()
	done := make(chan bool, 1)
	recv := make(chan []byte, 1)
	go func() {
		br := bufio.NewReader(srvConn)
		handled := (&Server{}).tryServeStage(ln, srvConn, br)
		_ = srvConn.Close()
		done <- handled
	}()
	go func() {
		_, _ = cliConn.Write(pkt)
		_ = cliConn.SetReadDeadline(time.Now().Add(15 * time.Second))
		b, _ := io.ReadAll(cliConn)
		recv <- b
	}()

	select {
	case handled := <-done:
		if !handled {
			t.Fatal("stage 请求未被识别")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("tryServeStage 超时")
	}
	data := <-recv
	asset, err := dl.Load("shellcode", "tcp", "windows_amd64.exe")
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != len(asset) {
		t.Fatalf("响应长度=%d 期望=%d", len(data), len(asset))
	}
	dec := make([]byte, len(data))
	for i, b := range data {
		dec[i] = b ^ 0x99
	}
	// 期望值：同一模板写入固定 d=30/h=10 的监听器配置槽。
	want := append([]byte(nil), asset...)
	cfg := dl.CoreConfig{Server: "9.8.7.6:4660", Type: ln.Mode, Vkey: ln.Vkey, Salt: ln.EncryptSalt, D: 30, H: 10}
	if _, err := dl.PatchCore(want, cfg); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(dec, want) {
		t.Fatal("stage 下发内容与预期不一致（配置槽或 XOR 0x99）")
	}
	gotCfg, _, err := dl.Read(dec, 0)
	if err != nil {
		t.Fatal(err)
	}
	if gotCfg.Server != "9.8.7.6:4660" || gotCfg.Vkey != ln.Vkey || gotCfg.Salt != ln.EncryptSalt ||
		gotCfg.Type != "tcp" || gotCfg.D != 30 || gotCfg.H != 10 || gotCfg.L || gotCfg.E {
		t.Fatalf("配置槽字段不符: %+v", gotCfg)
	}
}

func TestTryServeStageIgnoresNormalFrames(t *testing.T) {
	raw := "\x05\x00\x00\x00" + ProtoVersion
	br := bufio.NewReader(strings.NewReader(raw))
	ln := &model.Listener{Id: 1, Mode: "tcp"}
	if (&Server{}).tryServeStage(ln, nil, br) {
		t.Fatal("正常版本帧被误判为 stage")
	}
	head, _ := br.Peek(4)
	if string(head) != "\x05\x00\x00\x00" {
		t.Fatalf("Peek 后数据被消费: %q", head)
	}
}

func TestStageMagicAssetsExist(t *testing.T) {
	oldDir := dl.Dir
	if _, err := os.Stat("../../_assets/stage"); err == nil {
		dl.Dir = "../../_assets"
	} else if _, err := os.Stat("_assets/stage"); err == nil {
		dl.Dir = "_assets"
	}
	t.Cleanup(func() { dl.Dir = oldDir })
	for magic, tgt := range stageArchs {
		if len(magic) != 6 {
			t.Fatalf("magic 长度错误: %q", magic)
		}
		for _, mode := range []string{"tcp", "ws"} {
			if !dl.Has(tgt.kind, mode, tgt.arch) {
				t.Errorf("缺少模板 %s/%s_%s (magic %q)", tgt.kind, mode, tgt.arch, magic)
			}
		}
		// macOS 的 .app 目录不影响；验证文件路径解析存在。
		if _, err := filepath.Abs(dl.Dir); err != nil {
			t.Fatal(err)
		}
	}
}
