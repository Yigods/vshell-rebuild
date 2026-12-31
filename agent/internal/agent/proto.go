package agent

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	agentProtoVersion = "4.9.3"
	agentVkeyLen      = 32
	agentFrameMax     = 64 << 20
)

var (
	errNeedConf = errors.New("need conf register")
	errLimit    = errors.New("license limit")
)

func readProtoFrame(br *bufio.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return nil, err
	}
	n := int(binary.LittleEndian.Uint32(hdr[:]))
	if n < 0 || n > agentFrameMax {
		return nil, fmt.Errorf("frame too large: %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(br, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func writeProtoFrame(w io.Writer, b []byte) error {
	buf := make([]byte, 4+len(b))
	binary.LittleEndian.PutUint32(buf, uint32(len(b)))
	copy(buf[4:], b)
	_, err := w.Write(buf)
	return err
}

// connectWith 完成加密流/明文流上的 4.9.3 双握手并发出 cmd 命令。
// cmd：conf / main / chan / file；vkey 用 VerifyKey 原文，函数内部发 MD5-hex。
func connectWith(cfg *Config, vkey, cmd string) (streamConn, *bufio.Reader, error) {
	conn, err := dialTransport(cfg)
	if err != nil {
		return nil, nil, err
	}
	_ = conn.SetDeadline(timeNowPlus(10))
	br := bufio.NewReaderSize(conn, 0x10000)
	if err := writeProtoFrame(conn, []byte(agentProtoVersion)); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if err := writeProtoFrame(conn, []byte(agentProtoVersion)); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	digest := make([]byte, 32)
	if _, err := io.ReadFull(br, digest); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if string(digest) != md5HexString(agentProtoVersion) {
		_ = conn.Close()
		return nil, nil, errors.New("bad version digest")
	}
	if _, err := conn.Write([]byte(md5HexString(vkey))); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	status := make([]byte, 4)
	if _, err := io.ReadFull(br, status); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	switch string(status) {
	case "sucs":
	case "vkey":
		_ = conn.Close()
		return nil, nil, errNeedConf
	case "limi":
		_ = conn.Close()
		return nil, nil, errLimit
	default:
		_ = conn.Close()
		return nil, nil, fmt.Errorf("auth status %q", status)
	}
	if _, err := conn.Write([]byte(cmd)); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	_ = conn.SetDeadline(timeZero())
	return conn, br, nil
}

// confClient 与原版上报字段/顺序完全一致（零值也输出）。
type confClient struct {
	Id            int    `json:"Id"`
	IsConnect     bool   `json:"IsConnect"`
	VerifyKey     string `json:"VerifyKey"`
	Tp            string `json:"Tp"`
	Addr          string `json:"Addr"`
	Remark        string `json:"Remark"`
	Status        bool   `json:"Status"`
	LocalIP       string `json:"LocalIP"`
	UserName      string `json:"UserName"`
	HostName      string `json:"HostName"`
	Location      string `json:"Location"`
	OsName        string `json:"OsName"`
	ProcessName   string `json:"ProcessName"`
	PingCheckTime int64  `json:"PingCheckTime"`
	NoStore       bool   `json:"NoStore"`
	NoDisplay     bool   `json:"NoDisplay"`
	MaxConn       int    `json:"MaxConn"`
	NowConn       int    `json:"NowConn"`
}

// registerConf 首次注册：用 listener.Vkey 认证，发 conf JSON，拿回 16B 新 VerifyKey。
func registerConf(cfg *Config) (string, error) {
	conn, br, err := connectWith(cfg, cfg.Vkey, "conf")
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(timeNowPlus(15))
	ack := make([]byte, 1)
	if _, err := io.ReadFull(br, ack); err != nil {
		return "", err
	}
	if ack[0] != 1 {
		return "", errors.New("conf outer ack fail")
	}
	body, err := json.Marshal(buildConfClient(cfg))
	if err != nil {
		return "", err
	}
	if _, err := conn.Write([]byte("conf")); err != nil {
		return "", err
	}
	if err := writeProtoFrame(conn, body); err != nil {
		return "", err
	}
	if _, err := io.ReadFull(br, ack); err != nil {
		return "", err
	}
	if ack[0] != 1 {
		return "", errors.New("conf register fail")
	}
	key := make([]byte, 16)
	if _, err := io.ReadFull(br, key); err != nil {
		return "", err
	}
	return string(key), nil
}
