//go:build linux

package agent

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// captureScreen 通过 X11 协议（GetImage ZPixmap）抓取根窗口。
// 依赖 DISPLAY；无 X11 / 无授权时返回错误（无头服务器没有可抓取的屏幕）。
func captureScreen() (image.Image, error) {
	dpy := os.Getenv("DISPLAY")
	if dpy == "" {
		return nil, errors.New("no DISPLAY")
	}
	host, dnum, err := parseDisplay(dpy)
	if err != nil {
		return nil, err
	}
	conn, err := dialX11(host, dnum)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	body, err := x11Handshake(conn, dnum)
	if err != nil {
		return nil, err
	}
	s, err := x11ParseSetup(body)
	if err != nil {
		return nil, err
	}
	return x11GetImage(conn, s)
}

func parseDisplay(dpy string) (host, num string, err error) {
	i := strings.LastIndex(dpy, ":")
	if i < 0 {
		return "", "", fmt.Errorf("bad DISPLAY %q", dpy)
	}
	host = dpy[:i]
	rest := dpy[i+1:]
	if j := strings.Index(rest, "."); j >= 0 {
		rest = rest[:j]
	}
	if rest == "" {
		return "", "", fmt.Errorf("bad DISPLAY %q", dpy)
	}
	return host, rest, nil
}

func dialX11(host, dnum string) (net.Conn, error) {
	if host == "" || host == "unix" {
		path := filepath.Join("/tmp/.X11-unix", "X"+dnum)
		if c, err := net.DialTimeout("unix", path, 3*time.Second); err == nil {
			return c, nil
		}
		// X11 在 Linux 上也常用抽象命名空间 socket（@/tmp/.X11-unix/X0）
		return net.DialTimeout("unix", "@"+path, 3*time.Second)
	}
	port, err := strconv.Atoi(dnum)
	if err != nil || port < 0 {
		return nil, fmt.Errorf("bad display number %q", dnum)
	}
	return net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(6000+port)), 3*time.Second)
}

type x11Auth struct {
	name string
	data []byte
}

// readX11Auth 从 Xauthority 里找当前 display 的 MIT-MAGIC-COOKIE-1。
// 格式：family(u16 BE) + 4 个 length-prefixed field（address / display / name / data）。
func readX11Auth(dnum string) *x11Auth {
	path := os.Getenv("XAUTHORITY")
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".Xauthority")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	off := 0
	field := func() ([]byte, bool) {
		if off+2 > len(b) {
			return nil, false
		}
		n := int(binary.BigEndian.Uint16(b[off:]))
		off += 2
		if off+n > len(b) {
			return nil, false
		}
		v := b[off : off+n]
		off += n
		return v, true
	}
	var fallback *x11Auth
	for off+2 <= len(b) {
		off += 2                   // family
		if _, ok := field(); !ok { // address
			break
		}
		disp, ok := field()
		if !ok {
			break
		}
		name, ok := field()
		if !ok {
			break
		}
		data, ok := field()
		if !ok {
			break
		}
		if string(name) != "MIT-MAGIC-COOKIE-1" {
			continue
		}
		if string(disp) == dnum {
			return &x11Auth{name: "MIT-MAGIC-COOKIE-1", data: data}
		}
		if len(disp) == 0 && fallback == nil {
			fallback = &x11Auth{name: "MIT-MAGIC-COOKIE-1", data: data}
		}
	}
	return fallback
}

// x11Handshake 发送 Setup 请求并返回 setup 主体的剩余字节（已去掉 8 字节头）。
func x11Handshake(conn net.Conn, dnum string) ([]byte, error) {
	auth := readX11Auth(dnum)
	var name, data []byte
	if auth != nil {
		name, data = []byte(auth.name), auth.data
	}
	var buf bytes.Buffer
	buf.WriteByte('l') // LSB first
	buf.WriteByte(0)
	buf.Write([]byte{11, 0, 0, 0}) // protocol 11.0
	var t [2]byte
	binary.LittleEndian.PutUint16(t[:], uint16(len(name)))
	buf.Write(t[:])
	binary.LittleEndian.PutUint16(t[:], uint16(len(data)))
	buf.Write(t[:])
	buf.Write([]byte{0, 0})
	buf.Write(name)
	for buf.Len()%4 != 0 {
		buf.WriteByte(0)
	}
	buf.Write(data)
	for buf.Len()%4 != 0 {
		buf.WriteByte(0)
	}
	if _, err := conn.Write(buf.Bytes()); err != nil {
		return nil, err
	}
	var head [8]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return nil, err
	}
	switch head[0] {
	case 1:
	case 0:
		return nil, errors.New("X11 authentication failed")
	default:
		return nil, fmt.Errorf("X11 handshake status %d", head[0])
	}
	addLen := int(binary.LittleEndian.Uint16(head[6:8]))
	body := make([]byte, addLen*4)
	if _, err := io.ReadFull(conn, body); err != nil {
		return nil, err
	}
	return body, nil
}

type x11Screen struct {
	root      uint32
	width     int
	height    int
	byteOrder byte
	scanPad   int // bits
	bpp       int
	visual    uint32
}

func x11ParseSetup(body []byte) (*x11Screen, error) {
	if len(body) < 32 {
		return nil, errors.New("short X11 setup")
	}
	le := binary.LittleEndian
	vendorLen := int(le.Uint16(body[16:18]))
	numScreens := int(body[20])
	numFormats := int(body[21])
	byteOrder := body[22]
	scanPad := int(body[24])
	off := 32
	off += (vendorLen + 3) &^ 3
	if off+numFormats*8 > len(body) {
		return nil, errors.New("short X11 formats")
	}
	bppByDepth := map[byte]int{}
	for i := 0; i < numFormats; i++ {
		f := body[off+i*8:]
		bppByDepth[f[0]] = int(f[1])
	}
	off += numFormats * 8
	if numScreens < 1 || off+40 > len(body) {
		return nil, errors.New("no X11 screen")
	}
	sc := body[off:]
	root := le.Uint32(sc[0:4])
	width := int(le.Uint16(sc[20:22]))
	height := int(le.Uint16(sc[22:24]))
	rootVisual := le.Uint32(sc[32:36])
	depth := sc[38]
	if width <= 0 || height <= 0 {
		return nil, errors.New("bad X11 screen size")
	}
	bpp := bppByDepth[depth]
	if bpp == 0 {
		switch depth {
		case 24, 32:
			bpp = 32
		case 15, 16:
			bpp = 16
		default:
			bpp = int(depth)
		}
	}
	return &x11Screen{root: root, width: width, height: height, byteOrder: byteOrder, scanPad: scanPad, bpp: bpp, visual: rootVisual}, nil
}

func x11GetImage(conn net.Conn, s *x11Screen) (image.Image, error) {
	var req [20]byte
	req[0] = 73 // GetImage
	req[1] = 2  // ZPixmap
	binary.LittleEndian.PutUint16(req[2:4], 5)
	binary.LittleEndian.PutUint32(req[4:8], s.root)
	binary.LittleEndian.PutUint16(req[8:10], 0)
	binary.LittleEndian.PutUint16(req[10:12], 0)
	binary.LittleEndian.PutUint16(req[12:14], uint16(s.width))
	binary.LittleEndian.PutUint16(req[14:16], uint16(s.height))
	binary.LittleEndian.PutUint32(req[16:20], 0xffffffff)
	if _, err := conn.Write(req[:]); err != nil {
		return nil, err
	}
	var head [32]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return nil, err
	}
	if head[0] != 1 {
		return nil, fmt.Errorf("X11 GetImage error code %d", head[1])
	}
	length := int(binary.LittleEndian.Uint32(head[4:8])) * 4
	if length <= 0 {
		return nil, errors.New("empty X11 image")
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(conn, data); err != nil {
		return nil, err
	}
	w, h := s.width, s.height
	rowBits := w * s.bpp
	pad := s.scanPad
	if pad == 0 {
		pad = 32
	}
	stride := ((rowBits + pad - 1) / pad) * pad / 8
	if len(data) < stride*h {
		return nil, fmt.Errorf("short X11 image %d < %d", len(data), stride*h)
	}
	if debugLog {
		dbg("x11 capture %dx%d root=%d bpp=%d byteOrder=%d stride=%d", w, h, s.root, s.bpp, s.byteOrder, stride)
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	switch s.bpp {
	case 32:
		for y := 0; y < h; y++ {
			src := data[y*stride:]
			dst := img.Pix[y*img.Stride:]
			for x := 0; x < w; x++ {
				var r, g, b byte
				if s.byteOrder == 0 {
					b, g, r = src[x*4], src[x*4+1], src[x*4+2]
				} else {
					r, g, b = src[x*4+1], src[x*4+2], src[x*4+3]
				}
				d := dst[x*4:]
				d[0], d[1], d[2], d[3] = r, g, b, 255
			}
		}
	case 16:
		for y := 0; y < h; y++ {
			src := data[y*stride:]
			dst := img.Pix[y*img.Stride:]
			for x := 0; x < w; x++ {
				var v uint16
				if s.byteOrder == 0 {
					v = binary.LittleEndian.Uint16(src[x*2:])
				} else {
					v = binary.BigEndian.Uint16(src[x*2:])
				}
				r5, g6, b5 := (v>>11)&0x1f, (v>>5)&0x3f, v&0x1f
				d := dst[x*4:]
				d[0], d[1], d[2], d[3] = byte(r5<<3|r5>>2), byte(g6<<2|g6>>4), byte(b5<<3|b5>>2), 255
			}
		}
	case 24:
		for y := 0; y < h; y++ {
			src := data[y*stride:]
			dst := img.Pix[y*img.Stride:]
			for x := 0; x < w; x++ {
				var r, g, b byte
				if s.byteOrder == 0 {
					b, g, r = src[x*3], src[x*3+1], src[x*3+2]
				} else {
					r, g, b = src[x*3], src[x*3+1], src[x*3+2]
				}
				d := dst[x*4:]
				d[0], d[1], d[2], d[3] = r, g, b, 255
			}
		}
	default:
		return nil, fmt.Errorf("unsupported X11 bpp %d", s.bpp)
	}
	return img, nil
}
