//go:build proto_tcp

package agent

import "fmt"

const buildProtoProfile = "ptcp01x"

func dialTransport(cfg *Config) (streamConn, error) {
	switch cfg.Type {
	case "tcp":
		conn, err := dialTCPWithProxy(normalizeHostPort(cfg.Server, "80"), cfg.Proxy, dialTimeout)
		if err != nil {
			return nil, err
		}
		return newEncConn(conn, nil, cfg.Salt, true)
	default:
		return nil, fmt.Errorf("unsupported transport %q", cfg.Type)
	}
}
