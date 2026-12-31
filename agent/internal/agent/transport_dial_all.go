//go:build !proto_tcp && !proto_ws && !proto_kcp && !proto_dns && !proto_oss

package agent

import "fmt"

const buildProtoProfile = "p-unified-dev-all-00"

func dialTransport(cfg *Config) (streamConn, error) {
	switch cfg.Type {
	case "tcp":
		conn, err := dialTCPWithProxy(normalizeHostPort(cfg.Server, "80"), cfg.Proxy, dialTimeout)
		if err != nil {
			return nil, err
		}
		return newEncConn(conn, nil, cfg.Salt, true)
	case "ws":
		return dialWS(cfg.Server, cfg.Salt, cfg.Proxy)
	case "kcp":
		return dialKCP(cfg.Server, cfg.Salt)
	case "dns", "doh", "dot":
		return dialDNS(cfg)
	case "oss":
		return dialOSS(cfg)
	default:
		return nil, fmt.Errorf("unsupported transport %q", cfg.Type)
	}
}
