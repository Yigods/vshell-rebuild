package agent

import (
	"io"
	"net"
	"sync"
	"time"
)

// 隧道数据面（承接服务端 SendLinkInfo 下发的 Link JSON 信封）：
// 服务端在 chan mux 开流后先发一条 [u32 len][JSON] 信封：
//   {"ConnType":"tcp|udp","Host":"<目标 host:port>","LocalProxy":false,"RemoteAddr":"...","Req":{全空}}
// 随后在同一 mux 流上双向转发原始字节（tcp）或按 mux 帧块封装的 UDP 数据报。

func handleTunnelStream(st *muxStream, env *rpcEnvelope) {
	switch env.ConnType {
	case "tcp":
		handleTCPTunnel(st, env)
	case "udp":
		handleUDPTunnel(st, env)
	default:
		_ = st.writeMessage(wrapErr(io.EOF))
		st.sendFIN()
	}
}

func tunnelDialTimeout(env *rpcEnvelope) time.Duration {
	if env.Option.Timeout > 0 {
		d := time.Duration(env.Option.Timeout)
		if d > 0 {
			return d
		}
	}
	return 5 * time.Second
}

func handleTCPTunnel(st *muxStream, env *rpcEnvelope) {
	target := env.Host
	conn, err := net.DialTimeout("tcp", target, tunnelDialTimeout(env))
	if err != nil {
		_ = st.writeMessage(wrapErr(err))
		st.sendFIN()
		return
	}
	defer func() {
		_ = conn.Close()
		st.sendFIN()
	}()

	// 半关闭语义：一侧 EOF 时向另一侧传递关闭写，同时尽量排空对端回包。
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, rerr := st.readRaw(buf)
			if n > 0 {
				if _, werr := conn.Write(buf[:n]); werr != nil {
					break
				}
			}
			if rerr != nil {
				break
			}
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, rerr := conn.Read(buf)
			if n > 0 {
				if werr := st.writeRawStream(buf[:n]); werr != nil {
					break
				}
			}
			if rerr != nil {
				break
			}
		}
		// 目标服务已关闭写：立即向对方发送 FIN 传递 EOF，避免对端死等导致 wg 卡死。
		st.sendFIN()
	}()
	wg.Wait()
}

func handleUDPTunnel(st *muxStream, env *rpcEnvelope) {
	raddr, err := net.ResolveUDPAddr("udp", env.Host)
	if err != nil {
		return
	}
	uc, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		return
	}
	defer func() {
		_ = uc.Close()
		st.sendFIN()
	}()

	done := make(chan struct{})
	var once sync.Once
	stop := func() { once.Do(func() { close(done) }) }

	go func() {
		defer stop()
		buf := make([]byte, 64*1024)
		for {
			// 按帧块取：服务端每个数据报调用一次 writeRawStream
			chunk, rerr := st.readRawChunk(len(buf))
			if len(chunk) > 0 {
				if _, werr := uc.Write(chunk); werr != nil {
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()
	go func() {
		defer stop()
		buf := make([]byte, 64*1024)
		for {
			n, rerr := uc.Read(buf)
			if n > 0 {
				if werr := st.writeRawStream(buf[:n]); werr != nil {
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()
	<-done
}

// handleUDPCNotify 在 p2p_provider.go 中实现：处理服务端下发的 "udpc" 信令并执行完整 P2P 打洞与数据面。
