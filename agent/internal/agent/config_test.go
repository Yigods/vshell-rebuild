package agent

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/json"
	"testing"
)

func TestLoadConfigFromBlob(t *testing.T) {
	var c Config
	_ = json.Unmarshal([]byte(`{"server":"1.2.3.4:9000","type":"tcp","vkey":"vk123","proxy":"","salt":"salt1","l":false,"e":false,"d":30,"h":10}`), &c)
	js, _ := json.Marshal(&c)
	plain := make([]byte, configRegionSize-16)
	copy(plain, js)
	key := md5.Sum([]byte(c.Vkey))
	block, _ := aes.NewCipher(key[:])
	blob := make([]byte, configRegionSize)
	copy(blob, key[:])
	cipher.NewCBCEncrypter(block, key[:]).CryptBlocks(blob[16:], plain)

	old := configRegion
	configRegion = blob
	defer func() { configRegion = old }()
	got, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got.Server != "1.2.3.4:9000" || got.Type != "tcp" || got.Vkey != "vk123" || got.Salt != "salt1" || got.H != 10 || got.D != 30 {
		t.Fatalf("bad config: %+v", got)
	}
}
