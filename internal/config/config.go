// Package config 读写 conf/setting.conf（与原程序同一套键名）。
//
// 原程序配置文件是 ini 风格 key=value（无 section），注释以 # 开头。
// 这里保留原始行，只替换值，因此注释与顺序不会丢，"/setting/edit" 保存后
// 文件依然人可读。
package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// Config 是 setting.conf 的视图。
type Config struct {
	mu   sync.RWMutex
	path string
	raw  []string          // 原始行（含注释、空行）
	kv   map[string]string // 键 → 值
}

// 常用键名（其余键用 Get/Set 取写）。
const (
	License         = "license"
	MasterType      = "master_type"
	WebTitle        = "web_title"
	WebPort         = "web_port"
	WebIP           = "web_ip"
	WebBasicAuth    = "web_basic_auth"
	WebJWTSecret    = "web_jwt_secret"
	WebUsername     = "web_username"
	WebPassword     = "web_password"
	WebOpenSSL      = "web_open_ssl"
	WebCertFile     = "web_cert_file"
	WebKeyFile      = "web_key_file"
	PprofIP         = "pprof_ip"
	PprofPort       = "pprof_port"
	LogLevel        = "log_level"
	LogPath         = "log_path"
	DingdingToken   = "dingding_access_token"
	DingdingKeyword = "dingding_key_word"
	WxKey           = "wx_key"
)

// Defaults 与原程序发行包 conf/setting.conf 的默认值一致。
func Defaults(path string) *Config {
	c := &Config{path: path, kv: map[string]string{}}
	for _, line := range strings.Split(defaultText, "\n") {
		c.raw = append(c.raw, line)
		if k, v, ok := splitKV(line); ok {
			c.kv[k] = v
		}
	}
	return c
}

// Load 读取配置文件；文件不存在时返回默认配置并把它落盘，方便部署后直接改。
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			c := Defaults(path)
			if e := os.MkdirAll(filepath.Dir(path), 0o755); e == nil {
				_ = os.WriteFile(path, []byte(defaultText), 0o600)
			}
			return c, nil
		}
		return nil, err
	}
	c := &Config{path: path, kv: map[string]string{}}
	c.raw = strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	for _, line := range c.raw {
		if k, v, ok := splitKV(line); ok {
			c.kv[k] = v
		}
	}
	return c, nil
}

// Path 配置文件路径。
func (c *Config) Path() string { return c.path }

// Get 取值。
func (c *Config) Get(key string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.kv[key]
}

// GetDefault 取值，空值时返回 def。
func (c *Config) GetDefault(key, def string) string {
	if v := c.Get(key); v != "" {
		return v
	}
	return def
}

// Int 取整数。
func (c *Config) Int(key string, def int) int {
	if n, err := strconv.Atoi(c.Get(key)); err == nil {
		return n
	}
	return def
}

// Bool 取布尔（true/1/yes 为真）。
func (c *Config) Bool(key string, def bool) bool {
	v := strings.ToLower(c.Get(key))
	switch v {
	case "":
		return def
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// Set 内存中更新，不落盘。
func (c *Config) Set(key, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.kv[key] = value
	prefix := key + "="
	for i, line := range c.raw {
		if strings.HasPrefix(strings.TrimSpace(line), prefix) {
			c.raw[i] = prefix + value
			return
		}
	}
	c.raw = append(c.raw, prefix+value)
}

// SetMany 批量更新（**只在内存里**，不落盘）。
//
// 实测原程序 `/setting/edit` 改完立刻生效，但重启就回到文件里的旧值：
// 它用的是 beego 的 `AppConfig.Set`，只改内存。早先我们顺手 Save() 了，
// 结果「重启后设置还在」——与原程序不一致。
func (c *Config) SetMany(kv map[string]string) error {
	for k, v := range kv {
		c.Set(k, v)
	}
	return nil
}

// Save 落盘（保持注释与顺序）。
func (c *Config) Save() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return os.WriteFile(c.path, []byte(strings.Join(c.raw, "\n")), 0o644)
}

func splitKV(line string) (string, string, bool) {
	t := strings.TrimSpace(line)
	if t == "" || strings.HasPrefix(t, "#") || !strings.Contains(t, "=") {
		return "", "", false
	}
	k, v, _ := strings.Cut(t, "=")
	return strings.TrimSpace(k), strings.TrimSpace(v), true
}

const defaultText = `# License授权
license=

# 控制端模式 web/gui/all
master_type=web

# web
web_title=管理平台
web_port=8083
web_ip=0.0.0.0

# 开启basic认证可防止被资产测绘收录
web_basic_auth=true
# web_jwt_secret可留空更安全，会使用随机字符串作为jwtSecret
web_jwt_secret=
web_username=admin
web_password=qwe123qwe

# web ssl
web_open_ssl=false
web_cert_file=conf/server.pem
web_key_file=conf/server.key

# dingding robot
dingding_access_token=
dingding_key_word=

# wechat robot
wx_key=

# log level LevelEmergency->0  LevelAlert->1 LevelCritical->2 LevelError->3 LevelWarning->4 LevelNotice->5 LevelInformational->6 LevelDebug->7
log_level=7
log_path=

# pprof debug options
pprof_ip=0.0.0.0
pprof_port=9998`
