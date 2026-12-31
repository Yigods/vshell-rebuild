//go:build windows

package agent

// Windows 交互式终端：优先用 ConPTY（Windows 10 1809+），与原版一致：
//   - 输出为 UTF-8 + ANSI/VT 序列（前端 xterm.js 可正常处理颜色/光标/全屏程序）；
//   - 输入按 UTF-8 写入伪控制台，方向键/Ctrl-C/窗口大小等完整控制台行为；
//   - 子进程退出时主动关闭伪控制台，让输出流 EOF（终端页正常结束）。
// ConPTY 不可用时回退到管道 cmd.exe（输出为 OEM CP936/GBK，服务端自适应解码）。

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

var (
	modKernel32                = syscall.NewLazyDLL("kernel32.dll")
	procCreatePseudoConsole    = modKernel32.NewProc("CreatePseudoConsole")
	procClosePseudoConsole     = modKernel32.NewProc("ClosePseudoConsole")
	procInitProcThreadAttrList = modKernel32.NewProc("InitializeProcThreadAttributeList")
	procUpdateProcThreadAttr   = modKernel32.NewProc("UpdateProcThreadAttribute")
	procDeleteProcThreadAttr   = modKernel32.NewProc("DeleteProcThreadAttributeList")
	procCreateProcessW         = modKernel32.NewProc("CreateProcessW")
)

const (
	procThreadAttributePseudoConsole = 0x00020016
	extendedStartupInfoPresent       = 0x00080000
	createUnicodeEnvironment         = 0x00000400
	startfUseStdHandles              = 0x00000100
)

// startupInfoExW 对应 STARTUPINFOEXW（64 位布局 112 字节、32 位布局 84 字节，随 unsafe.Sizeof 自动适配）。
type startupInfoExW struct {
	Cb       uint32
	Reserved uintptr
	Desktop  uintptr
	Title    uintptr
	X, Y     uint32
	XSize    uint32
	YSize    uint32
	XChars   uint32
	YChars   uint32
	Fill     uint32
	Flags    uint32
	Show     uint16
	CbRes2   uint16
	Res2     uintptr
	StdIn    uintptr
	StdOut   uintptr
	StdErr   uintptr
	AttrList uintptr
}

// conPtyScratch 把传给系统调用的结构体/属性缓冲区固定在堆上直到调用返回。
// 不能把栈上变量的地址转成 uintptr 传给 proc.Call：进入系统调用包装时 goroutine 栈可能
// 扩容移动，预先算出的指针会失效（CreateProcessW 收到的 STARTUPINFOEX 损坏）。
type conPtyScratchT struct {
	si   *startupInfoExW
	attr []byte
}

var conPtyScratch conPtyScratchT

type conPtyShell struct {
	hpc       uintptr
	inW       syscall.Handle
	outF      *os.File
	pi        syscall.ProcessInformation
	closeOnce sync.Once
	pcOnce    sync.Once
}

func conPtyAvailable() bool {
	return procCreatePseudoConsole.Find() == nil
}

func (s *conPtyShell) Read(b []byte) (int, error) { return s.outF.Read(b) }

func (s *conPtyShell) Write(b []byte) (int, error) {
	written := 0
	for written < len(b) {
		var n uint32
		err := syscall.WriteFile(s.inW, b[written:], &n, nil)
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
		written += int(n)
	}
	return written, nil
}

// closePseudoConsole 只执行一次 ClosePseudoConsole（子进程退出监视与 Close 都会触发）。
func (s *conPtyShell) closePseudoConsole() {
	s.pcOnce.Do(func() {
		if s.hpc != 0 {
			procClosePseudoConsole.Call(s.hpc)
		}
	})
}

func (s *conPtyShell) Close() {
	s.closeOnce.Do(func() {
		s.closePseudoConsole()
		if s.pi.Process != 0 {
			_ = syscall.TerminateProcess(s.pi.Process, 1)
			_ = syscall.CloseHandle(s.pi.Process)
		}
		_ = syscall.CloseHandle(s.inW)
		if s.outF != nil {
			_ = s.outF.Close()
		}
	})
}

func startConPTY() (shellIO, error) {
	var inR, inW, outR, outW syscall.Handle
	if err := syscall.CreatePipe(&inR, &inW, nil, 0); err != nil {
		return nil, err
	}
	if err := syscall.CreatePipe(&outR, &outW, nil, 0); err != nil {
		_ = syscall.CloseHandle(inR)
		_ = syscall.CloseHandle(inW)
		return nil, err
	}
	cleanupPipes := func() {
		_ = syscall.CloseHandle(inW)
		_ = syscall.CloseHandle(outR)
	}
	var hpc uintptr
	// COORD: X=150, Y=36（与交互 PTY 默认 36x150 对齐）。返回 0 表示 S_OK。
	r1, _, e1 := procCreatePseudoConsole.Call(uintptr(150|(36<<16)), uintptr(inR), uintptr(outW), 0, uintptr(unsafe.Pointer(&hpc)))
	_ = syscall.CloseHandle(inR)
	_ = syscall.CloseHandle(outW)
	if r1 != 0 {
		cleanupPipes()
		return nil, errors.New("CreatePseudoConsole failed: " + e1.Error())
	}

	var attrSize uintptr
	procInitProcThreadAttrList.Call(0, 1, 0, uintptr(unsafe.Pointer(&attrSize)))
	if attrSize == 0 {
		cleanupPipes()
		procClosePseudoConsole.Call(hpc)
		return nil, errors.New("InitializeProcThreadAttributeList size=0")
	}
	attrBuf := make([]byte, attrSize)
	ok, _, e2 := procInitProcThreadAttrList.Call(uintptr(unsafe.Pointer(&attrBuf[0])), 1, 0, uintptr(unsafe.Pointer(&attrSize)))
	if ok == 0 {
		cleanupPipes()
		procClosePseudoConsole.Call(hpc)
		return nil, errors.New("InitializeProcThreadAttributeList failed: " + e2.Error())
	}
	ok, _, e2 = procUpdateProcThreadAttr.Call(uintptr(unsafe.Pointer(&attrBuf[0])), 0, procThreadAttributePseudoConsole, hpc, unsafe.Sizeof(hpc), 0, 0)
	if ok == 0 {
		procDeleteProcThreadAttr.Call(uintptr(unsafe.Pointer(&attrBuf[0])))
		cleanupPipes()
		procClosePseudoConsole.Call(hpc)
		return nil, errors.New("UpdateProcThreadAttribute(PSEUDOCONSOLE) failed: " + e2.Error())
	}

	si := &startupInfoExW{}
	si.Cb = uint32(unsafe.Sizeof(*si))
	// STARTF_USESTDHANDLES：不设置时 cmd 会使用继承的 std 句柄/挂到父控制台，不走伪控制台。
	si.Flags = startfUseStdHandles
	si.AttrList = uintptr(unsafe.Pointer(&attrBuf[0]))
	// 固定到堆，避免 uintptr 指向栈上变量在调用边界失效。
	conPtyScratch.si = si
	conPtyScratch.attr = attrBuf
	defer func() { conPtyScratch.si = nil; conPtyScratch.attr = nil }()

	appPath := os.Getenv("ComSpec")
	if appPath == "" {
		appPath = `C:/Windows/System32/cmd.exe`
	}
	app, err := syscall.UTF16PtrFromString(appPath)
	if err != nil {
		procDeleteProcThreadAttr.Call(uintptr(unsafe.Pointer(&attrBuf[0])))
		cleanupPipes()
		procClosePseudoConsole.Call(hpc)
		return nil, err
	}
	cmdLine, _ := syscall.UTF16PtrFromString("cmd.exe")
	var pi syscall.ProcessInformation
	ok, _, e3 := procCreateProcessW.Call(
		uintptr(unsafe.Pointer(app)), uintptr(unsafe.Pointer(cmdLine)),
		0, 0, 0,
		uintptr(extendedStartupInfoPresent|createUnicodeEnvironment),
		0, 0,
		uintptr(unsafe.Pointer(si)), uintptr(unsafe.Pointer(&pi)),
	)
	// 传给系统调用的内存必须保活到调用返回。
	runtime.KeepAlive(attrBuf)
	runtime.KeepAlive(app)
	runtime.KeepAlive(cmdLine)
	runtime.KeepAlive(si)
	procDeleteProcThreadAttr.Call(uintptr(unsafe.Pointer(&attrBuf[0])))
	if ok == 0 {
		cleanupPipes()
		procClosePseudoConsole.Call(hpc)
		return nil, errors.New("CreateProcessW(ConPTY) failed: " + e3.Error())
	}
	_ = syscall.CloseHandle(pi.Thread)
	sh := &conPtyShell{
		hpc:  hpc,
		inW:  inW,
		outF: os.NewFile(uintptr(outR), "conpty-out"),
		pi:   pi,
	}
	// 子进程退出后 ConPTY 输出管道不会自动 EOF：监视进程句柄，退出时关闭伪控制台让
	// Read 返回，否则终端流会一直挂起（用户 exit 后前端收不到关闭）。
	go func() {
		_, _ = syscall.WaitForSingleObject(pi.Process, syscall.INFINITE)
		sh.closePseudoConsole()
		_ = sh.outF.Close()
	}()
	return sh, nil
}

// ---- 管道回退（ConPTY 不可用的旧系统）----

type winPipeShell struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser
	cmd    *exec.Cmd
}

func (p *winPipeShell) Read(b []byte) (int, error)  { return p.stdout.Read(b) }
func (p *winPipeShell) Write(b []byte) (int, error) { return p.stdin.Write(b) }
func (p *winPipeShell) Close() {
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
	if p.stdout != nil {
		_ = p.stdout.Close()
	}
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
		_, _ = p.cmd.Process.Wait()
	}
}

func startPipePTY() (shellIO, error) {
	cmd := exec.Command("cmd.exe")
	hideCmd(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &winPipeShell{stdin: in, stdout: out, cmd: cmd}, nil
}

func startPTYShell() (shellIO, error) {
	if conPtyAvailable() {
		sh, err := startConPTY()
		if err == nil {
			return sh, nil
		}
		dbg("terminal: ConPTY failed (%v), fallback to pipe", err)
	}
	return startPipePTY()
}
