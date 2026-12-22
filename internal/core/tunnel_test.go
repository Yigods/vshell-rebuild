package core

import (
	"encoding/json"
	"testing"
)

// 官方抓包（一次 tcp 隧道连接）里服务端发的第一帧原文，逐字节对齐。
const wantTunnelJSON = `{"ConnType":"tcp","Host":"127.0.0.1:8083","LocalProxy":false,` +
	`"RemoteAddr":"127.0.0.1:58354","Req":{"Pass":"","Type":"","File":null,` +
	`"Z1":"","Z2":"","Z3":"","Z4":"","Z5":""},"Option":{"Timeout":5000000000}}`

func TestTunnelConfigJSON(t *testing.T) {
	var cfg tunnelCfg
	cfg.ConnType = "tcp"
	cfg.Host = "127.0.0.1:8083"
	cfg.RemoteAddr = "127.0.0.1:58354"
	cfg.Option.Timeout = 5e9
	got, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != wantTunnelJSON {
		t.Fatalf("隧道参数帧不一致\n got=%s\nwant=%s", got, wantTunnelJSON)
	}
}

// 终端 / 屏幕的参数帧（抓包实录，逐字节对齐）。
const wantTermJSON = `{"ConnType":"terminal","Host":"v","LocalProxy":false,"RemoteAddr":"v",` +
	`"Req":{"Pass":"v","Type":"terminal","File":null,"Z1":"terminal","Z2":"","Z3":"","Z4":"","Z5":""},` +
	`"Option":{"Timeout":5000000000}}`

const wantScreenJSON = `{"ConnType":"screen","Host":"","LocalProxy":false,"RemoteAddr":"v",` +
	`"Req":{"Pass":"v","Type":"screen","File":null,"Z1":"screen","Z2":"","Z3":"","Z4":"","Z5":""},` +
	`"Option":{"Timeout":5000000000}}`

func TestTerminalScreenCfgJSON(t *testing.T) {
	for _, tc := range []struct {
		sc   StreamCfg
		want string
	}{
		{StreamCfg{ConnType: "terminal", Host: "v", RemoteAddr: "v", Pass: "v", Type: "terminal", Z1: "terminal"}, wantTermJSON},
		{StreamCfg{ConnType: "screen", Host: "", RemoteAddr: "v", Pass: "v", Type: "screen", Z1: "screen"}, wantScreenJSON},
	} {
		cfg := tunnelCfg{ConnType: tc.sc.ConnType, Host: tc.sc.Host, RemoteAddr: tc.sc.RemoteAddr}
		cfg.Req.Pass, cfg.Req.Type, cfg.Req.Z1 = tc.sc.Pass, tc.sc.Type, tc.sc.Z1
		cfg.Option.Timeout = 5e9
		got, _ := json.Marshal(cfg)
		if string(got) != tc.want {
			t.Fatalf("%s 参数帧不一致\n got=%s\nwant=%s", tc.sc.ConnType, got, tc.want)
		}
	}
}
