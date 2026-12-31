// vshell-rebuild —— 由逆向产物逐模块重建的 VShell 服务端。
//
// 模块划分（与原程序控制器一一对应）：
//
//	lic        授权算法         rework/docs/03-license-format.md
//	model      数据模型         re2src/src/ViCSEicZjjgi（字段/内嵌关系原样）
//	store      SQLite 持久化    re2src/schema.sql
//	httpx      信封/token/参数  re2src/routes.txt + 线上实测
//	config     setting.conf     与原发行包同名同键
//	core       监听器运行态（真绑端口）
//	user       登录
//	client     客户端管理
//	listener   监听管理
//	tunnel     隧道代理
//	download   客户端生成（载荷改写，与官方产物逐字节一致）
//	runner     插件运行（plugins 目录）
//	setting    系统设置（钉钉/微信通知）
//	dashboard  仪表盘
//	remote     依赖 core 通道的接口（协议未还原，文案先对齐）
//	webui      静态前端（basic 认证）
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"

	"vshell/rebuild/internal/config"
	"vshell/rebuild/internal/core"
	"vshell/rebuild/internal/dl"
	"vshell/rebuild/internal/httpx"
	"vshell/rebuild/internal/lic"
	"vshell/rebuild/internal/logx"
	"vshell/rebuild/internal/module/client"
	"vshell/rebuild/internal/module/dashboard"
	"vshell/rebuild/internal/module/download"
	"vshell/rebuild/internal/module/listener"
	"vshell/rebuild/internal/module/remote"
	"vshell/rebuild/internal/module/runner"
	"vshell/rebuild/internal/module/setting"
	"vshell/rebuild/internal/module/tunnel"
	"vshell/rebuild/internal/module/user"
	"vshell/rebuild/internal/module/webui"
	"vshell/rebuild/internal/store"
)

//go:embed ui
var uiFS embed.FS

// buildVersion 由构建时 -ldflags "-X main.buildVersion=..." 注入（只用于 `-version`，
// 不影响 /api/version 的官方口径）。
var buildVersion = "dev"

//go:embed schema.sql
var schemaSQL string

func main() {
	var (
		confDir = flag.String("conf", "conf", "配置目录（setting.conf）")
		dbPath  = flag.String("db", "db/data.db", "SQLite 数据文件")
		port    = flag.String("port", "", "web 端口（覆盖 setting.conf 的 web_port）")
		ip      = flag.String("ip", "", "web 监听地址（覆盖 web_ip）")
		plugins = flag.String("plugins", "./plugins", "插件目录")
		assets  = flag.String("assets", "", "载荷模板目录（缺省：VSHELL_ASSETS → own_assets → _assets）")
		uiDir   = flag.String("ui", "", "静态资源目录（缺省用内嵌 UI）")
		dev     = flag.Bool("dev", false, "开发模式：日志只写 stderr，且忽略 log_path")
		ver     = flag.Bool("version", false, "打印版本后退出")
	)
	flag.Parse()
	if *assets != "" {
		dl.Dir = *assets
	} else if os.Getenv("VSHELL_ASSETS") == "" {
		// 与参考项目一致的优先级：工作目录下存在 own_assets/stageless/ 时优先使用
		// 自建模板（agent/scripts/build_own_assets.py 产物），否则回退官方 _assets/。
		if st, err := os.Stat("own_assets/stageless"); err == nil && st.IsDir() {
			dl.Dir = "own_assets"
		}
	}

	if *ver {
		fmt.Printf("VShell rebuild %s (%s)\n", lic.Version, buildVersion)
		return
	}
	if err := run(*confDir, *dbPath, *port, *ip, *plugins, *uiDir, *dev); err != nil {
		logx.Errorf("退出: %v", err)
		os.Exit(1)
	}
}

func run(confDir, dbPath, port, ip, plugins, uiDir string, dev bool) error {
	// ---- 配置 ----
	confPath := filepath.Join(confDir, "setting.conf")
	cfg, err := config.Load(confPath)
	if err != nil {
		return fmt.Errorf("读取配置失败: %w", err)
	}
	logPath := cfg.Get(config.LogPath)
	if dev {
		logPath = ""
	}
	logFile, err := logx.Init(cfg.GetDefault(config.LogLevel, "7"), logPath)
	if err != nil {
		logx.Warnf("日志文件打不开(%v)，改为只写 stderr", err)
	}
	if logFile != nil {
		defer logFile.Close()
	}

	webIP := cfg.GetDefault(config.WebIP, "0.0.0.0")
	if ip != "" {
		webIP = ip
	}
	webPort := cfg.GetDefault(config.WebPort, "8083")
	if port != "" {
		webPort = port
	}
	adminUser := cfg.GetDefault(config.WebUsername, "admin")
	adminPass := cfg.GetDefault(config.WebPassword, "qwe123qwe")
	jwtSecret := cfg.Get(config.WebJWTSecret)
	if jwtSecret == "" {
		jwtSecret = randomSecret()
		logx.Warnf("web_jwt_secret 为空，本次启动使用随机密钥（重启后旧 token 失效）")
	}
	if adminPass == "qwe123qwe" {
		logx.Warnf("web_password 仍是发行包默认值，上线前请改掉")
	}

	// ---- 存储 ----
	st, err := store.Open(dbPath, schemaSQL)
	if err != nil {
		return fmt.Errorf("打开数据库失败: %w", err)
	}
	defer st.Close()

	// 与原程序一致：启动时清掉上次遗留的运行态
	if err := st.ResetRuntimeState(); err != nil {
		logx.Warnf("重置运行态失败: %v", err)
	}
	// 注意：/dashboard/info 的 tcpC / udpCount / socks5Count 是**纯进程内**计数，
	// 库里的老数据不算。实测：库里躺着 1 条 socks5 隧道、刚启动时官方这三个值都是 0，
	// 只有本次进程 add 成功一条才 +1（重启归零、删了不回退）。

	// ---- 授权 ----
	info := checkLicense(cfg.Get(config.License))
	// vip：有合法授权时取授权里的 Vip；没有/无效授权时保持开源兼容默认 true
	//（原版未授权会拒绝 OSS 监听器与插件，但本项目默认部署不带授权码也要能完整体验）。
	vip := true
	if info != nil {
		vip = info.Vip
	}

	// ---- 组装 ----
	au := httpx.NewAuth([]byte(jwtSecret), adminUser, adminPass)
	run := core.NewManager()
	run.SetRepo(st)
	run.SetConfigGetter(cfg.Get)
	// 第 101 轮：授权里的 ClientNum 就是官方 beego 配置里的 clientNum，
	// 拨号握手用它判断"超授权"（在线数 > ClientNum → 回 4 字节 limi）。
	if info != nil {
		run.SetClientNum(info.ClientNum)
	}
	defer run.CloseAll()

	tn := tunnel.New(st, au, run)
	tn.Init() // 隧道端口处理器（任何方式打开的端口都走这里转发）
	mods := []interface{ Register(*http.ServeMux) }{
		user.New(au),
		client.New(st, au, run),
		listener.New(st, au, run, vip),
		tn,
		download.New(st, au, vip),
		runner.New(st, au, run, plugins, vip),
		setting.New(cfg, au),
		dashboard.New(st, au, cfg, info, run, lic.Version),
		remote.New(au, run),
	}

	mux := http.NewServeMux()
	for _, m := range mods {
		m.Register(mux)
	}

	// ---- 静态资源 ----
	var uiRoot fs.FS
	if uiDir != "" {
		uiRoot = os.DirFS(uiDir)
	} else if sub, err := fs.Sub(uiFS, "ui"); err == nil {
		uiRoot = sub
	}
	if uiRoot != nil {
		// web_title 要传给静态资源层：/app.config.js 里的 VITE_GLOB_APP_TITLE 就是它
		mux.Handle("/", webui.Handler(uiRoot,
			cfg.Bool(config.WebBasicAuth, false), adminUser, adminPass,
			cfg.GetDefault(config.WebTitle, "管理平台")))
	}

	// ---- 启动 web ----
	srv := &http.Server{
		Addr:              net.JoinHostPort(webIP, webPort),
		Handler:           recoverMiddleware(mux),
		ReadHeaderTimeout: 15 * time.Second,
	}
	scheme := "http"
	if cfg.Bool(config.WebOpenSSL, false) {
		cert := cfg.GetDefault(config.WebCertFile, filepath.Join(confDir, "server.pem"))
		key := cfg.GetDefault(config.WebKeyFile, filepath.Join(confDir, "server.key"))
		if _, err := os.Stat(cert); err != nil {
			return fmt.Errorf("web_open_ssl=true 但证书不存在: %s", cert)
		}
		if _, err := os.Stat(key); err != nil {
			return fmt.Errorf("web_open_ssl=true 但私钥不存在: %s", key)
		}
		scheme = "https"
		go func() {
			if err := srv.ListenAndServeTLS(cert, key); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logx.Errorf("web(tls) 退出: %v", err)
			}
		}()
	} else {
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logx.Errorf("web 退出: %v", err)
			}
		}()
	}

	// ---- pprof（与原程序一样单独一个端口）----
	var debugSrv *http.Server
	if pport := cfg.Get(config.PprofPort); pport != "" {
		debugSrv = startPprof(cfg.GetDefault(config.PprofIP, "0.0.0.0"), pport)
		if debugSrv != nil {
			logx.Infof("pprof 监听 %s", debugSrv.Addr)
		}
	}

	logx.Infof("VShell rebuild %s 启动: %s://%s (账号 %s)", lic.Version, scheme, srv.Addr, adminUser)
	logx.Infof("数据文件 %s，载荷资产目录 %s", dbPath, assetDirNote())

	// ---- 优雅退出 ----
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	s := <-sig
	logx.Infof("收到 %s，开始退出", s)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	if debugSrv != nil {
		_ = debugSrv.Shutdown(ctx)
	}
	run.CloseAll()
	logx.Infof("已退出")
	return nil
}

// startPprof 起一个只带 pprof 路由的小服务。
// recoverMiddleware 兜底 HTTP handler panic：记录栈并回 500 空 body（与原程序 beego
// 在异常路径上的 500 行为一致，避免单个坏请求把整个 web 进程带崩）。
func recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				logx.Errorf("panic serving %s %s: %v\n%s", r.Method, r.URL.Path, rec, debug.Stack())
				w.WriteHeader(http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func startPprof(ip, port string) *http.Server {
	m := http.NewServeMux()
	m.HandleFunc("/debug/pprof/", pprof.Index)
	m.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	m.HandleFunc("/debug/pprof/profile", pprof.Profile)
	m.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	m.HandleFunc("/debug/pprof/trace", pprof.Trace)
	srv := &http.Server{Addr: net.JoinHostPort(ip, port), Handler: m, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logx.Warnf("pprof 退出: %v", err)
		}
	}()
	return srv
}

func assetDirNote() string { return dl.Dir }

// checkLicense 解析并校验激活码；失败只降级不退出（与原程序一致）。
func checkLicense(raw string) *lic.Info {
	if raw == "" {
		logx.Warnf("未配置激活码，以未授权模式启动")
		return nil
	}
	machineID, err := lic.MachineID()
	if err != nil {
		logx.Warnf("读不到 machine-id: %v", err)
	}
	info, err := lic.Check(machineID, raw, time.Now())
	if err != nil {
		logx.Warnf("激活码无效(%v)，以未授权模式启动", err)
		return nil
	}
	logx.Infof("License OK: name=%s, time=%s, limitClient=%d, vip=%v",
		info.AuthorizedName, info.LimitedTime, info.ClientNum, info.Vip)
	return info
}

func randomSecret() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
