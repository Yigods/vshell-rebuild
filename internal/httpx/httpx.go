// Package httpx 提供与原程序一致的响应信封、token 鉴权和请求参数解析。
//
// 线上实测约定：
//   - 永远返回 HTTP 200，业务错误放在 code=-1 的 JSON 里
//   - 成功：{"code":0,"message":"ok|add success|modified success…","result":…,"type":"success"}
//   - 失败：{"code":-1,"message":"…","result":null,"type":"error"}
//   - 鉴权走请求头 token:，缺失/过期都回 "token error"
package httpx

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Envelope 统一响应体。
type Envelope struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Result  any    `json:"result"`
	Type    string `json:"type"`
}

// Write 输出 JSON 信封。原程序响应体不带结尾换行，这里用 Marshal 保持一致。
func Write(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"code":-1,"message":"`+err.Error()+`","result":null,"type":"error"}`, http.StatusOK)
		return
	}
	// 第 106 轮：官方**显式**写 Content-Length（Go 会把 handler 设的头按字典序排，
	// 于是线上是 `Content-Length` → `Content-Type` → `Date`）。我们原来靠 Go 自动补
	// Content-Length，线上顺序变成 `Content-Type` → `Date` → `Content-Length`。
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	_, _ = w.Write(b)
}

// OK 带 result 的成功响应。
func OK(w http.ResponseWriter, result any) {
	Write(w, Envelope{Code: 0, Message: "ok", Result: result, Type: "success"})
}

// OKSorted 用于原程序里"结果是 map"的接口（键按字典序输出）。
// 我们自己的结构体字段顺序与官方结构体一致，所以结构体接口直接用 OK。
func OKSorted(w http.ResponseWriter, result any) {
	Write(w, Envelope{Code: 0, Message: "ok", Result: sortKeys(result), Type: "success"})
}

// sortKeys 把结果转成"键按字典序"的形态。
//
// 原程序所有列表/详情接口的 JSON 键都是字典序（map 序列化的特征），例如 listener
// 是 ConnectAddr, DNSDomain, …, WsConnectAddr；我们自己的 model 结构体是按字面量
// 顺序排的，所以统一做一次 结构体 → map 的转换，保证与官方响应逐字节一致。
// 数字用 json.Number 保留原样（避免 float64 丢精度）。
func sortKeys(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return v
	}
	return out
}

// okEnvelope 是"只有文案"的成功响应结构：官方不带 result 字段。
type okEnvelope struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Type    string `json:"type"`
}

// OKMsg 只有文案的成功响应（增删改）。
func OKMsg(w http.ResponseWriter, msg string) {
	Write(w, okEnvelope{Code: 0, Message: msg, Type: "success"})
}

// Fail 业务错误。
func Fail(w http.ResponseWriter, msg string) {
	Write(w, Envelope{Code: -1, Message: msg, Type: "error"})
}

// Auth 负责签发/校验 token。
type Auth struct {
	Secret []byte
	TTL    time.Duration
	User   string
	Pass   string
}

// NewAuth 构造鉴权器。
func NewAuth(secret []byte, user, pass string) *Auth {
	return &Auth{Secret: secret, TTL: 12 * time.Hour, User: user, Pass: pass}
}

// JWT 相关常量：原程序的 token 是标准 HS256 JWT，
// claims 固定为 {token_type:"jwt", user_id, role_id, username, exp, iat}。
const (
	jwtHeader = `{"alg":"HS256","typ":"JWT"}`
	userID    = "1" // 原程序只有 admin 一个账号，user_id / role_id 都是 1
	roleID    = "1"
)

// issueAt 签发一个 iat 时刻的 token（exp = iat + TTL）。
func (a *Auth) issueAt(user string, iat int64) string {
	exp := iat + int64(a.TTL.Seconds())
	claims := fmt.Sprintf(`{"token_type":"jwt","user_id":"%s","role_id":"%s","username":"%s","exp":%d,"iat":%d}`,
		userID, roleID, user, exp, iat)
	h := base64.RawURLEncoding.EncodeToString([]byte(jwtHeader))
	c := base64.RawURLEncoding.EncodeToString([]byte(claims))
	m := hmac.New(sha256.New, a.Secret)
	m.Write([]byte(h + "." + c))
	return h + "." + c + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// Issue 登录成功后签发 token，同时返回过期时间戳（秒）。
func (a *Auth) Issue(user string) (string, int64) {
	now := time.Now()
	return a.issueAt(user, now.Unix()), now.Add(a.TTL).Unix()
}

// claims 只取校验需要的字段。
type claims struct {
	TokenType string `json:"token_type"`
	Username  string `json:"username"`
	Exp       int64  `json:"exp"`
	Iat       int64  `json:"iat"`
}

// Valid 校验 token：签名（HS256）+ 过期时间。
func (a *Auth) Valid(tok string) bool {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return false
	}
	m := hmac.New(sha256.New, a.Secret)
	m.Write([]byte(parts[0] + "." + parts[1]))
	want := base64.RawURLEncoding.EncodeToString(m.Sum(nil))
	if !hmac.Equal([]byte(parts[2]), []byte(want)) {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var c claims
	if err := json.Unmarshal(raw, &c); err != nil {
		return false
	}
	return c.Username != "" && time.Now().Unix() <= c.Exp
}

// unauth 是"token 无效"的响应体：官方只有 code + result 两个字段（26 字节）。
type unauth struct {
	Code   int `json:"code"`
	Result any `json:"result"`
}

// Token 取出请求里的 token，顺序与官方一致：请求头 → 查询串 → 表单。
//
// 前端好几处把 token 拼在 URL 上（文件下载链接、/terminal/ws、/screen/ws），
// 所以查询串这一路是必须的；表单那一路只有 Content-Type 是
// application/x-www-form-urlencoded 时才解析（multipart 留给 upload 自己读，
// 这里不去碰 r.Body，避免把上传流吃掉）。
func Token(r *http.Request) string {
	if t := strings.TrimSpace(r.Header.Get("token")); t != "" {
		return t
	}
	if t := strings.TrimSpace(r.URL.Query().Get("token")); t != "" {
		return t
	}
	// WebSocket：浏览器除了 query 还能用子协议传（官方三种都认）
	if t := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Protocol")); t != "" {
		return t
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		if v, err := url.ParseQuery(string(bodyBytes(r))); err == nil {
			if t := strings.TrimSpace(v.Get("token")); t != "" {
				return t
			}
		}
	}
	return ""
}

// Check 校验 token；失败时按官方形态写好响应并返回 false。
//
// 所有需要鉴权的入口（普通 HTTP 的 Guard、终端/屏幕 WebSocket 的 serveWS）
// 都必须走这里，否则会出现"普通接口 401 空 body、ws 接口 code -1 token error"
// 这种不一致（第 12 轮实测官方两边是同一套形态）。
func (a *Auth) Check(w http.ResponseWriter, r *http.Request) bool {
	tok := Token(r)
	if tok == "" {
		w.WriteHeader(http.StatusUnauthorized) // 401，Content-Length: 0
		return false
	}
	if !a.Valid(tok) {
		Write(w, unauth{Code: 401}) // {"code":401,"result":null}
		return false
	}
	return true
}

// Guard 包装需要鉴权的处理函数。
//
// 官方两种失败形态（实测）：
//
//	三处都没有 token  → HTTP 401，Content-Length: 0（空 body）
//	有 token 但无效    → HTTP 200，{"code":401,"result":null}（没有 message/type）
func (a *Auth) Guard(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		defer bodyCache.Delete(r)
		if !a.Check(w, r) {
			return
		}
		h(w, r)
	}
}

// bodyCache 按请求缓存请求体：一个 handler 里常常要读好几次（先取 id 再取
// path/name），直接从 r.Body 读第二次就是空的了。
var bodyCache sync.Map // *http.Request -> []byte

func bodyBytes(r *http.Request) []byte {
	if v, ok := bodyCache.Load(r); ok {
		return v.([]byte)
	}
	var b []byte
	if r.Body != nil {
		b, _ = io.ReadAll(io.LimitReader(r.Body, 8<<20))
	}
	bodyCache.Store(r, b)
	return b
}

// OKUrl 是带 url 的成功响应（/file/upload 用；官方这条**没有** type 字段）。
func OKUrl(w http.ResponseWriter, url string) {
	Write(w, struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Url     string `json:"url"`
	}{0, "success", url})
}

// Body 解析 JSON 请求体（原程序只认 body 里的 Go 字段名，大小写敏感）。
func Body(r *http.Request, dst any) {
	_ = json.Unmarshal(bodyBytes(r), dst)
}

// StrOf 把**已反序列化**的任意 JSON 值转字符串（口径同官方 gjson 的 .String()）：
//   - string 原样（不加引号）
//   - null → ""
//   - 其它（数字/布尔/数组/对象）→ JSON 文本
//
// 注意：官方是对**原始请求文本**取值，所以数组/对象里的空白会原样保留
// （第 119 轮实测：`{"target":[ 1 , 2 ]}` 落盘的文件名就是 `[ 1 , 2 ]`）。
// 需要这个精度时用 BodyStr / RawStr，而不是先反序列化再 StrOf。
func StrOf(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	if b, err := json.Marshal(v); err == nil {
		return string(b)
	}
	return fmt.Sprint(v)
}

// RawStr 把一段**原始 JSON 文本**按官方 gjson 口径转成字符串：
//   - 字符串字面量 → 反转义后的内容
//   - null → ""
//   - 其它（数字/布尔/数组/对象）→ 原样文本（保留内部空白）
func RawStr(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	if s[0] == '"' {
		var out string
		if json.Unmarshal([]byte(s), &out) == nil {
			return out
		}
	}
	return s
}

// RawField 返回 body 顶层键 name 的值在原始 JSON 文本里的片段（大小写敏感，重复键取最后一个）。
func RawField(r *http.Request, name string) ([]byte, bool) {
	b := bodyBytes(r)
	dec := json.NewDecoder(bytes.NewReader(b))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, false
	}
	var out []byte
	found := false
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			break
		}
		key, _ := kt.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			break
		}
		if key == name {
			out = append(out[:0], raw...)
			found = true
		}
	}
	if !found {
		return nil, false
	}
	return out, true
}

// BodyStr 按官方口径取 body 顶层键的字符串值（原始 JSON 文本口径，见 RawStr）。
func BodyStr(r *http.Request, name string) string {
	raw, ok := RawField(r, name)
	if !ok {
		return ""
	}
	return RawStr(raw)
}

// BodyString 取 JSON body 里的字符串字段（查询串优先），列表接口的 search/sort 用它。
func BodyString(r *http.Request, name string) string {
	if v := r.URL.Query().Get(name); v != "" {
		return v
	}
	return BodyStr(r, name)
}

// BodyIntStrict 取 body 顶层 name 字段并转成 int，口径按官方 tunnel/start|stop|del
// 那类控制器（第 119 轮实测）：数字（浮点截断）/数字字符串/bool(true→1) 认，
// 数组/对象/null 当 0（不认）。相当于官方 gjson 的 `.Int()`。
func BodyIntStrict(r *http.Request, name string) int {
	raw, ok := RawField(r, name)
	if !ok {
		return 0
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return 0
	}
	switch t := v.(type) {
	case float64:
		return int(t)
	case string:
		n, _ := strconv.Atoi(t)
		return n
	case bool:
		if t {
			return 1
		}
	}
	return 0
}

// BodyBool 按官方 gjson 的 Bool() 口径取布尔值（第 121 轮实测 /api/client/add 的 ebpf）：
// true / "true" / 1 / "1" 为真，其余为假。
func BodyBool(r *http.Request, name string) bool {
	raw, ok := RawField(r, name)
	if !ok {
		return false
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	switch t := v.(type) {
	case bool:
		return t
	case float64:
		return t != 0
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "true", "t", "1":
			return true
		}
	}
	return false
}

// BodyIDs 取 body 顶层 name 字段为「一个或多个 id」（官方 /api/client/dellist 的口径，
// 第 119 轮实测）：number/数字字符串 → 一个；数组 → 逐个元素（元素是 number 或
// 数字字符串才认，bool 忽略）；其它类型 → 空。
func BodyIDs(r *http.Request, name string) []int {
	raw, ok := RawField(r, name)
	if !ok {
		return nil
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	one := func(x any) (int, bool) {
		switch t := x.(type) {
		case float64:
			return int(t), true
		case string:
			n, err := strconv.Atoi(t)
			if err == nil {
				return n, true
			}
		case bool:
			if t {
				return 1, true
			}
			return 0, true
		}
		return 0, false
	}
	if arr, isArr := v.([]any); isArr {
		var out []int
		for _, e := range arr {
			if n, ok := one(e); ok {
				out = append(out, n)
			}
		}
		return out
	}
	if n, ok := one(v); ok {
		return []int{n}
	}
	return nil
}

// Paging 解析分页参数，默认 1/10，上限 100（与线上一致）。
// BodyID 从 JSON body 里取整数字段（官方口径：number / 字符串数字 / bool(true→1)，
// 其它一律 0）。键名大小写敏感，调用方自己给准确的键。
func BodyID(r *http.Request, name string) int {
	var m map[string]any
	Body(r, &m)
	switch v := m[name].(type) {
	case float64:
		return int(v)
	case string:
		n, _ := strconv.Atoi(v)
		return n
	case bool:
		if v {
			return 1
		}
	}
	return 0
}

func Paging(r *http.Request) (page, size int) {
	// 第 122 轮实测（listener/list 115 条、跨页测的）：
	//   - 键是精确的 `page`/`pageSize`，值走 Int 口径（`{"page":"2","pageSize":"10"}` 认）；
	//   - page<=0 当第 1 页；pageSize 缺失/0/负数 都当 0（→ 空列表，total 仍是全量）；
	//   - **没有上限**：pageSize=100000 会把 115 条全回出来（之前钳到 100 是错的）。
	page = BodyID(r, "page")
	size = BodyID(r, "pageSize")
	if page <= 0 {
		page = 1
	}
	if size < 0 {
		size = 0
	}
	return
}

// Ids 支持 id 单值或 ids 数组（del/dellist/start/stop 都用它）。
func Ids(r *http.Request) []int {
	var q struct {
		Id  int   `json:"id"`
		Ids []int `json:"ids"`
	}
	Body(r, &q)
	if len(q.Ids) > 0 {
		return q.Ids
	}
	if q.Id > 0 {
		return []int{q.Id}
	}
	return nil
}

// RandKey 生成 n 位随机字母数字串（客户端 VerifyKey 用，官方是 16 位大小写+数字）。
func RandKey(n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	out := make([]byte, n)
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		// 退化路径：用纳秒时间做种子，注意用 uint64 避免负数下标
		seed := uint64(time.Now().UnixNano())
		for i := range buf {
			seed = seed*6364136223846793005 + 1442695040888963407
			buf[i] = byte(seed >> 33)
		}
	}
	for i := range out {
		out[i] = alphabet[int(buf[i])%len(alphabet)]
	}
	return string(out)
}
