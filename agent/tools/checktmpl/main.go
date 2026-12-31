package main

import (
	"bytes"
	"fmt"
	"os"
)

func main() {
	bad := false
	region := bytes.Repeat([]byte{0x19}, 0x5000)
	for _, p := range os.Args[1:] {
		b, err := os.ReadFile(p)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", p, err)
			bad = true
			continue
		}
		n := bytes.Count(b, region)
		fmt.Printf("%s: size=%d config189x20480=%d\n", p, len(b), n)
		if n != 1 {
			bad = true
		}
	}
	if bad {
		os.Exit(1)
	}
}
