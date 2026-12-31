//go:build darwin

package agent

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"image"
	_ "image/png"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// captureScreen macOS 截屏：调用系统自带 screencapture -x（静默无快门声）写入临时隐藏文件，
// 解码后立即删除临时文件。无需额外第三方工具；需系统授予“屏幕录制”权限。
func captureScreen() (image.Image, error) {
	var rb [6]byte
	_, _ = rand.Read(rb[:])
	tmp := filepath.Join(os.TempDir(), ".cache_pic_"+hex.EncodeToString(rb[:])+".png")
	_ = os.Remove(tmp)
	defer func() {
		_ = os.Remove(tmp)
	}()

	cmd := exec.Command("/usr/sbin/screencapture", "-x", tmp)
	cmd.Stdout = nil
	cmd.Stderr = nil
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return nil, errors.New("screencapture failed (check Screen Recording permission)")
		}
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		return nil, errors.New("screencapture timeout")
	}

	f, err := os.Open(tmp)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		return nil, err
	}
	return img, nil
}
