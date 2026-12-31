//go:build linux && proto_ebpf

// 纯 Go（零 CGO、零第三方库）eBPF 加载器：解析 clang -target bpfel 产出的 .o，
// 创建 BPF map、做 R_BPF_64_64 map fd 重定位、BPF_PROG_LOAD 加载 XDP 程序，
// 再通过 rtnetlink RTM_NEWLINK / IFLA_XDP 将 XDP 挂到网络接口（generic SKB 模式优先）。
package agent

import (
	"bytes"
	"debug/elf"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

//go:embed knock.bpf.o
var knockBPFObj []byte

const (
	bpfCmdMapCreate     = 0
	bpfCmdMapUpdateElem = 2
	bpfCmdProgLoad      = 5
	bpfProgTypeXDP      = 6
	bpfMapTypeHash      = 2
	iflaXDP             = 43
	iflaXDPFD           = 1
	iflaXDPFlags        = 3
	xdpFlagsSkbMode     = 1 << 1
	rtmNewlink          = 16
	nlmFRequest         = 1
	nlmFAck             = 4
	nlmsgError          = 2
	nlaFNested          = 0x8000
)

// 持有 fd 引用，确保进程生命周期内内核 XDP 程序与 map 不被释放。
var ebpfHeldFDs []int

func bpfTrapNumber() uintptr {
	switch runtime.GOARCH {
	case "amd64":
		return 321
	case "arm64":
		return 280
	case "386":
		return 357
	case "arm":
		return 386
	default:
		return 321
	}
}

func bpfCall(cmd int, attr []byte) (int, error) {
	r1, _, e1 := syscall.Syscall(bpfTrapNumber(), uintptr(cmd), uintptr(unsafe.Pointer(&attr[0])), uintptr(len(attr)))
	if e1 != 0 {
		return -1, e1
	}
	return int(r1), nil
}

func putU32(b []byte, off int, v uint32) { binary.LittleEndian.PutUint32(b[off:off+4], v) }
func putU64(b []byte, off int, v uint64) { binary.LittleEndian.PutUint64(b[off:off+8], v) }

func createBPFMap(typ, keySz, valSz, maxEntries uint32) (int, error) {
	attr := make([]byte, 32)
	putU32(attr, 0, typ)
	putU32(attr, 4, keySz)
	putU32(attr, 8, valSz)
	putU32(attr, 12, maxEntries)
	return bpfCall(bpfCmdMapCreate, attr)
}

func updateBPFMapElem(fd int, key, val []byte) error {
	attr := make([]byte, 32)
	putU32(attr, 0, uint32(fd))
	putU64(attr, 8, uint64(uintptr(unsafe.Pointer(&key[0]))))
	putU64(attr, 16, uint64(uintptr(unsafe.Pointer(&val[0]))))
	_, err := bpfCall(bpfCmdMapUpdateElem, attr)
	runtime.KeepAlive(key)
	runtime.KeepAlive(val)
	return err
}

func loadXDPProg(code []byte) (int, error) {
	lic := append([]byte("GPL"), 0)
	for _, logLevel := range []uint32{1, 0} {
		logBuf := make([]byte, 65536)
		attr := make([]byte, 144)
		putU32(attr, 0, bpfProgTypeXDP)
		putU32(attr, 4, uint32(len(code)/8))
		putU64(attr, 8, uint64(uintptr(unsafe.Pointer(&code[0]))))
		putU64(attr, 16, uint64(uintptr(unsafe.Pointer(&lic[0]))))
		putU32(attr, 24, logLevel)
		if logLevel != 0 {
			putU32(attr, 28, uint32(len(logBuf)))
			putU64(attr, 32, uint64(uintptr(unsafe.Pointer(&logBuf[0]))))
		}
		copy(attr[48:64], "xdp_ingress")
		fd, err := bpfCall(bpfCmdProgLoad, attr)
		runtime.KeepAlive(code)
		runtime.KeepAlive(lic)
		runtime.KeepAlive(logBuf)
		if err == nil {
			return fd, nil
		}
		if logLevel == 1 {
			if n := bytes.IndexByte(logBuf, 0); n > 0 {
				msg := string(logBuf[:n])
				if len(msg) > 300 {
					msg = msg[len(msg)-300:]
				}
				lastLogMsg = msg
			}
			continue
		}
		if lastLogMsg != "" {
			return -1, fmt.Errorf("%w (verifier: %s)", err, lastLogMsg)
		}
		return -1, err
	}
	return -1, errors.New("bpf prog load failed")
}

var lastLogMsg string

func loadBPFObject(port uint32) (int, map[string]int, error) {
	f, err := elf.NewFile(bytes.NewReader(knockBPFObj))
	if err != nil {
		return -1, nil, err
	}
	defer f.Close()

	// 1. 按符号定位 maps 段内各 map 定义并创建（跳过 SHN_UNDEF 与 SHN_ABS 等 >=0xff00 特殊段号）
	mapFDs := make(map[string]int)
	symtabData, symtabEntsize, symtabLink := []byte(nil), 24, -1
	for _, s := range f.Sections {
		if s.Type == elf.SHT_SYMTAB {
			symtabData, _ = s.Data()
			if s.Entsize != 0 {
				symtabEntsize = int(s.Entsize)
			}
			symtabLink = int(s.Link)
			break
		}
	}
	for _, s := range f.Sections {
		if s.Type != elf.SHT_SYMTAB || symtabLink < 0 {
			continue
		}
		strData, serr := f.Sections[symtabLink].Data()
		if serr != nil {
			continue
		}
		n := len(symtabData) / symtabEntsize
		for i := 1; i < n; i++ {
			off := i * symtabEntsize
			stName := binary.LittleEndian.Uint32(symtabData[off : off+4])
			stValue := binary.LittleEndian.Uint64(symtabData[off+8 : off+16])
			stShndx := binary.LittleEndian.Uint16(symtabData[off+6 : off+8])
			if stShndx == 0 || stShndx >= 0xff00 || int(stName) >= len(strData) || stShndx >= uint16(len(f.Sections)) {
				continue
			}
			name := string(strData[stName : int(stName)+byteNameLen(strData[stName:])])
			sec := f.Sections[stShndx]
			if sec == nil || sec.Name != "maps" || sec.Type != elf.SHT_PROGBITS {
				continue
			}
			data, err := sec.Data()
			if err != nil || int(stValue)+20 > len(data) {
				continue
			}
			d := data[int(stValue) : int(stValue)+20]
			mtype := binary.LittleEndian.Uint32(d[0:4])
			ksz := binary.LittleEndian.Uint32(d[4:8])
			vsz := binary.LittleEndian.Uint32(d[8:12])
			mx := binary.LittleEndian.Uint32(d[12:16])
			fd, err := createBPFMap(mtype, ksz, vsz, mx)
			if err != nil {
				return -1, nil, fmt.Errorf("create map %s: %w", name, err)
			}
			mapFDs[name] = fd
			ebpfHeldFDs = append(ebpfHeldFDs, fd)
		}
	}

	// 写入受保护端口到 cfg_map[0]
	if cfgFD, ok := mapFDs["cfg_map"]; ok {
		k := make([]byte, 4)
		v := make([]byte, 4)
		putU32(v, 0, port)
		if err := updateBPFMapElem(cfgFD, k, v); err != nil {
			return -1, nil, fmt.Errorf("set cfg_map port: %w", err)
		}
	}

	// 2. 找 SEC("xdp") 程序段并处理 map fd 重定位
	progIdx := -1
	var progData []byte
	for i, sec := range f.Sections {
		if sec.Name == "xdp" && sec.Type == elf.SHT_PROGBITS {
			progIdx = i
			progData, err = sec.Data()
			if err != nil {
				return -1, nil, err
			}
			break
		}
	}
	if progIdx < 0 || len(progData) == 0 {
		return -1, nil, errors.New("xdp program section not found")
	}
	code := append([]byte(nil), progData...)
	for _, rsec := range f.Sections {
		if (rsec.Type == elf.SHT_REL || rsec.Type == elf.SHT_RELA) && int(rsec.Info) == progIdx {
			rd, err := rsec.Data()
			if err != nil {
				continue
			}
			esz := int(rsec.Entsize)
			if esz == 0 {
				if rsec.Type == elf.SHT_RELA {
					esz = 24
				} else {
					esz = 16
				}
			}
			for off := 0; off+16 <= len(rd); off += esz {
				rOffset := binary.LittleEndian.Uint64(rd[off : off+8])
				rInfo := binary.LittleEndian.Uint64(rd[off+8 : off+16])
				symIdx := int(rInfo >> 32)
				if symIdx <= 0 || symtabEntsize <= 0 || (symIdx+1)*symtabEntsize > len(symtabData) {
					continue
				}
				// 直接按 .symtab 原始符号表索引解析名称（避免 f.Symbols() 跳过 0 号导致下标错位）
				soff := symIdx * symtabEntsize
				stName := binary.LittleEndian.Uint32(symtabData[soff : soff+4])
				var name string
				for _, s := range f.Sections {
					if s.Type == elf.SHT_SYMTAB && s.Entsize == uint64(symtabEntsize) {
						if strData, serr := f.Sections[s.Link].Data(); serr == nil && int(stName) < len(strData) {
							name = string(strData[stName : int(stName)+byteNameLen(strData[stName:])])
						}
						break
					}
				}
				fd, ok := mapFDs[name]
				if !ok {
					continue
				}
				ii := int(rOffset / 8)
				if ii < 0 || (ii+1)*8 > len(code) {
					continue
				}
				// LDDW 伪指令：src_reg = BPF_PSEUDO_MAP_FD(1)，imm = map fd，下一指令清零
				code[ii*8+1] = (code[ii*8+1] & 0x0f) | 0x10
				putU32(code, ii*8+4, uint32(fd))
				for b := 0; b < 8; b++ {
					code[(ii+1)*8+b] = 0
				}
			}
		}
	}

	pfd, err := loadXDPProg(code)
	if err != nil {
		return -1, nil, err
	}
	ebpfHeldFDs = append(ebpfHeldFDs, pfd)
	return pfd, mapFDs, nil
}

func nlAttr(attrType uint16, payload []byte) []byte {
	l := 4 + len(payload)
	out := make([]byte, (l+3)&^3)
	putU32(out, 0, uint32(l)) // 低 16 位 len、高 16 位 type 按小端恰好等价两个 u16
	binary.LittleEndian.PutUint16(out[0:2], uint16(l))
	binary.LittleEndian.PutUint16(out[2:4], attrType)
	copy(out[4:], payload)
	return out
}

func attachXDPNetlink(ifindex, progFD int, flags uint32) error {
	// 内层 IFLA_XDP 属性：FD + FLAGS
	inner := append(nlAttr(iflaXDPFD, u32bytes(uint32(progFD))), nlAttr(iflaXDPFlags, u32bytes(flags))...)
	outer := nlAttr(iflaXDP|nlaFNested, inner)

	msg := make([]byte, 16+16)
	binary.LittleEndian.PutUint16(msg[4:6], rtmNewlink)
	binary.LittleEndian.PutUint16(msg[6:8], nlmFRequest|nlmFAck)
	binary.LittleEndian.PutUint32(msg[8:12], 1)
	// ifinfomsg 在偏移 16：family/pad/type(4B) + index(4B) + flags(4B) + change(4B)
	binary.LittleEndian.PutUint32(msg[20:24], uint32(ifindex))
	msg = append(msg, outer...)
	binary.LittleEndian.PutUint32(msg[0:4], uint32(len(msg)))

	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return err
	}
	dst := &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}
	if err := syscall.Sendto(fd, msg, 0, dst); err != nil {
		return err
	}
	rbuf := make([]byte, 8192)
	for {
		n, _, err := syscall.Recvfrom(fd, rbuf, 0)
		if err != nil {
			return err
		}
		data := rbuf[:n]
		for len(data) >= 16 {
			mlen := int(binary.LittleEndian.Uint32(data[0:4]))
			mtype := binary.LittleEndian.Uint16(data[4:6])
			if mlen < 16 || mlen > len(data) {
				break
			}
			if mtype == nlmsgError && mlen >= 20 {
				ecode := int32(binary.LittleEndian.Uint32(data[16:20]))
				if ecode == 0 {
					return nil
				}
				return syscall.Errno(-ecode)
			}
			step := (mlen + 3) &^ 3
			if step > len(data) {
				break
			}
			data = data[step:]
		}
	}
}

func byteNameLen(b []byte) int {
	for i, c := range b {
		if c == 0 {
			return i
		}
	}
	return len(b)
}

func u32bytes(v uint32) []byte {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, v)
	return b
}

// startEBPFForListen 在正向监听（l=true, e=true）启动时加载并挂载 XDP 敲门程序。
// 失败时返回错误（调用方记录日志后继续监听，保证基础正向功能可用）。
func startEBPFForListen(listenAddr string) ([]string, error) {
	port := uint32(0)
	if _, ps, err := net.SplitHostPort(listenAddr); err == nil {
		for i := 0; i < len(ps); i++ {
			port = port*10 + uint32(ps[i]-'0')
		}
	}
	pfd, _, err := loadBPFObject(port)
	if err != nil {
		return nil, err
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	// 优先非回环 UP 接口；若都失败再尝试 lo
	var ordered []net.Interface
	for _, it := range ifaces {
		if it.Flags&net.FlagUp != 0 && it.Flags&net.FlagLoopback == 0 {
			ordered = append(ordered, it)
		}
	}
	for _, it := range ifaces {
		if it.Flags&net.FlagUp != 0 && it.Flags&net.FlagLoopback != 0 {
			ordered = append(ordered, it)
		}
	}
	var attached []string
	var lastErr error
	for _, it := range ordered {
		ok := false
		for _, fl := range []uint32{xdpFlagsSkbMode, 0} {
			if err := attachXDPNetlink(it.Index, pfd, fl); err == nil {
				ok = true
				break
			} else {
				lastErr = err
			}
		}
		if ok {
			attached = append(attached, it.Name)
		}
	}
	if len(attached) == 0 {
		return nil, fmt.Errorf("attach xdp failed: %v (tried %s)", lastErr, strings.Join(ifaceNames(ordered), ","))
	}
	return attached, nil
}

func ifaceNames(ifs []net.Interface) []string {
	out := make([]string, 0, len(ifs))
	for _, i := range ifs {
		out = append(out, i.Name)
	}
	return out
}
