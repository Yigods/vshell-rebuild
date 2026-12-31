package agent

import (
	"net"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
)

func buildConfClient(cfg *Config) confClient {
	return buildConfClientWithIP(cfg, "")
}

// buildConfClientWithIP：ipOverride 非空时用作 LocalIP（listen 模式取实际接入连接的本地地址）。
func buildConfClientWithIP(cfg *Config, ipOverride string) confClient {
	host, _ := os.Hostname()
	uname := os.Getenv("USER")
	if uname == "" {
		uname = os.Getenv("USERNAME")
	}
	if uname == "" {
		if u, err := user.Current(); err == nil {
			uname = u.Username
		}
	}
	proc := os.Args[0]
	// 原版：memfd 执行的 stage 把 argv[0] 设为 "[kworker/0:2]"，进程名原样上报；
	// 普通路径（含 / 或 \）取 basename。
	if !strings.HasPrefix(proc, "[") {
		proc = filepath.Base(proc)
	}
	localIP := ipOverride
	if localIP == "" {
		localIP = clientLocalIP(cfg)
	}
	return confClient{
		Tp:          cfg.Type,
		LocalIP:     localIP,
		UserName:    uname,
		HostName:    host,
		OsName:      platformName(),
		ProcessName: proc,
	}
}

// clientLocalIP：反向模式用"到服务端的出口 IP"；listen 模式绑定地址常为 0.0.0.0，
// 改为优先取配置里显式指定的本机地址，否则取第一块非回环 IPv4 网卡。
func clientLocalIP(cfg *Config) string {
	if cfg.L {
		if host, _, err := net.SplitHostPort(cfg.Server); err == nil {
			if ip := net.ParseIP(host); ip != nil && !ip.IsUnspecified() && !ip.IsLoopback() {
				return host
			}
		}
		if ip := firstNonLoopbackIPv4(); ip != "" {
			return ip
		}
	}
	return outboundLocalIP(cfg)
}

func firstNonLoopbackIPv4() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	fallback := ""
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			ip4 := ip.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			if isPrivateIPv4(ip4) {
				return ip4.String()
			}
			if fallback == "" {
				fallback = ip4.String()
			}
		}
	}
	return fallback
}

// isPrivateIPv4 判断 RFC1918 私网地址（listen 模式优先上报，避免选中 VPN/虚拟网卡公网段 IP）。
func isPrivateIPv4(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil || len(ip4) < 4 {
		return false
	}
	switch {
	case ip4[0] == 10:
		return true
	case ip4[0] == 172 && ip4[1]&0xf0 == 16:
		return true
	case ip4[0] == 192 && ip4[1] == 168:
		return true
	}
	return false
}

func outboundLocalIP(cfg *Config) string {
	addr := cfg.Server
	if i := strings.Index(addr, "://"); i >= 0 {
		addr = addr[i+3:]
	}
	if i := strings.Index(addr, "/"); i >= 0 {
		addr = addr[:i]
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, "80")
	}
	network := "udp"
	c, err := net.DialTimeout(network, addr, timeSecond())
	if err != nil {
		return ""
	}
	defer c.Close()
	if la, ok := c.LocalAddr().(*net.UDPAddr); ok {
		ip := la.IP
		if ip == nil || ip.IsUnspecified() {
			return ""
		}
		return ip.String()
	}
	return ""
}

var _ = runtime.GOOS

// localIPForConn 尝试从已建立连接推断本端可达 IP：优先 LocalAddr（未被通配/回环），
// 其次按对端地址选路（KCP 的 LocalAddr 是 0.0.0.0 通配时）。
func localIPForConn(conn streamConn) string {
	if c, ok := conn.(interface{ LocalAddr() net.Addr }); ok {
		if a := c.LocalAddr(); a != nil {
			if h, _, err := net.SplitHostPort(a.String()); err == nil {
				if ip := net.ParseIP(h); ip != nil && !ip.IsUnspecified() && !ip.IsLoopback() {
					return h
				}
			}
		}
	}
	if c, ok := conn.(interface{ RemoteAddr() net.Addr }); ok {
		if a := c.RemoteAddr(); a != nil {
			if h, _, err := net.SplitHostPort(a.String()); err == nil {
				if ip := net.ParseIP(h); ip != nil && !ip.IsUnspecified() && !ip.IsLoopback() {
					if c2, derr := net.DialTimeout("udp", net.JoinHostPort(h, "80"), timeSecond()); derr == nil {
						defer c2.Close()
						if la, ok := c2.LocalAddr().(*net.UDPAddr); ok && la.IP != nil && !la.IP.IsUnspecified() && !la.IP.IsLoopback() {
							return la.IP.String()
						}
					}
				}
			}
		}
	}
	return ""
}
