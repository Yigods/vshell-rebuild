// Package remote 收纳“需要 core 加密通道才能完成”的接口。
//
// core 帧协议（[u32 len][payload] 之后的加密）尚未还原，因此这些接口先按原程序
// 在客户端离线时的真实文案返回，保证前端交互、错误提示与原来一致；
// 协议补齐后只需替换这里的实现，路由与前端无需改动。
package remote

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"vshell/rebuild/internal/core"
	"vshell/rebuild/internal/httpx"
)

// ErrOffline 与线上一致：客户端不在线时统一回这个文案。
const ErrOffline = "connection error"

// Module 远端操作。
type Module struct {
	au  *httpx.Auth
	run *core.Manager

	// dlRoot 是 /file/downloadtoserver 落盘的位置（原程序是 <工作目录>/download）。
	dlRoot string
	// installCheck 复刻原程序的 Config.Name 校验（测试里可以关掉）。
	installCheck bool
}

// New 构造模块。
func New(au *httpx.Auth, run *core.Manager) *Module {
	// 原程序用 `os.Getwd()` + "download" + id 拼**绝对路径**（错误信息里能直接看到
	// `stat /abs/download/1/x: no such file or directory`），这里照抄。
	root := "download"
	if wd, err := os.Getwd(); err == nil {
		root = filepath.Join(wd, "download")
	}
	return &Module{au: au, run: run, dlRoot: root, installCheck: true}
}

// Register 注册全部依赖通道的接口。
func (m *Module) Register(mux *http.ServeMux) {
	g := m.au.Guard
	mux.HandleFunc("/api/file/ls", g(m.ls))
	mux.HandleFunc("/api/file/getdisk", g(m.getdisk))
	mux.HandleFunc("/api/file/cat", g(m.cat))
	mux.HandleFunc("/api/file/rm", g(m.rm))
	mux.HandleFunc("/api/file/rmlist", g(m.rmlist))
	mux.HandleFunc("/api/file/mv", g(m.mv))
	mux.HandleFunc("/api/file/mkdir", g(m.mkdir))
	mux.HandleFunc("/api/file/touch", g(m.touch))
	mux.HandleFunc("/api/file/modifytime", g(m.modifytime))
	mux.HandleFunc("/api/file/wget", g(m.wget))
	mux.HandleFunc("/api/file/edit", g(m.edit))
	mux.HandleFunc("/api/install/install", g(m.install))
	mux.HandleFunc("/api/install/remove", g(m.remove))
	mux.HandleFunc("/api/screenshot/get", g(m.screenshot))
	mux.HandleFunc("/api/file/downloadtoserver", g(m.downloadToServer))
	mux.HandleFunc("/api/file/downloadtobrowser", g(m.downloadToBrowserRedirect))
	mux.HandleFunc("/api/file/downloadtobrowser/", g(m.downloadToBrowser))
	mux.HandleFunc("/api/file/getdownloadper", g(m.getDownloadPer))
	// OSS 上传依赖云端配置，先按离线文案占位。
	mux.HandleFunc("/api/file/downloadtooss", g(m.downloadToOSS))
	mux.HandleFunc("/api/file/upload", g(m.uploadFile))
	mux.HandleFunc("/api/terminal/shell", g(m.terminalShell))
	// websocket 接口自己校验 token（浏览器带不了自定义头，token 在 query 里）
	mux.HandleFunc("/api/terminal/ws", m.terminalWs)
	mux.HandleFunc("/api/screen/ws", m.screenWs)
}

// upload 原程序在非 multipart 请求时回一句固定文案。
func (m *Module) upload(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		httpx.Fail(w, "request Content-Type isn't multipart/form-data")
		return
	}
	httpx.Fail(w, ErrOffline)
}

// shell 终端接口的离线文案是 "client is close"。
func (m *Module) shell(w http.ResponseWriter, r *http.Request) {
	httpx.Fail(w, "client is close")
}

func (m *Module) offline(w http.ResponseWriter, r *http.Request) {
	httpx.Fail(w, ErrOffline)
}
