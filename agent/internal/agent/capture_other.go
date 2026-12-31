//go:build !windows && !linux && !darwin

package agent

import "image"

// captureScreen 在尚未适配的平台（darwin 等）暂返回不支持。
func captureScreen() (image.Image, error) {
	return nil, errScreenUnsupported
}
