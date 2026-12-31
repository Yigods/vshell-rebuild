//go:build proto_ws

package agent

import (
	"fmt"
	"net"
)

func runListenProtocolLoop(cfg *Config, st *listenState) error {
	switch cfg.Type {
	case "ws":
		ln, err := net.Listen("tcp", cfg.Server)
		if err != nil {
			return err
		}
		dbg("listen ws on %s", ln.Addr())
		for {
			c, err := ln.Accept()
			if err != nil {
				return err
			}
			go func(c net.Conn) {
				enc, err := wsAccept(c, cfg.Salt)
				if err != nil {
					dbg("ws accept: %v", err)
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
