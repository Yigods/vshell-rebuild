package agent

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"strings"
	"sync"
	"time"
)

// screenInterval 屏幕监控检测间隔（约 5fps 检测频率，画面无变化时跳过编码发送降低带宽/CPU）。
const screenInterval = 200 * time.Millisecond

func jpegQuality(q string) int {
	switch strings.ToLower(strings.TrimSpace(q)) {
	case "big", "high":
		return 85
	case "small", "low":
		return 50
	default:
		return 70
	}
}

// encodeScreenJPEG 把抓到的屏幕编码成 JPEG。
func encodeScreenJPEG(img image.Image, q string) ([]byte, error) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: jpegQuality(q)}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// screenshotBase64 处理 RPC "S"：抓屏 → JPEG → base64（服务端直接落盘并按 base64 回传）。
func screenshotBase64(quality string) ([]byte, error) {
	img, err := captureScreen()
	if err != nil {
		return nil, err
	}
	jpg, err := encodeScreenJPEG(img, quality)
	if err != nil {
		return nil, err
	}
	return []byte(base64.StdEncoding.EncodeToString(jpg)), nil
}

// screenFrameGzip 把一帧 JPEG 封装为独立 gzip member（前端每条 WS 消息单独 pako.inflate）。
// 使用 BestSpeed：JPEG 本身已压缩，默认级别几乎不缩小体积却白白消耗 CPU。
func screenFrameGzip(jpg []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(jpg); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// sampleScreenHash 快速抽样计算画面指纹（每 16 像素抽样 1 点，耗时 <1ms），用于静止画面跳帧。
func sampleScreenHash(im image.Image) uint64 {
	rgba, ok := im.(*image.RGBA)
	if !ok || rgba == nil {
		return uint64(time.Now().UnixNano())
	}
	const prime = 1099511628211
	const offset = 14695981039346656037
	h := uint64(offset)
	pix := rgba.Pix
	stride := rgba.Stride
	for y := 0; y < len(pix); y += stride * 8 {
		row := pix[y : y+stride]
		for x := 0; x+4 <= len(row); x += 64 {
			v := uint32(row[x]) | uint32(row[x+1])<<8 | uint32(row[x+2])<<16 | uint32(row[x+3])<<24
			h ^= uint64(v)
			h *= prime
		}
	}
	return h
}

// handleScreenRaw 处理屏幕监控 raw 流：抓屏推流 + 并发接收键鼠控制。
// 稳定性设计：
//   - 偶发抓屏失败（UAC 弹窗、切桌面等）不立即断流，按退避重试，连续失败超 45 秒才结束；
//   - 画面静止时跳帧降带宽，画面变化立即恢复推送（最长 3 秒保底一帧维持画面活性）；
//   - 流结束/断开时强制释放所有仍按住的鼠标键，防止目标机左键卡死。
func handleScreenRaw(st *muxStream, quality string) {
	defer releaseHeldScreenInputs()

	var once sync.Once
	done := make(chan struct{})
	stop := func() { once.Do(func() { close(done) }) }

	go func() {
		defer stop()
		var failStart time.Time
		var lastHash uint64
		var lastSent time.Time
		sentOnce := false

		for {
			select {
			case <-done:
				return
			default:
			}

			img, err := captureScreen()
			if err != nil {
				if failStart.IsZero() {
					failStart = time.Now()
				} else if time.Since(failStart) > 45*time.Second {
					dbg("screen capture persistent failure >45s, closing stream: %v", err)
					return
				}
				select {
				case <-done:
					return
				case <-time.After(300 * time.Millisecond):
					continue
				}
			}
			failStart = time.Time{}

			h := sampleScreenHash(img)
			now := time.Now()
			// 画面未变化且距上次发送不足 3 秒：跳过编码与发送，显著降低 CPU/带宽占用
			if sentOnce && h == lastHash && now.Sub(lastSent) < 3*time.Second {
				select {
				case <-done:
					return
				case <-time.After(screenInterval):
					continue
				}
			}

			jpg, err := encodeScreenJPEG(img, quality)
			if err != nil {
				time.Sleep(screenInterval)
				continue
			}
			frame, err := screenFrameGzip(jpg)
			if err != nil {
				time.Sleep(screenInterval)
				continue
			}
			if err := st.writeRawStream(frame); err != nil {
				return
			}
			lastHash = h
			lastSent = time.Now()
			sentOnce = true

			select {
			case <-done:
				return
			case <-time.After(screenInterval):
			}
		}
	}()

	// 读取控制通道（鼠标/键盘 JSON），直到流 EOF 或收到前端离开 type=10。
	if err := readScreenControls(st); err != nil && !errors.Is(err, io.EOF) {
		dbg("screen control loop end: %v", err)
	}
	stop()
}

var errScreenUnsupported = errors.New("screen capture not supported on this platform")
