//go:build proto_kcp

package agent

import "fmt"

const buildProtoProfile = "pkcp123456789"

func dialTransport(cfg *Config) (streamConn, error) {
	switch cfg.Type {
	case "kcp":
		return dialKCP(cfg.Server, cfg.Salt)
	default:
		return nil, fmt.Errorf("unsupported transport %q", cfg.Type)
	}
}
