package remote

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// 官方抓包里的请求信封原文（/file/ls，Type=B）。我们造出来的必须逐字节一致。
const wantLsJSON = `{"ConnType":"v","Host":"v","LocalProxy":false,"RemoteAddr":"v",` +
	`"Req":{"Pass":"v","Type":"B","File":null,"Z1":"/tmp","Z2":"","Z3":"","Z4":"","Z5":""},` +
	`"Option":{"Timeout":5000000000}}`

const wantDiskJSON = `{"ConnType":"v","Host":"v","LocalProxy":false,"RemoteAddr":"v",` +
	`"Req":{"Pass":"v","Type":"A","File":null,"Z1":"","Z2":"","Z3":"","Z4":"","Z5":""},` +
	`"Option":{"Timeout":5000000000}}`

func TestEnvelopeMatchesCapture(t *testing.T) {
	if got := string(envelope("B", "/tmp")); got != wantLsJSON {
		t.Fatalf("ls 信封不一致\n got=%s\nwant=%s", got, wantLsJSON)
	}
	if got := string(envelope("A", "")); got != wantDiskJSON {
		t.Fatalf("getdisk 信封不一致\n got=%s\nwant=%s", got, wantDiskJSON)
	}
}

// OSS 请求：Z1~Z4 是四个 OSS 参数、Z5 是对象路径。
//
// 依据是 `FileController.DownloadToOSS` 的反汇编：Pass="v"、Type="OSS" 之后依次填
// 5 个值（4 个读完参数直接塞进去 + 1 个 join(path,"/",target)）。字段顺序
// Pass/Type/File/Z1..Z5 决定了它们落在 Z1..Z5。
// Z5 = path + "/" + target（纯拼接），空 path 时才等价于 "/target"。
func TestOSSObjectPath(t *testing.T) {
	cases := []struct{ path, target, want string }{
		{"/tmp/dir", "a.txt", "/tmp/dir/a.txt"},
		{"", "a.txt", "/a.txt"},
		{"/tmp/dir/", "a.txt", "/tmp/dir//a.txt"}, // 不合并斜杠（官方 concatstring3）
		{"/", "a.txt", "//a.txt"},
	}
	for _, c := range cases {
		if got := ossObjectPath(c.path, c.target); got != c.want {
			t.Errorf("ossObjectPath(%q,%q)=%q, want %q", c.path, c.target, got, c.want)
		}
	}
}

func TestOSSEnvelopeSlots(t *testing.T) {
	var f fileReq
	f.ConnType, f.Host, f.RemoteAddr = "v", "v", "v"
	f.Req.Pass, f.Req.Type = "v", "OSS"
	f.Req.Z1, f.Req.Z2, f.Req.Z3, f.Req.Z4, f.Req.Z5 = "ep:9000", "AKID", "SKEY", "bktest", "/a.txt"
	f.Option.Timeout = 5e9
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"ConnType":"v","Host":"v","LocalProxy":false,"RemoteAddr":"v",` +
		`"Req":{"Pass":"v","Type":"OSS","File":null,"Z1":"ep:9000","Z2":"AKID",` +
		`"Z3":"SKEY","Z4":"bktest","Z5":"/a.txt"},"Option":{"Timeout":5000000000}}`
	if string(b) != want {
		t.Fatalf("OSS 信封不一致\n got=%s\nwant=%s", b, want)
	}
}

func TestJoinPathRoot(t *testing.T) {
	cases := []struct{ path, name, want string }{
		{"/tmp/dir", "a.txt", "/tmp/dir/a.txt"},
		{"", "a.txt", "/a.txt"},
		{"/", "a.txt", "/a.txt"}, // Windows 客户端不接受 "//a.txt"（根路径归一）
		{"/tmp/dir/", "a.txt", "/tmp/dir//a.txt"},
		{`C:\`, "a.txt", `C:\/a.txt`},
	}
	for _, c := range cases {
		if got := joinPath(c.path, c.name); got != c.want {
			t.Errorf("joinPath(%q,%q)=%q, want %q", c.path, c.name, got, c.want)
		}
	}
}

func TestParseDiskList(t *testing.T) {
	win := []byte("C:\\Users\\27814\\vswin\tC:D:E:F:\twindows_amd64 Yigod\tYIGOD\\27814")
	got := parseDiskList(win)
	want := []string{`C:\`, `D:\`, `E:\`, `F:\`}
	if len(got) != len(want) {
		t.Fatalf("windows disks len=%d got=%+v", len(got), got)
	}
	for i, w := range want {
		if got[i].Name != w || !got[i].IsDir {
			t.Errorf("disk[%d]=%+v want name %q isDir", i, got[i], w)
		}
	}
	lin := []byte("/go\t/\tlinux_amd64 host\troot")
	got = parseDiskList(lin)
	if len(got) != 1 || got[0].Name != "/" {
		t.Fatalf("linux disks=%+v", got)
	}
	// 非标准/fakeclient 响应回退 `/`
	for _, body := range []string{"", "1", "ERROR://x", "a\tb\tc"} {
		got = parseDiskList([]byte(body))
		if len(got) != 1 || got[0].Name != "/" {
			t.Errorf("fallback %q => %+v", body, got)
		}
	}
}

func TestSaveScreenshotPNG(t *testing.T) {
	dir := t.TempDir()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(old) }()
	data := []byte{0xff, 0xd8, 0xff, 0xd9, 0x01, 0x02}
	saveScreenshotPNG(3, base64.StdEncoding.EncodeToString(data))
	files, _ := filepath.Glob(filepath.Join(dir, "screenshot", "3", "*.png"))
	if len(files) != 1 {
		t.Fatalf("screenshots saved=%v", files)
	}
	got, err := os.ReadFile(files[0])
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("saved png mismatch: %x err=%v", got, err)
	}
	// 非法 base64 应静默忽略，不新增文件。
	saveScreenshotPNG(3, "!!!not-base64!!!")
	files2, _ := filepath.Glob(filepath.Join(dir, "screenshot", "3", "*.png"))
	if len(files2) != 1 {
		t.Fatalf("invalid base64 created file: %v", files2)
	}
}
