//go:build proto_kcp

package agent

import (
	"fmt"
)

func runListenProtocolLoop(cfg *Config, st *listenState) error {
	switch cfg.Type {
	case "kcp":
		// 与 Client.Add 的 dialKCPClient 参数一致：Salsa20(salt 零补齐 32B)、FEC 10/3、MTU 1400。
		block := newKCPSalsa20Crypt([]byte(cfg.Salt))
		kl, err := newKCPListener(cfg.Server, block, 10, 3)
		if err != nil {
			return err
		}
		dbg("listen kcp on %s", kl.Addr())
		for {
			sess, err := kl.AcceptKCP()
			if err != nil {
				return err
			}
			sess.SetStreamMode(true)
			sess.SetWindowSize(0x400, 0x400)
			sess.SetNoDelay(1, 10, 2, 1)
			sess.SetACKNoDelay(true)
			sess.SetWriteDelay(false)
			sess.mu.Lock()
			sess.kcp.SetMtu(1400 - sess.headerSize)
			sess.mu.Unlock()
			go handleListenConn(sess, st)
		}
	default:
		return fmt.Errorf("unsupported listen transport %q", cfg.Type)
	}
}
