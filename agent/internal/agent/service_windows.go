//go:build windows

package agent

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

// 对应原版（kardianos/service）Windows 服务安装/卸载：
//   - VI: OpenSCManager(ALL_ACCESS) → CreateServiceW(OWN_PROCESS, AUTO_START, binPath=当前exe) →
//     可选 ChangeServiceConfig2W(DESCRIPTION)；非管理员时错误为 "Access is denied."；
//   - VR: OpenSCManager → OpenService(ALL_ACCESS) → DeleteService；
//   - Name 为空报 "Config.Name field is required."；成功返回 "Service Install/Remove Success"。

var (
	modAdvapi32               = syscall.NewLazyDLL("advapi32.dll")
	procOpenSCManagerW        = modAdvapi32.NewProc("OpenSCManagerW")
	procCreateServiceW        = modAdvapi32.NewProc("CreateServiceW")
	procChangeServiceConfig2W = modAdvapi32.NewProc("ChangeServiceConfig2W")
	procOpenServiceW          = modAdvapi32.NewProc("OpenServiceW")
	procDeleteService         = modAdvapi32.NewProc("DeleteService")
	procControlService        = modAdvapi32.NewProc("ControlService")
	procCloseServiceHandle    = modAdvapi32.NewProc("CloseServiceHandle")
)

const (
	scManagerAllAccess     = 0xF003F
	serviceAllAccess       = 0xF01FF
	serviceWin32OwnProcess = 0x00000010
	serviceAutoStart       = 0x00000002
	serviceErrorNormal     = 0x00000001
	serviceConfigDescr     = 1
)

type serviceDescription struct {
	lpDescription *uint16
}

func winErr(e error) error {
	if e == nil {
		return errors.New("unknown error")
	}
	if errno, ok := e.(syscall.Errno); ok {
		if errno == 0 {
			return errors.New("unknown error")
		}
		return errno
	}
	return e
}

func installService(name, desc string) (string, error) {
	if name == "" {
		return "", errors.New("Config.Name field is required.")
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	binPath := exe
	if strings.Contains(binPath, " ") {
		binPath = `"` + binPath + `"`
	}
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return "", err
	}
	displayPtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return "", err
	}
	binPtr, err := syscall.UTF16PtrFromString(binPath)
	if err != nil {
		return "", err
	}
	hscm, _, e1 := procOpenSCManagerW.Call(0, 0, scManagerAllAccess)
	if hscm == 0 {
		return "", winErr(e1)
	}
	defer procCloseServiceHandle.Call(hscm)
	hsvc, _, e2 := procCreateServiceW.Call(
		hscm,
		uintptr(unsafe.Pointer(namePtr)),
		uintptr(unsafe.Pointer(displayPtr)),
		serviceAllAccess,
		serviceWin32OwnProcess,
		serviceAutoStart,
		serviceErrorNormal,
		uintptr(unsafe.Pointer(binPtr)),
		0, 0, 0, 0, 0,
	)
	if hsvc == 0 {
		return "", winErr(e2)
	}
	defer procCloseServiceHandle.Call(hsvc)
	if desc != "" {
		dptr, derr := syscall.UTF16PtrFromString(desc)
		if derr != nil {
			return "", derr
		}
		sd := serviceDescription{lpDescription: dptr}
		r, _, e3 := procChangeServiceConfig2W.Call(hsvc, serviceConfigDescr, uintptr(unsafe.Pointer(&sd)))
		if r == 0 {
			return "", winErr(e3)
		}
	}
	return "Service Install Success", nil
}

func removeService(name, _ string) (string, error) {
	if name == "" {
		return "", errors.New("Config.Name field is required.")
	}
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return "", err
	}
	hscm, _, e1 := procOpenSCManagerW.Call(0, 0, scManagerAllAccess)
	if hscm == 0 {
		return "", winErr(e1)
	}
	defer procCloseServiceHandle.Call(hscm)
	hsvc, _, e2 := procOpenServiceW.Call(hscm, uintptr(unsafe.Pointer(namePtr)), serviceAllAccess)
	if hsvc == 0 {
		return "", winErr(e2)
	}
	defer procCloseServiceHandle.Call(hsvc)
	var svcStatus [11]uint32
	// 尽力先发送 SERVICE_CONTROL_STOP(1)（未运行时失败忽略，随后照常 DeleteService）
	_, _, _ = procControlService.Call(hsvc, 1, uintptr(unsafe.Pointer(&svcStatus[0])))
	r, _, e3 := procDeleteService.Call(hsvc)
	if r == 0 {
		return "", winErr(e3)
	}
	return "Service Remove Success", nil
}
