//go:build proto_oss

package agent

import "fmt"

const buildProtoProfile = "poss123456789012345"

func dialTransport(cfg *Config) (streamConn, error) {
	switch cfg.Type {
	case "oss":
		return dialOSS(cfg)
	default:
		return nil, fmt.Errorf("unsupported transport %q", cfg.Type)
	}
}
