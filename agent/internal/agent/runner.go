package agent

import (
	"bufio"
	"errors"
	"os"
	"sync"
	"time"
)

type runner struct {
	cfg       *Config
	mu        sync.Mutex
	key       string
	mainReady chan struct{}
	mainOnce  sync.Once
}

var exitCh = make(chan struct{})
var exitOnce sync.Once

func requestExit() {
	exitOnce.Do(func() { close(exitCh) })
}

func (r *runner) getKey() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.key
}

func (r *runner) rotateKey() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	key, err := registerConf(r.cfg)
	if err != nil {
		return err
	}
	r.key = key
	dbg("conf registered, new key=%s", key)
	return nil
}

func (r *runner) mainLoop() {
	for {
		conn, br, err := connectWith(r.cfg, r.getKey(), "main")
		if err != nil {
			dbg("main connect: %v", err)
			if errors.Is(err, errNeedConf) {
				_ = r.rotateKey()
			}
			sleepSeconds(2)
			continue
		}
		dbg("main connected (%s)", r.cfg.Type)
		if r.mainReady != nil {
			r.mainOnce.Do(func() { close(r.mainReady) })
		}
		done := make(chan error, 1)
		go func() {
			buf := make([]byte, 2048)
			for {
				if _, rerr := br.Read(buf); rerr != nil {
					done <- rerr
					return
				}
			}
		}()
		// 原版 main 连接握手 + "main" 命令后不再主动发送任何数据（仅保持并读取）；
		// 以前按 H 秒发 JSON 心跳会被 oracle 视为非法帧并下发 "clse" 踢下线。
		<-done
		_ = conn.Close()
		dbg("main disconnected")
		sleepSeconds(1)
	}
}

func (r *runner) muxLoop() {
	// 原版先建立 main 连接再建立 chan(mux) 连接；main 未就绪时 oracle 会给 chan 发
	// 4 字节 "clse" 并关闭（表现为首条 mux 连接约 10s 后断开）。
	if r.mainReady != nil {
		<-r.mainReady
	}
	for {
		conn, br, err := connectWith(r.cfg, r.getKey(), "chan")
		if err != nil {
			dbg("mux connect: %v", err)
			if errors.Is(err, errNeedConf) {
				_ = r.rotateKey()
			}
			sleepSeconds(2)
			continue
		}
		dbg("mux connected (%s)", r.cfg.Type)
		m := newMuxSession(conn, br)
		// d/h 对应超时心跳次数与心跳间隔：以 max(d*h, 30s) 作为无任何对端帧的死连接判定阈值。
		idleSec := r.cfg.D * r.cfg.H
		if idleSec < 30 {
			idleSec = 30
		}
		m.setIdleTimeout(time.Duration(idleSec) * time.Second)
		err = m.serve()
		dbg("mux ended: %v", err)
		_ = conn.Close()
		sleepSeconds(1)
	}
}

// 非 const 全局变量确保各协议构建配置字符串保留在数据段。
var globalBuildProfile = buildProtoProfile

// Run 是 agent 主入口。
func Run() {
	if tryRunAsWindowsService(runStandalone) {
		return
	}
	runStandalone()
}

func runStandalone() {
	_ = globalBuildProfile
	cfg, err := LoadConfig()
	if err != nil {
		os.Exit(2)
	}
	if cfg.L {
		// 正向 listen 模式（Listen / ListenDll 载荷）：本机监听，等服务端 Client.Add 拨入。
		if err := runListenMode(cfg); err != nil {
			os.Exit(2)
		}
		return
	}
	r := &runner{cfg: cfg, mainReady: make(chan struct{})}
	for {
		if err := r.rotateKey(); err == nil {
			break
		} else {
			dbg("conf register: %v", err)
		}
		sleepSeconds(2)
	}
	go r.mainLoop()
	go r.muxLoop()
	select {
	case <-exitCh:
		os.Exit(0)
	}
}

var _ = bufio.NewReaderSize
