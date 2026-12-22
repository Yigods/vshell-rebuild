// Package logx 是实现启动日志的中转：级别过滤 + 同时写文件和 stderr。
//
// 级别沿用原程序的 log_level 语义（0 紧急 … 7 debug），默认 7 全打。
package logx

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"sync"
)

// 与 setting.conf 的 log_level 对齐。
const (
	LevelError = 3
	LevelInfo  = 6
	LevelDebug = 7
)

var (
	mu    sync.RWMutex
	level = LevelDebug
)

// Init 打开日志文件（路径为空则只写 stderr）并设置级别。
func Init(levelStr, path string) (io.Closer, error) {
	lv := LevelDebug
	if _, err := fmt.Sscanf(levelStr, "%d", &lv); err != nil || lv < 0 || lv > 7 {
		lv = LevelDebug
	}
	mu.Lock()
	level = lv
	mu.Unlock()

	// 带上微秒：竞争条件的分析全在毫秒/微秒级（官方 conf 回 key 距 JSON 29ms、
	// main 与 chan 相隔 90ms、ping 应答 0.1ms 等），秒级时间戳根本看不出来。
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	if path == "" {
		log.SetOutput(os.Stderr)
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	// 文件日志按大小轮转：默认 50MB，保留 3 个历史文件，可用环境变量 VSLOGROTATE_MB
	// / VSLOGROTATE_KEEP 调整；容器化部署也可直接用 docker json-file 轮转。
	maxMB := 50
	if v := os.Getenv("VSLOGROTATE_MB"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n > 0 {
			maxMB = n
		}
	}
	keep := 3
	if v := os.Getenv("VSLOGROTATE_KEEP"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n >= 0 {
			keep = n
		}
	}
	rw, err := newRotatingWriter(path, int64(maxMB)<<20, keep)
	if err != nil {
		return nil, err
	}
	log.SetOutput(io.MultiWriter(os.Stderr, rw))
	return rw, nil
}

// rotatingWriter 是线程安全的按大小轮转文件写入器（path → path.1 → ... → path.N）。
type rotatingWriter struct {
	mu   sync.Mutex
	path string
	max  int64
	keep int
	f    *os.File
	size int64
}

func newRotatingWriter(path string, max int64, keep int) (*rotatingWriter, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	st, _ := f.Stat()
	var sz int64
	if st != nil {
		sz = st.Size()
	}
	return &rotatingWriter{path: path, max: max, keep: keep, f: f, size: sz}, nil
}

func (w *rotatingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return 0, os.ErrClosed
	}
	if w.max > 0 && w.size+int64(len(p)) > w.max {
		_ = w.f.Close()
		if w.keep > 0 {
			for i := w.keep; i >= 1; i-- {
				old := w.path + "." + strconv.Itoa(i)
				if i == w.keep {
					_ = os.Remove(old)
				}
				prev := w.path + "." + strconv.Itoa(i-1)
				if i == 1 {
					prev = w.path
				}
				_ = os.Rename(prev, old)
			}
			// 若 keep==0 直接截断重建
			f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return 0, err
			}
			w.f, w.size = f, 0
		} else {
			f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return 0, err
			}
			w.f, w.size = f, 0
		}
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *rotatingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

// Enabled 判断某级别是否输出。
func Enabled(lv int) bool {
	mu.RLock()
	defer mu.RUnlock()
	return lv <= level
}

// Infof 普通信息。
func Infof(format string, args ...any) {
	if Enabled(LevelInfo) {
		log.Printf("[I] "+format, args...)
	}
}

// Warnf 警告。
func Warnf(format string, args ...any) {
	if Enabled(LevelInfo) {
		log.Printf("[W] "+format, args...)
	}
}

// Errorf 错误。
func Errorf(format string, args ...any) {
	if Enabled(LevelError) {
		log.Printf("[E] "+format, args...)
	}
}

// Debugf 调试。
func Debugf(format string, args ...any) {
	if Enabled(LevelDebug) {
		log.Printf("[D] "+format, args...)
	}
}
