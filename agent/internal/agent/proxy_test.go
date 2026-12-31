package agent

import (
	"bufio"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func startTestEchoServer(t *testing.T, banner string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				if banner != "" {
					_, _ = io.WriteString(conn, banner)
				}
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	return ln.Addr().String()
}

func TestHTTPConnectProxyWithAuthAndPreRead(t *testing.T) {
	banner := "BANNER-IMMEDIATE"
	target := startTestEchoServer(t, banner)
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyLn.Close()

	expectedAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("u1:p1"))
	go func() {
		c, err := proxyLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		line, _ := br.ReadString('\n')
		if !strings.HasPrefix(line, "CONNECT ") {
			return
		}
		sawAuth := false
		for {
			l, rerr := br.ReadString('\n')
			if rerr != nil || l == "\r\n" {
				break
			}
			if strings.TrimSpace(l) == "Proxy-Authorization: "+expectedAuth {
				sawAuth = true
			}
		}
		if !sawAuth {
			_, _ = io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\n\r\n")
			return
		}
		up, err := net.DialTimeout("tcp", target, 2*time.Second)
		if err != nil {
			return
		}
		defer up.Close()
		_, _ = io.WriteString(c, "HTTP/1.1 200 Connection established\r\nProxy-Agent: test\r\n\r\n")
		go func() { _, _ = io.Copy(up, br) }()
		_, _ = io.Copy(c, up)
	}()

	proxyURL := "http://u1:p1@" + proxyLn.Addr().String()
	conn, err := dialTCPWithProxy(target, proxyURL, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	b := make([]byte, len(banner))
	if _, err := io.ReadFull(conn, b); err != nil || string(b) != banner {
		t.Fatalf("banner got %q err %v", string(b), err)
	}
	if _, err := io.WriteString(conn, "PING-1"); err != nil {
		t.Fatal(err)
	}
	rb := make([]byte, 6)
	if _, err := io.ReadFull(conn, rb); err != nil || string(rb) != "PING-1" {
		t.Fatalf("echo got %q err %v", string(rb), err)
	}
}

func TestSOCKS5ProxyWithRFC1929Auth(t *testing.T) {
	target := startTestEchoServer(t, "")
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyLn.Close()

	go func() {
		c, err := proxyLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		greet := make([]byte, 2)
		io.ReadFull(c, greet)
		methods := make([]byte, int(greet[1]))
		io.ReadFull(c, methods)
		c.Write([]byte{0x05, 0x02})
		hdr := make([]byte, 2)
		io.ReadFull(c, hdr)
		u := make([]byte, int(hdr[1]))
		io.ReadFull(c, u)
		var pl [1]byte
		io.ReadFull(c, pl[:])
		p := make([]byte, int(pl[0]))
		io.ReadFull(c, p)
		if string(u) != "userx" || string(p) != "passy" {
			c.Write([]byte{0x01, 0x01})
			return
		}
		c.Write([]byte{0x01, 0x00})

		// 读 ver/cmd/rsv/atyp 4B
		head4 := make([]byte, 4)
		io.ReadFull(c, head4)
		var host string
		switch head4[3] {
		case 0x01:
			b4 := make([]byte, 4)
			io.ReadFull(c, b4)
			host = net.IP(b4).String()
		case 0x03:
			lb := make([]byte, 1)
			io.ReadFull(c, lb)
			db := make([]byte, int(lb[0]))
			io.ReadFull(c, db)
			host = string(db)
		default:
			return
		}
		pb := make([]byte, 2)
		io.ReadFull(c, pb)
		dst := net.JoinHostPort(host, fmt.Sprintf("%d", int(pb[0])<<8|int(pb[1])))
		up, err := net.DialTimeout("tcp", dst, 2*time.Second)
		if err != nil {
			c.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
			return
		}
		defer up.Close()
		c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0x11, 0x22})
		go func() { _, _ = io.Copy(up, c) }()
		_, _ = io.Copy(c, up)
	}()

	proxyURL := "socks5://userx:passy@" + proxyLn.Addr().String()
	conn, err := dialTCPWithProxy(target, proxyURL, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	msg := "SOCKS5-OK"
	if _, err := conn.Write([]byte(msg)); err != nil {
		t.Fatal(err)
	}
	rb := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, rb); err != nil || string(rb) != msg {
		t.Fatalf("socks5 echo got %q err %v", string(rb), err)
	}
	_ = hex.EncodeToString
}
