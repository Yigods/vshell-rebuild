//go:build windows

package agent

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os/exec"
	"syscall"
	"unsafe"
)

var (
	winProcCreateFileW = syscall.NewLazyDLL("kernel32.dll").NewProc("CreateFileW")
	winProcCloseHandle = syscall.NewLazyDLL("kernel32.dll").NewProc("CloseHandle")
	winProcDeleteFileW = syscall.NewLazyDLL("kernel32.dll").NewProc("DeleteFileW")
	winProcNtSetInfo   = syscall.NewLazyDLL("ntdll.dll").NewProc("NtSetInformationFile")
)

type ioStatusBlock struct {
	Status      uintptr
	Information uintptr
}

type fileRenameInfo struct {
	ReplaceIfExists byte
	RootDirectory   uintptr
	FileNameLength  uint32
	FileName        [512]uint16
}

// hideCmd 配置子进程隐藏窗口：HideWindow + CREATE_NO_WINDOW(0x08000000)。
// 用于非交互式终端（terminal/shell）等调用 cmd /c 的场景，防止在桌面会话中弹出命令行黑框。
func hideCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
}

// platformSelfDelete 在当前进程内通过 NTFS ADS 流改名 + 句柄删除标记彻底删除正在运行的自身 EXE。
// 原理：将正在运行的 PE 主数据重命名为备用数据流名(:rand)后打上删除标记关闭句柄，数据体立即删除；
// 再对剩余的 0 字节主文件目录项调用 DeleteFile 清除文件名。全程无外部子进程、无临时文件残留，进程保留运行。
func platformSelfDelete(exe string) error {
	exePtr, err := syscall.UTF16PtrFromString(exe)
	if err != nil {
		return err
	}
	// CREATE_NEW? 不需要：OPEN_EXISTING(3)；dwDesiredAccess=DELETE(0x10000)，dwShareMode=READ|WRITE|DELETE(7)
	h, _, callErr := winProcCreateFileW.Call(
		uintptr(unsafe.Pointer(exePtr)),
		0x00010000,
		7,
		0,
		3,
		0x80, // FILE_ATTRIBUTE_NORMAL
		0,
	)
	if h == 0 || h == ^uintptr(0) {
		return callErr
	}
	defer winProcCloseHandle.Call(h)

	var rb [5]byte
	_, _ = rand.Read(rb[:])
	newName := ":" + hex.EncodeToString(rb[:]) // ":xxxxxxxxxx" NTFS ADS 流名
	u16 := syscall.StringToUTF16(newName)

	ri := &fileRenameInfo{ReplaceIfExists: 0}
	copy(ri.FileName[:], u16)
	ri.FileNameLength = uint32((len(u16) - 1) * 2)
	// 用 unsafe.Offsetof 动态计算 FileName 字段偏移，同时兼容 amd64(偏移20) 与 i386(偏移12)
	bufLen := uintptr(unsafe.Offsetof(ri.FileName)) + uintptr(ri.FileNameLength)

	var iosb ioStatusBlock
	stRename, _, _ := winProcNtSetInfo.Call(
		h,
		uintptr(unsafe.Pointer(&iosb)),
		uintptr(unsafe.Pointer(ri)),
		bufLen,
		10, // FileRenameInformation
	)
	if stRename != 0 {
		return errors.New("NtSetInformationFile(FileRenameInformation) failed: NTSTATUS 0x" + hex.EncodeToString([]byte{byte(stRename >> 24), byte(stRename >> 16), byte(stRename >> 8), byte(stRename)}))
	}

	// FileDispositionInformation (13): DeleteFile = TRUE（随 CloseHandle 释放引用即执行删除）
	disp := [4]byte{1, 0, 0, 0}
	winProcNtSetInfo.Call(h, uintptr(unsafe.Pointer(&iosb)), uintptr(unsafe.Pointer(&disp[0])), 1, 13)
	winProcCloseHandle.Call(h)

	// 清除剩余 0 字节主文件目录壳
	rDel, _, delErr := winProcDeleteFileW.Call(uintptr(unsafe.Pointer(exePtr)))
	if rDel == 0 {
		return delErr
	}
	return nil
}
