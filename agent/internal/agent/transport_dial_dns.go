//go:build proto_dns

package agent

import "fmt"

const buildProtoProfile = "pdns1234567890123"

func dialTransport(cfg *Config) (streamConn, error) {
	switch cfg.Type {
	case "dns", "doh", "dot":
		return dialDNS(cfg)
	default:
		return nil, fmt.Errorf("unsupported transport %q", cfg.Type)
	}
}
