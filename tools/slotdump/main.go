package main

import (
	"crypto/aes"
	"crypto/cipher"
	"fmt"
	"os"

	"vshell/rebuild/internal/dl"
)

func main() {
	for _, f := range os.Args[1:] {
		data, err := os.ReadFile(f)
		if err != nil {
			panic(err)
		}
		off, err := dl.Locate(data, 0)
		if err != nil {
			fmt.Printf("%s: %v\n", f, err)
			continue
		}
		key := data[off : off+dl.Header]
		block, _ := aes.NewCipher(key)
		pt := make([]byte, dl.CtSize)
		cipher.NewCBCDecrypter(block, key).CryptBlocks(pt, data[off+dl.Header:off+dl.SlotSize])
		end := len(pt)
		for i, b := range pt {
			if b == 0 {
				end = i
				break
			}
		}
		fmt.Printf("%s slot@%#x key=%x\n  %s\n", f, off, key, pt[:end])
	}
}
