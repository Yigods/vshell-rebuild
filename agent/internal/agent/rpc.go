package agent

import (
	"encoding/json"
	"fmt"
	"strings"
)

type rpcReqInner struct {
	Pass string `json:"Pass"`
	Type string `json:"Type"`
	File any    `json:"File"`
	Z1   string `json:"Z1"`
	Z2   string `json:"Z2"`
	Z3   string `json:"Z3"`
	Z4   string `json:"Z4"`
	Z5   string `json:"Z5"`
}

type rpcEnvelope struct {
	ConnType   string `json:"ConnType"`
	Host       string `json:"Host"`
	LocalProxy bool   `json:"LocalProxy"`
	RemoteAddr string `json:"RemoteAddr"`
	Req        rpcReqInner
	Option     struct {
		Timeout int64 `json:"Timeout"`
	} `json:"Option"`
}

func wrapErr(err error) []byte {
	return []byte("->|ERROR://" + err.Error() + "|<-")
}

func handleAgentStream(st *muxStream) {
	body, err := st.readMessage()
	if err != nil {
		return
	}
	var env rpcEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		_ = st.writeMessage(wrapErr(err))
		return
	}
	if env.ConnType == "terminal" && env.Req.Type == "terminal" {
		handleTerminalRaw(st)
		return
	}
	if env.ConnType == "screen" && env.Req.Type == "screen" {
		handleScreenRaw(st, env.Host)
		return
	}
	// 隧道转发信封（Req.Type 为空，ConnType=tcp/udp）走 raw 流双向转发
	if (env.ConnType == "tcp" || env.ConnType == "udp") && env.Req.Type == "" {
		handleTunnelStream(st, &env)
		return
	}
	resp, err := dispatchRPC(&env)
	if err != nil {
		_ = st.writeMessage(wrapErr(err))
		st.sendFIN()
		return
	}
	if env.Req.Type == "Download" {
		// 裸二进制块（不加 ->| |<-），服务端按 1MB 分块直接落盘
		if werr := st.writeMessage(resp); werr != nil {
			dbg("write download chunk: %v", werr)
		}
		if string(resp) == "<--end" {
			st.sendFIN()
		}
		return
	}
	if werr := st.writeMessage([]byte("->|" + string(resp) + "|<-")); werr != nil {
		dbg("write rpc resp: %v", werr)
	}
	st.sendFIN()
}

func asString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case fmt.Stringer:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}

func dispatchRPC(env *rpcEnvelope) ([]byte, error) {
	req := &env.Req
	switch req.Type {
	case "A": // getdisk
		return []byte(getDiskResp()), nil
	case "B": // ls
		out, err := listDir(req.Z1)
		if err != nil {
			return nil, err
		}
		return []byte(out), nil
	case "C": // cat
		b, err := readFileAll(req.Z1)
		if err != nil {
			return nil, err
		}
		return b, nil
	case "D": // write file (touch/edit)
		if err := writeFileAll(req.Z1, []byte(req.Z2)); err != nil {
			return nil, err
		}
		return []byte("1"), nil
	case "J": // mkdir
		if err := mkdirOne(req.Z1); err != nil {
			return nil, err
		}
		return []byte("1"), nil
	case "I": // mv
		if err := moveFile(req.Z1, req.Z2); err != nil {
			return nil, err
		}
		return []byte("1"), nil
	case "K": // modifytime
		if err := setModifyTime(req.Z1, req.Z2); err != nil {
			return nil, err
		}
		return []byte("1"), nil
	case "E": // rm
		if err := removePath(req.Z1); err != nil {
			return nil, err
		}
		return []byte("1"), nil
	case "L": // wget
		if err := wgetFile(req.Z1, req.Z2); err != nil {
			return nil, err
		}
		return []byte("1"), nil
	case "Upload":
		if err := uploadChunk(asString(req.File), req.Z1); err != nil {
			return nil, err
		}
		return []byte("1"), nil
	case "Download":
		return downloadChunk(req.Z1, req.Z2)
	case "M": // shell
		out, err := shellExec(req.Z1)
		if err != nil {
			return nil, err
		}
		return []byte(out), nil
	case "S": // screenshot
		return screenshotBase64(req.Z1)
	case "DSELF":
		return []byte("1"), selfDelete()
	case "EXIT":
		requestExit()
		return []byte("1"), nil
	case "OSS":
		return uploadOSS(req.Z1, req.Z2, req.Z3, req.Z4, req.Z5)
	case "VI":
		msg, err := installService(req.Z1, req.Z2)
		if err != nil {
			return nil, err
		}
		return []byte(msg), nil
	case "VR":
		msg, err := removeService(req.Z1, req.Z2)
		if err != nil {
			return nil, err
		}
		return []byte(msg), nil
	case "PluginRun":
		out, err := runPlugin(req.Z1, req.Z2, req.Z3, req.Z4)
		if err != nil {
			return nil, err
		}
		return []byte(out), nil
	default:
		return nil, fmt.Errorf("unknown rpc type %q", req.Type)
	}
}

var _ = strings.TrimSpace
