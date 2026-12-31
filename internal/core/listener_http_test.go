package core

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"vshell/rebuild/internal/dl"
	"vshell/rebuild/internal/model"
)

func useCoreAssets(t *testing.T) {
	t.Helper()
	old := dl.Dir
	if _, err := os.Stat("../../_assets/stage"); err == nil {
		dl.Dir = "../../_assets"
	} else if _, err := os.Stat("_assets/stage"); err == nil {
		dl.Dir = "_assets"
	}
	t.Cleanup(func() { dl.Dir = old })
}

func doListenerHTTP(t *testing.T, rawReq string, handle func(net.Conn, *bufio.Reader, *model.Listener)) (map[string]string, []byte) {
	t.Helper()
	srv, cli := net.Pipe()
	defer cli.Close()
	ln := &model.Listener{Id: 9, Mode: "tcp", ListenAddr: "0.0.0.0:28090",
		ConnectAddr: "127.0.0.1:28090", Vkey: "VkTestListenerHTTP", EncryptSalt: "SaltTest1234"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer srv.Close()
		_ = srv.SetReadDeadline(time.Now().Add(10 * time.Second))
		br := bufio.NewReader(srv)
		handle(srv, br, ln)
	}()
	_ = cli.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(cli, rawReq); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(cli), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	headers := map[string]string{}
	for k := range resp.Header {
		headers[strings.ToLower(k)] = resp.Header.Get(k)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("handler timeout")
	}
	return headers, body
}

func TestListenerQueryDownloadAndXOR(t *testing.T) {
	useCoreAssets(t)
	req := "GET /?a=l64&h=1.2.3.4&t=tcp&p=28090&encode=true HTTP/1.1\r\nHost: 1.2.3.4:28090\r\n\r\n"
	hdr, body := doListenerHTTP(t, req, handleListenerQuery)
	if hdr["content-type"] != "application/x-download;charset=utf-8" {
		t.Fatalf("content-type=%q", hdr["content-type"])
	}
	if hdr["access-control-allow-origin"] != "*" {
		t.Fatalf("cors=%q", hdr["access-control-allow-origin"])
	}
	if hdr["content-disposition"] != "attachment; filename=linux_amd64" {
		t.Fatalf("disposition=%q", hdr["content-disposition"])
	}
	if hdr["content-length"] != fmt.Sprint(len(body)) {
		t.Fatalf("content-length=%s len=%d", hdr["content-length"], len(body))
	}
	dec := make([]byte, len(body))
	for i, b := range body {
		dec[i] = b ^ 0x99
	}
	cfg, _, err := dl.Read(dec, 0)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server != "1.2.3.4:28090" || cfg.Type != "tcp" || cfg.Vkey != "VkTestListenerHTTP" ||
		cfg.Salt != "SaltTest1234" || cfg.D != 30 || cfg.H != 10 || cfg.L || cfg.E {
		t.Fatalf("cfg=%+v", cfg)
	}
}

func TestListenerQueryStageAndWsPrefix(t *testing.T) {
	useCoreAssets(t)
	req := "GET /?a=w64&h=5.6.7.8&t=ws_&p=443&stage=true HTTP/1.1\r\nHost: x\r\n\r\n"
	_, body := doListenerHTTP(t, req, handleListenerQuery)
	tmpl, err := dl.Load("stage", "ws", "windows_amd64.exe")
	if err != nil {
		t.Fatal(err)
	}
	want := append([]byte(nil), tmpl...)
	if err := dl.PatchAddrPort(want, "5.6.7.8:443"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, want) {
		t.Fatal("stage body mismatch (encode should not apply to stage)")
	}
	// ws 非 stage 的 server 带 ws:// 前缀。
	req = "GET /?a=l64&h=5.6.7.8&t=ws_&p=443&encode=false HTTP/1.1\r\nHost: x\r\n\r\n"
	_, body = doListenerHTTP(t, req, handleListenerQuery)
	cfg, _, err := dl.Read(body, 0)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server != "ws://5.6.7.8:443" || cfg.Type != "ws" {
		t.Fatalf("ws cfg=%+v", cfg)
	}
	// host 超过 32 字节 → 不返回响应。
	srv, cli := net.Pipe()
	go func() {
		defer srv.Close()
		br := bufio.NewReader(srv)
		handleListenerQuery(srv, br, &model.Listener{Id: 9, Mode: "tcp", Vkey: "v", EncryptSalt: "s"})
	}()
	_, _ = io.WriteString(cli, "GET /?a=l64&h="+strings.Repeat("a", 40)+"&t=tcp&p=80 HTTP/1.1\r\nHost: x\r\n\r\n")
	_ = cli.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 16)
	n, err := cli.Read(buf)
	if err == nil && n > 0 {
		t.Fatalf("long host should not respond, got %q", buf[:n])
	}
	_ = cli.Close()
}

func TestListenerScriptBranch(t *testing.T) {
	useCoreAssets(t)
	req := "GET /slt HTTP/1.1\r\nHost: example.com:1234\r\n\r\n"
	hdr, body := doListenerHTTP(t, req, handleListenerScript)
	if hdr["content-disposition"] != "attachment; filename=linux.sh" {
		t.Fatalf("disposition=%q", hdr["content-disposition"])
	}
	s := string(body)
	if !strings.Contains(s, `l64="example.com:1234/?h=example.com&p=1234&t=tcp&a=l64&stage=true"`) {
		t.Fatalf("host/port replace failed:\n%s", s)
	}
	if !strings.Contains(s, "f5bd816ftcp") {
		t.Fatalf("agent name replace failed")
	}
	req = "GET /swk HTTP/1.1\r\nHost: example.com\r\n\r\n"
	_, body = doListenerHTTP(t, req, handleListenerScript)
	s = string(body)
	if !strings.Contains(s, "t=kcp") || !strings.Contains(s, "stage=false&encode=false") ||
		!strings.Contains(s, "http://example.com:80/") || !strings.Contains(s, "f5bd816fkcp") {
		t.Fatalf("kcp script wrong:\n%s", s)
	}
}

func encryptKeyConf(t *testing.T, vkey string, conf stageKeyConf) string {
	t.Helper()
	js, err := json.Marshal(conf)
	if err != nil {
		t.Fatal(err)
	}
	pad := aes.BlockSize - len(js)%aes.BlockSize
	for i := 0; i < pad; i++ {
		js = append(js, byte(pad))
	}
	sum := md5.Sum([]byte(vkey))
	key := []byte(hex.EncodeToString(sum[:]))
	blk, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	ct := make([]byte, len(js))
	cipher.NewCBCEncrypter(blk, key[:aes.BlockSize]).CryptBlocks(ct, js)
	return hex.EncodeToString(ct)
}

func TestListenerKeyDownload(t *testing.T) {
	useCoreAssets(t)
	vkey := "VkTestListenerHTTP"
	key := encryptKeyConf(t, vkey, stageKeyConf{
		Arch: "linux_amd64", Tp: "tcp", Host: "10.0.0.1", Port: "5555",
		Encode: true, XORByte: "AB",
	})
	req := "GET /?key=" + key + " HTTP/1.1\r\nHost: x\r\n\r\n"
	hdr, body := doListenerHTTP(t, req, handleListenerQuery)
	if hdr["content-disposition"] != "attachment; filename=linux_amd64" {
		t.Fatalf("disposition=%q", hdr["content-disposition"])
	}
	if hdr["content-length"] != fmt.Sprint(len(body)) {
		t.Fatalf("content-length header mismatch")
	}
	dec := make([]byte, len(body))
	for i, b := range body {
		dec[i] = b ^ 'A'
	}
	cfg, _, err := dl.Read(dec, 0)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server != "10.0.0.1:5555" || cfg.Type != "tcp" || cfg.Vkey != vkey {
		t.Fatalf("cfg=%+v", cfg)
	}
}
