package core

import (
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// 通知正文模板：**逐字节**照官方抓包（包括缩进、全角冒号、正文里的裸换行、
// 企业微信里 ["@all"], 后面那个多余的逗号）。不要顺手“修”成合法 JSON——
// 官方就是这么拼的（fmt.Sprintf 直接塞字符串，不做转义）。
const (
	ddBodyTmpl = "{\n\t\t\"at\": {\"isAtAll\": true},\n\t\t\"msgtype\": \"text\",\n\t\t\"text\": {\"content\":\"%s：\nIP: %s\nLocation：%s\n\"}\n\t}"
	wxBodyTmpl = "{\n\t\t\"msgtype\": \"text\",\n\t\t\"text\": {\"content\":\"\nIP: %s\nLocation：%s\n\",\"mentioned_list\":[\"@all\"],}\n\t}"
)

// notifyClient 与 geoClient 同配置（5s 超时、不复用连接）；请求头与官方一致：
// User-Agent: Go-http-client/1.1、Content-Type: application/json、Connection: close。
var notifyClient = &http.Client{
	Timeout: 5 * time.Second,
	Transport: &http.Transport{
		DisableKeepAlives: true,
		// 官方通知客户端不校验 TLS 证书（本地自签证书抓包时官方仍能发出去，
		// 重建版默认校验会直接握手失败）；对齐官方行为。
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	},
}

func postJSON(rawurl, body string) {
	req, err := http.NewRequest("POST", rawurl, strings.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := notifyClient.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

// SetConfigGetter 注入配置读取函数（读 setting.conf 的内存视图，改完立即生效）。
func (s *Server) SetConfigGetter(fn func(key string) string) {
	s.mu.Lock()
	s.cfgGet = fn
	s.mu.Unlock()
}

func (s *Server) configValue(key string) string {
	s.mu.Lock()
	fn := s.cfgGet
	s.mu.Unlock()
	if fn == nil {
		return ""
	}
	return fn(key)
}

// notifyOnline 上线通知：先自己查一次归属地（与握手那次是两笔请求，官方实测
// 每个新客户端会多打一次），再按配置依次发钉钉/企业微信。
//
// 触发条件（实测官方）：conf 登记置 pending（按客户端 Id），该客户端下一条
// main 连接挂上时消费一次。conf 后先来 chan 不会消费，重复 main 也不再发。
// 钉钉要求 access_token + key_word 都非空；企业微信只要求 key 非空；两者都配
// 时先钉钉后企业微信、串行发送。
func (s *Server) notifyOnline(id int, ip string) {
	loc := GeoLookup(ip)
	token := s.configValue("dingding_access_token")
	keyword := s.configValue("dingding_key_word")
	wxKey := s.configValue("wx_key")
	if token != "" && keyword != "" {
		postJSON("https://oapi.dingtalk.com/robot/send?access_token="+token,
			fmt.Sprintf(ddBodyTmpl, keyword, ip, loc))
	}
	if wxKey != "" {
		postJSON("https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key="+wxKey,
			fmt.Sprintf(wxBodyTmpl, ip, loc))
	}
}

// maybeNotify 在上线（main 连接挂上）时检查 pending 并异步发通知。
func (s *Server) maybeNotify(sess *session, id int) {
	if id == 0 {
		return
	}
	s.mu.Lock()
	if !s.pending[id] {
		s.mu.Unlock()
		return
	}
	delete(s.pending, id)
	ip := sess.remoteIP
	s.mu.Unlock()
	go s.notifyOnline(id, ip)
}
