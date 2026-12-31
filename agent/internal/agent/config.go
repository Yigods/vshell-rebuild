package agent

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	_ "embed"
	"encoding/json"
	"errors"
	"strings"
)

const configRegionSize = 0x5000

//go:embed placeholder.bin
var configRegion []byte

// Config 与 VShell 4.9.3 模板配置区明文 JSON 字段一致。
type Config struct {
	Server string `json:"server"`
	Type   string `json:"type"`
	Vkey   string `json:"vkey"`
	Proxy  string `json:"proxy"`
	Salt   string `json:"salt"`
	L      bool   `json:"l"`
	E      bool   `json:"e"`
	D      int    `json:"d"`
	H      int    `json:"h"`
}

// LoadConfig 从模板的 20480B 配置区读取密文并解密。
// 配置区 = 16B MD5(vkey)（同时作为 AES-128 密钥与 CBC IV）+ AES-128-CBC(JSON 零补齐)。
func LoadConfig() (*Config, error) {
	if len(configRegion) != configRegionSize {
		return nil, errors.New("bad config region size")
	}
	key := configRegion[:16]
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, configRegionSize-16)
	cipher.NewCBCDecrypter(block, key).CryptBlocks(plain, configRegion[16:configRegionSize])
	if i := bytes.IndexByte(plain, 0); i >= 0 {
		plain = plain[:i]
	}
	js := plain
	var c Config
	if err := json.Unmarshal(js, &c); err != nil {
		return nil, err
	}
	c.Server = strings.TrimSpace(c.Server)
	c.Type = strings.ToLower(strings.TrimSpace(c.Type))
	if c.Type == "" {
		c.Type = "tcp"
	}
	if c.D <= 0 {
		c.D = 30
	}
	if c.H <= 0 {
		c.H = 10
	}
	return &c, nil
}
