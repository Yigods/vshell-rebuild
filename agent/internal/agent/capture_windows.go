//go:build windows

package agent

import (
	"errors"
	"image"
	"sync"
	"syscall"
	"unsafe"
)

var (
	user32 = syscall.NewLazyDLL("user32.dll")
	gdi32  = syscall.NewLazyDLL("gdi32.dll")

	procSetProcessDPIAware            = user32.NewProc("SetProcessDPIAware")
	procSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	procGetDC                         = user32.NewProc("GetDC")
	procReleaseDC                     = user32.NewProc("ReleaseDC")
	procGetSystemMetrics              = user32.NewProc("GetSystemMetrics")
	procCreateCompatibleDC            = gdi32.NewProc("CreateCompatibleDC")
	procCreateCompatibleBitmap        = gdi32.NewProc("CreateCompatibleBitmap")
	procSelectObject                  = gdi32.NewProc("SelectObject")
	procBitBlt                        = gdi32.NewProc("BitBlt")
	procGetDIBits                     = gdi32.NewProc("GetDIBits")
	procCreateDIBSection              = gdi32.NewProc("CreateDIBSection")
	procDeleteObject                  = gdi32.NewProc("DeleteObject")
	procDeleteDC                      = gdi32.NewProc("DeleteDC")
	procGetLogicalDrives              = syscall.NewLazyDLL("kernel32.dll").NewProc("GetLogicalDrives")
)

var dpiAwareOnce sync.Once

// ensureDPIAware 保证进程进入 DPI 感知模式（优先 PerMonitorV2），使抓屏像素与 SetCursorPos 坐标空间严格一致。
func ensureDPIAware() {
	dpiAwareOnce.Do(func() {
		if procSetProcessDpiAwarenessContext.Find() == nil {
			// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = (HANDLE)-4
			r, _, _ := procSetProcessDpiAwarenessContext.Call(uintptr(^uintptr(3)))
			if r != 0 {
				return
			}
		}
		_, _, _ = procSetProcessDPIAware.Call()
	})
}

type bitmapInfoHeader struct {
	biSize          uint32
	biWidth         int32
	biHeight        int32
	biPlanes        uint16
	biBitCount      uint16
	biCompression   uint32
	biSizeImage     uint32
	biXPelsPerMeter int32
	biYPelsPerMeter int32
	biClrUsed       uint32
	biClrImportant  uint32
}

const (
	smCxScreen = 0
	smCyScreen = 1
	srccopy    = 0x00CC0020
)

// captureScreen 通过 GDI 抓取主屏（CreateDIBSection + BitBlt，32bpp BGRA bottom-up → RGBA）。
// 使用 CreateDIBSection 直接映射内存像素缓冲而非 GetDIBits，避免部分桌面驱动/合成路径下 GetDIBits 返回 0 的问题。
func captureScreen() (image.Image, error) {
	ensureDPIAware()
	w, _, _ := procGetSystemMetrics.Call(smCxScreen)
	h, _, _ := procGetSystemMetrics.Call(smCyScreen)
	if w == 0 || h == 0 {
		return nil, errors.New("bad screen size")
	}
	hdc, _, _ := procGetDC.Call(0)
	if hdc == 0 {
		return nil, errors.New("GetDC failed")
	}
	defer procReleaseDC.Call(0, hdc)
	memdc, _, _ := procCreateCompatibleDC.Call(hdc)
	if memdc == 0 {
		return nil, errors.New("CreateCompatibleDC failed")
	}
	defer procDeleteDC.Call(memdc)

	width, height := int(w), int(h)
	bi := bitmapInfoHeader{
		biSize:        40,
		biWidth:       int32(width),
		biHeight:      int32(height), // 正高度：bottom-up 32bpp DIB
		biPlanes:      1,
		biBitCount:    32,
		biCompression: 0,
		biSizeImage:   uint32(width * height * 4),
	}
	var bitsPtr uintptr
	dib, _, _ := procCreateDIBSection.Call(hdc, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bitsPtr)), 0, 0)
	if dib == 0 || bitsPtr == 0 {
		return nil, errors.New("CreateDIBSection failed")
	}
	old, _, _ := procSelectObject.Call(memdc, dib)
	defer func() {
		procSelectObject.Call(memdc, old)
		procDeleteObject.Call(dib)
	}()

	ok, _, _ := procBitBlt.Call(memdc, 0, 0, w, h, hdc, 0, 0, srccopy|0x40000000) // SRCCOPY | CAPTUREBLT
	if ok == 0 {
		ok, _, _ = procBitBlt.Call(memdc, 0, 0, w, h, hdc, 0, 0, srccopy)
	}
	if ok == 0 {
		return nil, errors.New("BitBlt failed")
	}

	buf := unsafe.Slice((*byte)(unsafe.Pointer(bitsPtr)), width*height*4)
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	// 用 uint32 位运算做 BGRA↔RGBA 通道交换 + 行翻转，比逐字节索引快数倍且降低 CPU 占用
	for r := 0; r < height; r++ {
		dy := height - 1 - r
		srcRow := unsafe.Slice((*uint32)(unsafe.Pointer(&buf[r*width*4])), width)
		dstRow := unsafe.Slice((*uint32)(unsafe.Pointer(&img.Pix[dy*img.Stride])), width)
		for x := 0; x < width; x++ {
			v := srcRow[x]
			dstRow[x] = (v & 0xFF00FF00) | ((v >> 16) & 0x000000FF) | ((v << 16) & 0x00FF0000) | 0xFF000000
		}
	}
	return img, nil
}

// windowsDrivesString 返回以 ":" 分隔的盘符列表（如 "C:D:"），对应服务端 getdisk 的拆分格式。
func windowsDrivesString() string {
	r, _, _ := procGetLogicalDrives.Call()
	out := make([]byte, 0, 16)
	mask := uintptr(r)
	for i := 0; i < 26; i++ {
		if mask&(uintptr(1)<<uint(i)) != 0 {
			out = append(out, byte('A'+i), ':')
		}
	}
	return string(out)
}
