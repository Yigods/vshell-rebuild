package main

import (
	"syscall"
	"time"
)

func main() {
	syscall.MustLoadDLL("tcp_windows_amd64.dll")
	for {
		time.Sleep(time.Hour * 1)
	}
}
