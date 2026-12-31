// Package webui 静态前端。
//
// 官方行为（setting.conf 里 web_basic_auth=true 时实测）：
//
//	GET /assets/**        200  直接给文件，不需要认证
//	GET /                 302  Location: /index.html（带 Basic 认证时）
//	GET /                 401  WWW-Authenticate: Basic realm="Authorization Required"（无认证时）
//	GET /index.html       200  text/html
//	GET /logo.png         200  二进制文件
//	其他不存在的路径        404  空 body（前端用 hash 路由，不做 history 回退）
package webui

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Handler 返回静态资源处理器。
//
//	sub   —— 前端文件树（根下就是 index.html / assets/ / logo.png …）
//	auth  —— 是否开启 basic 认证
//	title —— 写进 /app.config.js 的 VITE_GLOB_APP_TITLE（取自 setting.conf 的 web_title）
func Handler(sub fs.FS, auth bool, user, pass, title string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		// /api/* 走 JWT，不参与 basic 认证；未注册的 API 路径交给 notFound
		// （GET 是空 body，POST/PUT/DELETE 是 beego 的 HTML 错误页）
		if strings.HasPrefix(p, "/api/") {
			notFound(w, r)
			return
		}
		// 不存在的路径先 404（**在 basic 认证之前**）：官方实测
		//   GET /setting/index（前端 hash 路由，不是真实文件）→ 404 空 body，
		//   而不是 401 弹窗；GET /logo.png（真实文件）→ 401。
		// 我们原来把认证放在前面，于是任何不存在的路径都回 401，与官方不一致。
		if !strings.HasPrefix(p, "/assets/") && p != "/" && p != "/app.config.js" {
			if _, err := fs.Stat(sub, strings.TrimPrefix(p, "/")); err != nil {
				notFound(w, r)
				return
			}
		}
		// /assets 不参与认证（原程序如此：静态 chunk 可匿名取）
		if !strings.HasPrefix(p, "/assets/") && auth && !checkBasic(r, user, pass) {
			// 官方这一支**不是** http.Error：它只设 WWW-Authenticate，然后自己
			// WriteHeader(401) + 写 "401 Unauthorized\n"。差别在线上能看到：
			// http.Error 会多带 `X-Content-Type-Options: nosniff`，而且会把
			// Content-Type 提前（Go 的头部顺序变了）。第 106 轮对拍发现。
			w.Header().Set("WWW-Authenticate", `Basic realm="Authorization Required"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("401 Unauthorized\n"))
			return
		}
		if p == "/" {
			http.Redirect(w, r, "/index.html", http.StatusFound)
			return
		}
		// /app.config.js 不是文件，是**按 web_title 现场拼出来**的（官方如此：
		// 改 web_title 后这个 js 跟着变，Last-Modified 也永远是当前时间）。
		if p == "/app.config.js" {
			serveAppConfig(w, title)
			return
		}
		// 只有真实存在的文件才返回，否则交给 notFound
		name := strings.TrimPrefix(p, "/")
		data, err := fs.ReadFile(sub, name)
		if err != nil {
			notFound(w, r)
			return
		}
		setMIME(w, p)
		// 官方的静态响应头：`Cache-Control: max-age=2592000` + `Last-Modified: 当前时间`，
		// 且**没有** Accept-Ranges（Go 的 http.FileServer 会加，所以这里自己写 body）。
		// http.FileServer 还会把 /index.html 301 到 "./"（浏览器跟着就死循环），也必须绕开。
		// 参考项目修正：HTML/JS 不能强缓存，否则更新服务端 UI 后浏览器仍执行旧
		// index.html / 旧 chunk（曾导致文件管理页一直显示旧逻辑）。静态图片等资源
		// 继续沿用官方的 max-age=2592000。
		cc := "max-age=2592000"
		if strings.HasSuffix(p, ".html") || strings.HasSuffix(p, ".js") {
			cc = "no-cache, no-store, must-revalidate"
		}
		w.Header().Set("Cache-Control", cc)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	})
}

// serveAppConfig 现场生成 /app.config.js（原程序的前端运行时配置）。
func serveAppConfig(w http.ResponseWriter, title string) {
	body := `window.__PRODUCTION____APP__CONF__={"VITE_GLOB_APP_TITLE":` + jsonString(title) +
		`,"VITE_GLOB_API_URL":"/api","VITE_GLOB_UPLOAD_URL":"/api/file/upload",` +
		`"VITE_GLOB_API_URL_PREFIX":""};` +
		`Object.freeze(window.__PRODUCTION____APP__CONF__);` +
		`Object.defineProperty(window,"__PRODUCTION____APP__CONF__",` +
		`{configurable:false,writable:false,});`
	w.Header().Set("Content-Type", "application/javascript")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = io.WriteString(w, body)
}

// jsonString 按 JSON 规则转义（引号、反斜杠、控制字符；中文原样输出）。
func jsonString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(b)
}

// setMIME 把扩展名对应的 Content-Type 固定成原程序的取值
// （Go 默认表把 .js 给成 text/javascript，原程序是 application/javascript）。
func setMIME(w http.ResponseWriter, p string) {
	switch {
	case strings.HasSuffix(p, ".js"), strings.HasSuffix(p, ".mjs"):
		w.Header().Set("Content-Type", "application/javascript")
	case strings.HasSuffix(p, ".css"):
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	case strings.HasSuffix(p, ".html"):
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	case strings.HasSuffix(p, ".png"):
		w.Header().Set("Content-Type", "image/png")
	case strings.HasSuffix(p, ".ico"):
		w.Header().Set("Content-Type", "image/x-icon")
	case strings.HasSuffix(p, ".svg"):
		w.Header().Set("Content-Type", "image/svg+xml")
	case strings.HasSuffix(p, ".woff"):
		w.Header().Set("Content-Type", "font/woff")
	case strings.HasSuffix(p, ".woff2"):
		w.Header().Set("Content-Type", "font/woff2")
	case strings.HasSuffix(p, ".ttf"):
		w.Header().Set("Content-Type", "font/ttf")
	}
}

func checkBasic(r *http.Request, user, pass string) bool {
	u, p, ok := r.BasicAuth()
	if !ok {
		return false
	}
	okUser := subtle.ConstantTimeCompare([]byte(u), []byte(user)) == 1
	okPass := subtle.ConstantTimeCompare([]byte(p), []byte(pass)) == 1
	return okUser && okPass
}
