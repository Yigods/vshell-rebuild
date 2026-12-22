// cfgdump：把客户端载荷（core/stageless）里的配置槽解出来打印，用来和官方载荷对拍。
//
//	go run ./tools/cfgdump /tmp/c-ofs3.bin
package main

import (
	"fmt"
	"os"

	"vshell/rebuild/internal/dl"
)

func main() {
	for _, p := range os.Args[1:] {
		data, err := os.ReadFile(p)
		if err != nil {
			fmt.Println(p, "read:", err)
			continue
		}
		cfg, off, err := dl.Read(data, 0)
		if err != nil {
			fmt.Println(p, "read cfg:", err)
			continue
		}
		fmt.Printf("%s slot=0x%x %+v\n", p, off, cfg)
	}
}
