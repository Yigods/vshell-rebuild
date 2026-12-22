// Package model 是 VShell 数据模型的语义等价重建。
//
// 字段名/顺序/JSON 形态全部对照二进制里的还原结果
// （re2src/src/ViCSEicZjjgi/ViCSEicZjjgi.go）与线上接口实测，改名只做可读化：
// sync.NXODi4pPgf9 -> mu（不参与 JSON）。
package model

import (
	"sync"
	"time"
)

// Flow 与 Flow 表列一一对应（clients/hosts/tunnels 会展开成三列）。
type Flow struct {
	ExportFlow int64 `json:"ExportFlow"`
	InletFlow  int64 `json:"InletFlow"`
	FlowLimit  int64 `json:"FlowLimit"`
	mu         sync.Mutex
}

func (f *Flow) Lock()   { f.mu.Lock() }
func (f *Flow) Unlock() { f.mu.Unlock() }

// Health 对应 hosts/tunnels 的健康检查列。
type Health struct {
	HealthCheckTimeout  int       `json:"HealthCheckTimeout"`
	HealthMaxFail       int       `json:"HealthMaxFail"`
	HealthCheckInterval int       `json:"HealthCheckInterval"`
	HealthNextTime      time.Time `json:"HealthNextTime"`
	HealthMap           map[string]int
	HttpHealthUrl       string   `json:"HttpHealthUrl"`
	HealthRemoveArr     []string `json:"HealthRemoveArr"`
	HealthCheckType     string   `json:"HealthCheckType"`
	HealthCheckTarget   string   `json:"HealthCheckTarget"`
	mu                  sync.Mutex
}

// Target 是转发目标集合（tunnels/hosts 复用）。
type Target struct {
	NowIndex   int      `json:"nowIndex"`
	TargetStr  string   `json:"TargetStr"`
	TargetArr  []string `json:"TargetArr"`
	LocalProxy bool     `json:"LocalProxy"`
	mu         sync.Mutex
}

// Rate 与线上 Rate 字段一致（PyZh_GL 为限速值）。
// Rate 流量速率。线上 JSON 只暴露 PyZh_GL；其余字段是内部计数器与 chan，
// 原程序给它们打了 json:"-"，所以照抄不可见的字段会让 encoding/json 直接失败
// （chan 不可序列化），这里按线上实际输出建模。
type Rate struct {
	PyZh_GL int64 `json:"PyZh_GL"`
}

// defaultRateLimitKB 是原程序在 RateLimit=0（不限速）时用的默认值。
const defaultRateLimitKB = 16384 // 16384 KiB/s = 16 MiB/s

// RateOf 把 clients.RateLimit 换算成线上 JSON 里的 Rate.PyZh_GL。
//
// 实测（改 DB 里的 RateLimit 再重启原程序逐档比对）：
//
//	RateLimit=0        → 16777216   (= 16384 * 1024)
//	RateLimit=1        → 1024
//	RateLimit=1000     → 1024000
//	RateLimit=4194304  → 4294967296
//
// 也就是 PyZh_GL = (RateLimit ?: 16384) * 1024（单位 KiB→字节）。
func RateOf(limit int) int64 {
	if limit == 0 {
		limit = defaultRateLimitKB
	}
	return int64(limit) * 1024
}

// Client 对应 clients 表与 /api/client/list 的 item。
type Client struct {
	Id        int    `json:"Id"`
	IsConnect bool   `json:"IsConnect"`
	VerifyKey string `json:"VerifyKey"`
	Tp        string `json:"Tp"`
	Addr      string `json:"Addr"`
	Remark    string `json:"Remark"`
	Status    bool   `json:"Status"`
	// LocalIP 线上字段名是 LocalIP（Go tag）；第 131 轮实测 conf JSON 喂
	// `LocalIp`（小写 p）时官方也不认（存空），说明官方同样是精确键。
	LocalIP       string `json:"LocalIP"`
	UserName      string `json:"UserName"`
	HostName      string `json:"HostName"`
	Location      string `json:"Location"`
	OsName        string `json:"OsName"`
	ProcessName   string `json:"ProcessName"`
	PingCheckTime int    `json:"PingCheckTime"`
	RateLimit     int    `json:"RateLimit"`
	Flow          `json:"Flow"`
	Rate          Rate `json:"Rate"`
	NoStore       bool `json:"NoStore"`
	Display       bool `json:"NoDisplay"`
	MaxConn       int  `json:"MaxConn"`
	NowConn       int  `json:"NowConn"`
}

// Listener 对应 listeners 表；list 接口不返回 NoStore。
type Listener struct {
	Id                int    `json:"Id"`
	Status            bool   `json:"Status"`
	ListenAddr        string `json:"ListenAddr"`
	ConnectAddr       string `json:"ConnectAddr"`
	Remark            string `json:"Remark"`
	Mode              string `json:"Mode"`
	Vkey              string `json:"Vkey"`
	EncryptSalt       string `json:"EncryptSalt"`
	DisconnectTimeout int    `json:"DisconnectTimeout"`
	PingInterval      int    `json:"PingInterval"`
	DNSDomain         string `json:"DNSDomain"`
	PublicDNS         string `json:"PublicDNS"`
	MaxDNSsize        int    `json:"MaxDNSsize"`
	OssUrl            string `json:"OssUrl"`
	NoStore           bool   `json:"-"`
	// WsConnectAddr 只出现在接口返回里（ws 模式时等于 ConnectAddr），不落库。
	WsConnectAddr string `json:"WsConnectAddr,omitempty"`
}

// Host 对应 hosts 表。
type Host struct {
	Id           int    `json:"Id"`
	Host         string `json:"Host"`
	HostChange   string `json:"HostChange"`
	HeaderChange string `json:"HeaderChange"`
	Location     string `json:"Location"`
	Remark       string `json:"Remark"`
	Scheme       string `json:"Scheme"`
	CertFilePath string `json:"CertFilePath"`
	KeyFilePath  string `json:"KeyFilePath"`
	NoStore      bool   `json:"NoStore"`
	IsClose      bool   `json:"IsClose"`
	Flow         `json:"Flow"`
	ClientId     int `json:"ClientId"`
	Target       `json:"Target"`
	Health       `json:"Health"`
	mu           sync.Mutex
}

// Tunnel 对应 tunnels 表。
type Tunnel struct {
	Id           int    `json:"Id"`
	Port         int    `json:"Port"`
	ServerIp     string `json:"ServerIp"`
	Mode         string `json:"Mode"`
	Status       bool   `json:"Status"`
	RunStatus    bool   `json:"RunStatus"`
	ClientId     int    `json:"ClientId"`
	Ports        string `json:"Ports"`
	Flow         `json:"Flow"`
	Username     string `json:"Username"`
	Password     string `json:"Password"`
	Remark       string `json:"Remark"`
	TargetAddr   string `json:"TargetAddr"`
	NoStore      bool   `json:"NoStore"`
	LocalPath    string `json:"LocalPath"`
	StripPre     string `json:"StripPre"`
	Health       `json:"Health"`
	MultiAccount map[string]string `json:"MultiAccount"`
	Target       `json:"Target"`
}

// User 是登录账号（conf/setting.conf 的 admin 段）。
type User struct {
	Name     int    `json:"-"`
	Username string `json:"username"`
	Password string `json:"-"`
	RealName string `json:"realName"`
	Desc     string `json:"desc"`
	Role     string `json:"-"`
}
