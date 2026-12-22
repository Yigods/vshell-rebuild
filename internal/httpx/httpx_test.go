package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 官方鉴权契约（实测，见 README 第 12 轮）：
//
//	token 的取法顺序：请求头 token: → 查询串 ?token= → Sec-WebSocket-Protocol → 表单 token=
//	三处都没有   → HTTP 401，Content-Length: 0（空 body）
//	有但无效     → HTTP 200，{"code":401,"result":null}（26 字节，没有 message/type）
func TestTokenOrder(t *testing.T) {
	a := NewAuth([]byte("secret"), "admin", "pw")
	tok, _ := a.Issue("admin")
	mk := func(hdr map[string]string, url string, body, ctype string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, url, strings.NewReader(body))
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		if ctype != "" {
			r.Header.Set("Content-Type", ctype)
		}
		return r
	}
	cases := []struct {
		name string
		req  *http.Request
		want string
	}{
		{"请求头", mk(map[string]string{"token": tok}, "/api/x", "", ""), tok},
		{"查询串", mk(nil, "/api/x?token="+tok, "", ""), tok},
		{"子协议", mk(map[string]string{"Sec-WebSocket-Protocol": tok}, "/api/x", "", ""), tok},
		{"表单", mk(nil, "/api/x", "token="+tok, "application/x-www-form-urlencoded"), tok},
		{"头优先于查询串", mk(map[string]string{"token": "bad"}, "/api/x?token="+tok, "", ""), "bad"},
		{"查询串优先于表单", mk(nil, "/api/x?token="+tok, "token=bad",
			"application/x-www-form-urlencoded"), tok},
		{"前导空格被去掉", mk(map[string]string{"token": " " + tok}, "/api/x", "", ""), tok},
		{"JSON body 里的 token 不算", mk(nil, "/api/x", `{"token":"`+tok+`"}`, "application/json"), ""},
		{"空头 + 空查询串", mk(map[string]string{"token": ""}, "/api/x?token=", "", ""), ""},
	}
	for _, c := range cases {
		if got := Token(c.req); got != c.want {
			t.Errorf("%s: Token()=%q, want %q", c.name, got, c.want)
		}
	}
}

func TestGuardResponses(t *testing.T) {
	a := NewAuth([]byte("secret"), "admin", "pw")
	tok, _ := a.Issue("admin")
	hit := false
	h := a.Guard(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		_, _ = w.Write([]byte(`{"code":0,"message":"ok","result":null,"type":"success"}`))
	})

	// 无 token → 401 空 body
	hit = false
	w := httptest.NewRecorder()
	h(w, httptest.NewRequest(http.MethodPost, "/api/setting/get", nil))
	if w.Code != http.StatusUnauthorized || w.Body.Len() != 0 {
		t.Errorf("无 token: 状态=%d body=%q（官方是 401 + 空 body）", w.Code, w.Body.String())
	}
	if hit {
		t.Error("无 token 时不该进入 handler")
	}

	// 有但无效 → 200 {"code":401,"result":null}
	for name, tok := range map[string]string{
		"无效 token 头": "bad",
		"坏 JWT":      "aaa.bbb.ccc",
		"过期时间不对":     tok + "x",
	} {
		w = httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/setting/get", nil)
		r.Header.Set("token", tok)
		h(w, r)
		if w.Code != http.StatusOK || w.Body.String() != `{"code":401,"result":null}` {
			t.Errorf("%s: 状态=%d body=%q", name, w.Code, w.Body.String())
		}
	}

	// 有效（走查询串） → 进入 handler
	hit = false
	w = httptest.NewRecorder()
	h(w, httptest.NewRequest(http.MethodPost, "/api/setting/get?token="+tok, nil))
	if !hit || w.Code != http.StatusOK {
		t.Errorf("有效 token: 进入 handler=%v 状态=%d", hit, w.Code)
	}
}

// 鉴权不能吃掉请求体：带 header token 的 JSON 请求，handler 里 Body() 必须照常解析
// （Guard 只在 Content-Type 是表单时才读 body，且读的是缓存的同一份字节）。
func TestGuardKeepsJSONBody(t *testing.T) {
	a := NewAuth([]byte("secret"), "admin", "pw")
	tok, _ := a.Issue("admin")
	var q struct {
		Page int `json:"page"`
	}
	ran := false
	h := a.Guard(func(w http.ResponseWriter, r *http.Request) {
		ran = true
		Body(r, &q)
	})
	req := httptest.NewRequest(http.MethodPost, "/api/client/list", strings.NewReader(`{"page":7}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("token", tok)
	h(httptest.NewRecorder(), req)
	if !ran || q.Page != 7 {
		t.Errorf("JSON body 被吞了：ran=%v page=%d", ran, q.Page)
	}
}

// 表单传 token 时 handler 也得能进（body 被表单解析过，但 token 已经取到了）。
func TestGuardAcceptsFormToken(t *testing.T) {
	a := NewAuth([]byte("secret"), "admin", "pw")
	tok, _ := a.Issue("admin")
	ran := false
	h := a.Guard(func(w http.ResponseWriter, r *http.Request) { ran = true })
	req := httptest.NewRequest(http.MethodPost, "/api/client/list",
		strings.NewReader("token="+tok+"&page=2"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h(w, req)
	if !ran {
		t.Errorf("表单 token 没通过鉴权：状态=%d body=%q", w.Code, w.Body.String())
	}
}
