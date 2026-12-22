// Package user 登录/账号模块。
//
// 线上登录：POST /api/login {"username","password"} → result 里给 token + 过期时间 +
// 角色，后续请求靠请求头 token:。
package user

import (
	"net/http"

	"vshell/rebuild/internal/httpx"
)

// Module 登录。
type Module struct {
	au *httpx.Auth
}

// New 构造模块。
func New(au *httpx.Auth) *Module { return &Module{au: au} }

// Register 注册路由（login/logout 不需要鉴权，getUserInfo 需要）。
func (m *Module) Register(mux *http.ServeMux) {
	mux.HandleFunc("/api/login", m.login)
	mux.HandleFunc("/api/logout", m.logout)
	mux.HandleFunc("/api/getUserInfo", m.au.Guard(m.info))
}

func (m *Module) login(w http.ResponseWriter, r *http.Request) {
	// 第 121 轮实测：精确键 `username`/`password`（`Username`/`Password` 不认 →
	// "Incorrect account or password！"），值为原始文本口径。
	in := struct{ Username, Password string }{
		Username: httpx.BodyStr(r, "username"),
		Password: httpx.BodyStr(r, "password"),
	}
	if in.Username != m.au.User || in.Password != m.au.Pass {
		httpx.Fail(w, "Incorrect account or password！")
		return
	}
	tok, _ := m.au.Issue(in.Username)
	// 官方 result 是 map（键按字典序）：desc, realName, roles, token, userId, username
	httpx.OKSorted(w, map[string]any{
		"token":    tok,
		"realName": in.Username,
		"desc":     "manager",
		"userId":   "1",
		"username": in.Username,
		"roles": []map[string]string{
			{"roleName": "Super Admin", "value": "super"},
		},
	})
}

// info 对应 /getUserInfo，字段与官方一致（map → 字典序）。
func (m *Module) info(w http.ResponseWriter, r *http.Request) {
	httpx.OKSorted(w, map[string]any{
		"avatar":   "",
		"desc":     "manager",
		"homePath": "/dashboard/index",
		"realName": m.au.User,
		"roles": []map[string]string{
			{"roleName": "Super Admin", "value": "super"},
		},
		"token":    "",
		"userId":   "1",
		"username": m.au.User,
	})
}

func (m *Module) logout(w http.ResponseWriter, r *http.Request) {
	httpx.OKMsg(w, "ok")
}
