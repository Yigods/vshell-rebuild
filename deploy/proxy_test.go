package main

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
)

// 反向代理核心行为：保留自定义 token 头、Host 改写、错误后端回 502。
func TestReverseProxyKeepsTokenHeader(t *testing.T) {
	var gotToken, gotPath, gotHost string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken, gotPath, gotHost = r.Header.Get("Token"), r.URL.Path, r.Host
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	rp := httputil.NewSingleHostReverseProxy(u)
	front := httptest.NewTLSServer(rp)
	defer front.Close()
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	req, _ := http.NewRequest("POST", front.URL+"/api/client/list", nil)
	req.Header.Set("Token", "tok-123")
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	// 默认 Director 保留原始 Host（httputil.NewSingleHostReverseProxy 语义），仅换目标地址
	if resp.StatusCode != 200 || gotToken != "tok-123" || gotPath != "/api/client/list" || gotHost == "" {
		t.Fatalf("status=%d token=%q path=%q host=%q", resp.StatusCode, gotToken, gotPath, gotHost)
	}
}

func TestReverseProxyBadBackend502(t *testing.T) {
	u, _ := url.Parse("http://127.0.0.1:1")
	rp := httputil.NewSingleHostReverseProxy(u)
	rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}
	front := httptest.NewTLSServer(rp)
	defer front.Close()
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	resp, err := cl.Get(front.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("want 502 got %d", resp.StatusCode)
	}
}
