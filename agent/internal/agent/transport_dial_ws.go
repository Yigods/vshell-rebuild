//go:build proto_ws

package agent

import "fmt"

const buildProtoProfile = "pws1234567"

func dialTransport(cfg *Config) (streamConn, error) {
	switch cfg.Type {
	case "ws":
		return dialWS(cfg.Server, cfg.Salt, cfg.Proxy)
	default:
		return nil, fmt.Errorf("unsupported transport %q", cfg.Type)
	}
}
