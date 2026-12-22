// Package lic 复刻 VShell 的授权码算法。
//
// 原二进制里的实现（rework/docs/03-license-format.md 已完整验证）：
//
//	seed = machineID + "4.9.3"
//	key  = []byte(hex(md5(seed)))      // 32 个 ASCII 十六进制字符 = 32 字节
//	iv   = key[:16]
//	lic  = base64(pkcs7pad(AES-256-CBC(key, iv, json)))
//
// json 字段：AuthorizedName / LimitedTime(YYYYMMDD) / PassCheckUUID / ObjUUID /
// ClientNum / Vip / NotTest。
//
// PassCheckUUID=true 表示跳过机器码校验（跨机可用的授权）；
// false 时要求 ObjUUID 与本机 machine-id 一致。
package lic

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// Info 对应原程序的 AppLicenseInfo（re2src/src/Ay6PZq3/Ay6PZq3.go）。
type Info struct {
	AuthorizedName string `json:"AuthorizedName"`
	LimitedTime    string `json:"LimitedTime"`
	PassCheckUUID  bool   `json:"PassCheckUUID"`
	ObjUUID        string `json:"ObjUUID"`
	ClientNum      int    `json:"ClientNum"`
	Vip            bool   `json:"Vip"`
	NotTest        bool   `json:"NotTest"`
}

// Version 参与密钥派生，改动会与 4.9.3 的授权码不兼容。
const Version = "4.9.3"

// defaultMachineID 是官方构建在没有任何 machine-id 文件时使用的固定机器码。
// 依据：官方激活码只能用它解出明文，而容器内（无 /etc/machine-id）原程序同样验签通过。
const defaultMachineID = "6h2pVOuJc0L12oVwYqDqQfBJuzrBZ8iV"

// MachineID 读取本机 machine-id；与原程序一致，回落到 dbus 路径。
func MachineID() (string, error) {
	for _, p := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		b, err := os.ReadFile(p)
		if err == nil {
			s := strings.TrimSpace(string(b))
			if s != "" {
				return s, nil
			}
		}
	}
	return defaultMachineID, nil
}

func deriveKey(machineID string) []byte {
	sum := md5.Sum([]byte(machineID + Version))
	return []byte(hex.EncodeToString(sum[:]))
}

// Decode 解出授权明文（不做校验）。
func Decode(machineID, licence string) (*Info, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(licence))
	if err != nil {
		return nil, fmt.Errorf("license 不是合法 base64: %w", err)
	}
	if len(raw) == 0 || len(raw)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("license 长度非法: %d", len(raw))
	}
	key := deriveKey(machineID)
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(raw))
	cipher.NewCBCDecrypter(blk, key[:aes.BlockSize]).CryptBlocks(out, raw)
	out = pkcs7Trim(out)
	var info Info
	if err := json.Unmarshal(out, &info); err != nil {
		return nil, fmt.Errorf("license 内容不是 JSON: %w", err)
	}
	return &info, nil
}

// Encode 生成授权码（keygen 用，语义与官方签发一致）。
func Encode(machineID string, info Info) (string, error) {
	body, err := json.Marshal(info)
	if err != nil {
		return "", err
	}
	key := deriveKey(machineID)
	blk, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	body = pkcs7Pad(body, aes.BlockSize)
	out := make([]byte, len(body))
	cipher.NewCBCEncrypter(blk, key[:aes.BlockSize]).CryptBlocks(out, body)
	return base64.StdEncoding.EncodeToString(out), nil
}

// 与原程序一致的三条错误文案，便于对照日志。
var (
	ErrInvalid = fmt.Errorf("License Invalid")
	ErrMachine = fmt.Errorf("License Machine ID Invalid")
	ErrExpired = fmt.Errorf("The License has expired!")
)

// Check 校验授权：机器码 + 有效期。成功返回 Info。
func Check(machineID, licence string, now time.Time) (*Info, error) {
	info, err := Decode(machineID, licence)
	if err != nil {
		return nil, ErrInvalid
	}
	if !info.PassCheckUUID {
		if info.ObjUUID == "" || info.ObjUUID != machineID {
			return nil, ErrMachine
		}
	}
	if len(info.LimitedTime) != 8 {
		return nil, ErrInvalid
	}
	exp, err := time.Parse("20060102", info.LimitedTime)
	if err != nil {
		return nil, ErrInvalid
	}
	if now.After(exp.Add(24 * time.Hour)) {
		return nil, fmt.Errorf("%w License end date:%s", ErrExpired, info.LimitedTime)
	}
	return info, nil
}

func pkcs7Pad(b []byte, n int) []byte {
	pad := n - len(b)%n
	return append(b, bytes.Repeat([]byte{byte(pad)}, pad)...)
}

func pkcs7Trim(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	n := int(b[len(b)-1])
	if n == 0 || n > aes.BlockSize || n > len(b) {
		return b
	}
	return b[:len(b)-n]
}
