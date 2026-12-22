// Package setting 系统设置模块：钉钉/微信机器人通知参数，读写 conf/setting.conf。
package setting

import (
	"net/http"

	"vshell/rebuild/internal/config"
	"vshell/rebuild/internal/httpx"
)

// Module 系统设置。
type Module struct {
	cfg *config.Config
	au  *httpx.Auth
}

// New 构造模块。
func New(cfg *config.Config, au *httpx.Auth) *Module { return &Module{cfg: cfg, au: au} }

// Register 注册路由（GET /setting/get，POST /setting/edit）。
func (m *Module) Register(mux *http.ServeMux) {
	g := m.au.Guard
	mux.HandleFunc("/api/setting/get", g(m.get))
	mux.HandleFunc("/api/setting/edit", g(m.edit))
}

func (m *Module) get(w http.ResponseWriter, r *http.Request) {
	httpx.OKSorted(w, map[string]any{
		config.DingdingToken:   m.cfg.Get(config.DingdingToken),
		config.DingdingKeyword: m.cfg.Get(config.DingdingKeyword),
		config.WxKey:           m.cfg.Get(config.WxKey),
	})
}

func (m *Module) edit(w http.ResponseWriter, r *http.Request) {
	// 第 123 轮实测：官方只取这三个已知键，值走原始文本口径（`5`→"5"、`true`→"true"、
	// `{"a": 1}`→`{"a": 1}`、`null`→""）；没传的键保持原值，其它键忽略。
	kv := map[string]string{}
	for _, k := range []string{config.DingdingToken, config.DingdingKeyword, config.WxKey} {
		if raw, ok := httpx.RawField(r, k); ok {
			// 第 123 轮实测：转成字符串后是空串（`""` / `null`）等于没传，保持原值；
			// 非空才覆盖（连一个空格 `" "` 也算非空）。
			if v := httpx.RawStr(raw); v != "" {
				kv[k] = v
			}
		}
	}
	if err := m.cfg.SetMany(kv); err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	httpx.OKMsg(w, "modified success")
}
