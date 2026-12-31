//go:build proto_dns

package agent

import "fmt"

func runListenProtocolLoop(cfg *Config, st *listenState) error {
	return fmt.Errorf("unsupported listen transport %q", cfg.Type)
}
