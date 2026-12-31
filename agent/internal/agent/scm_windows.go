//go:build windows

package agent

import (
	"sync"
	"syscall"
	"unsafe"
)

// 纯 Win32（无 CGO、无第三方库）Windows 服务控制管理器(SCM)支持：
// 当载荷通过服务安装(VI)注册为 SERVICE_WIN32_OWN_PROCESS 服务后，由 SCM（开机自启或 net start）拉起时，
// 进程必须调用 StartServiceCtrlDispatcherW 并上报 SERVICE_RUNNING，否则 SCM 会在 30s 后报 1053 超时并终止服务。
// 普通双击/命令行直接运行时 StartServiceCtrlDispatcherW 返回 ERROR_FAILED_SERVICE_CONTROLLER_CONNECT(1063)，
// tryRunAsWindowsService 返回 false，继续按普通后台载荷运行。

var (
	scmAdvapi32                       = syscall.NewLazyDLL("advapi32.dll")
	procStartServiceCtrlDispatcherW   = scmAdvapi32.NewProc("StartServiceCtrlDispatcherW")
	procRegisterServiceCtrlHandlerExW = scmAdvapi32.NewProc("RegisterServiceCtrlHandlerExW")
	procSetServiceStatus              = scmAdvapi32.NewProc("SetServiceStatus")
)

const (
	scmServiceWin32OwnProcess = 0x00000010
	scmServiceStopped         = 0x00000001
	scmServiceRunning         = 0x00000004
	scmServiceControlStop     = 0x00000001
	scmServiceControlShutdown = 0x00000005
	scmErrorFailedToConnect   = 1063 // ERROR_FAILED_SERVICE_CONTROLLER_CONNECT
)

type scmServiceTableEntry struct {
	ServiceName *uint16
	ServiceProc uintptr
}

type scmRuntimeState struct {
	mu       sync.Mutex
	hStatus  uintptr
	stopCh   chan struct{}
	stopOnce sync.Once
}

var scmState = &scmRuntimeState{stopCh: make(chan struct{})}

func scmSetStatus(state uint32) {
	scmState.mu.Lock()
	h := scmState.hStatus
	scmState.mu.Unlock()
	if h == 0 {
		return
	}
	st := [7]uint32{
		scmServiceWin32OwnProcess, // dwServiceType
		state,                     // dwCurrentState
		1,                         // dwControlsAccepted: SERVICE_CONTROL_ACCEPT_STOP
		0,                         // dwWin32ExitCode
		0,                         // dwServiceSpecificExitCode
		0,                         // dwCheckPoint
		3000,                      // dwWaitHint (ms)
	}
	_, _, _ = procSetServiceStatus.Call(h, uintptr(unsafe.Pointer(&st[0])))
}

func scmCtrlHandler(control, eventType, eventData, context uintptr) uintptr {
	switch uint32(control) {
	case scmServiceControlStop, scmServiceControlShutdown:
		scmState.stopOnce.Do(func() { close(scmState.stopCh) })
	}
	return 0
}

var (
	scmServiceMainPtr = syscall.NewCallback(scmServiceMain)
	scmCtrlHandlerPtr = syscall.NewCallback(scmCtrlHandler)
)

func scmServiceMain(argc uint32, argv uintptr) uintptr {
	// SCM 传入 argv[0] 为实际服务名（RegisterServiceCtrlHandlerExW 必须传真实服务名，空串会注册失败）。
	var svcName *uint16
	if argc > 0 && argv != 0 {
		p0 := *(*uintptr)(unsafe.Pointer(argv))
		if p0 != 0 {
			svcName = (*uint16)(unsafe.Pointer(p0))
		}
	}
	if svcName == nil {
		svcName, _ = syscall.UTF16PtrFromString("svc")
	}
	h, _, _ := procRegisterServiceCtrlHandlerExW.Call(
		uintptr(unsafe.Pointer(svcName)),
		scmCtrlHandlerPtr,
		0,
	)
	if h != 0 {
		scmState.mu.Lock()
		scmState.hStatus = h
		scmState.mu.Unlock()
	}
	scmSetStatus(scmServiceRunning)

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		runStandalone()
	}()

	select {
	case <-scmState.stopCh:
		requestExit()
	case <-runDone:
	}
	scmSetStatus(scmServiceStopped)
	return 0
}

func tryRunAsWindowsService(runFn func()) bool {
	// runFn 为 runStandalone 的别名引用（scmServiceMain 内直接调用 runStandalone）
	_ = runFn
	namePtr, err := syscall.UTF16PtrFromString("")
	if err != nil || namePtr == nil {
		return false
	}
	tbl := [2]scmServiceTableEntry{
		{ServiceName: namePtr, ServiceProc: scmServiceMainPtr},
		{ServiceName: nil, ServiceProc: 0},
	}
	r1, _, e1 := procStartServiceCtrlDispatcherW.Call(uintptr(unsafe.Pointer(&tbl[0])))
	if r1 != 0 {
		// 服务主函数已正常跑完并退出
		return true
	}
	if errno, ok := e1.(syscall.Errno); ok && int(errno) == scmErrorFailedToConnect {
		// 非 SCM 拉起（用户直接双击或命令行运行）
		return false
	}
	// 其他错误（例如已处于 dispatcher 中）按普通模式兜底运行，避免载荷起不来
	return false
}
