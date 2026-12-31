package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/json"
	"flag"
	"fmt"
	"os"
)

type cfg struct {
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

func main() {
	in := flag.String("in", "", "input template")
	out := flag.String("out", "", "output payload")
	conf := flag.String("config", "", "JSON config")
	flag.Parse()
	if *in == "" || *out == "" || *conf == "" {
		fmt.Fprintln(os.Stderr, "usage: fillcfg -in tmpl -out payload -config '{...}'")
		os.Exit(2)
	}
	var c cfg
	if err := json.Unmarshal([]byte(*conf), &c); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	js, err := json.Marshal(&c)
	if err != nil {
		panic(err)
	}
	const regionSize = 0x5000
	plain := make([]byte, regionSize-16)
	copy(plain, js)
	key := md5.Sum([]byte(c.Vkey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		panic(err)
	}
	blob := make([]byte, regionSize)
	copy(blob, key[:])
	cipher.NewCBCEncrypter(block, key[:]).CryptBlocks(blob[16:], plain)

	tmpl, err := os.ReadFile(*in)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	marker := make([]byte, regionSize)
	for i := range marker {
		marker[i] = 0x19
	}
	idx := -1
	for i := 0; i+len(marker) <= len(tmpl); i++ {
		if tmpl[i] == 0x19 && string(tmpl[i:i+len(marker)]) == string(marker) {
			idx = i
			break
		}
	}
	if idx < 0 {
		fmt.Fprintln(os.Stderr, "config region not found")
		os.Exit(1)
	}
	copy(tmpl[idx:], blob)
	if err := os.WriteFile(*out, tmpl, 0755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("patched %s -> %s (region at 0x%x, cfg %s)\n", *in, *out, idx, js)
}
