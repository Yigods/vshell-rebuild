//go:build proto_tcp

package agent

import (
	"fmt"
	"net"
)

func runListenProtocolLoop(cfg *Config, st *listenState) error {
	switch cfg.Type {
	case "tcp":
		ln, err := net.Listen("tcp", cfg.Server)
		if err != nil {
			return err
		}
		dbg("listen tcp on %s", ln.Addr())
		for {
			c, err := ln.Accept()
			if err != nil {
				return err
			}
			go func(c net.Conn) {
				enc, err := newEncConn(c, nil, cfg.Salt, false)
				if err != nil {
					_ = c.Close()
					return
				}
				handleListenConn(enc, st)
			}(c)
		}
	default:
		return fmt.Errorf("unsupported listen transport %q", cfg.Type)
	}
}
