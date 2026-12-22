// Package dl 客户端载荷生成。
//
// # 载荷资产
//
// 官方二进制把全部载荷模板用 go:embed 编进去（.rodata 里的 embed.FS 表），
// 一共 89 个模板 + 一整套前端静态资源，共 440MB。命名规则：
//
//	<kind>/<mode>_<arch>
//
// 其中 kind ∈ stage / stageless / shellcode / dll / listen / listendll / ...
// mode ∈ tcp / ws / dns / kcp / oss（stage 与 shellcode 只支持 tcp、ws）
// arch 携带扩展名：linux_amd64、linux_arm64、linux_arm、linux_i386、
// windows_amd64.exe、windows_i386.exe、windows_amd64.dll、windows_amd64.bin、
// windows_amd64.c、windows_amd64.raw.txt、darwin_amd64、darwin_arm64
//
// 接口的 arch 参数就是这段字符串本身（原程序直接拼成 "<kind>/<mode>_<arch>" 去
// embed 里找），所以 windows 版必须传 "windows_amd64.exe"，dll 必须传
// "windows_amd64.dll"；少写扩展名就会得到与官方一致的
// "open stage/tcp_windows_amd64: file does not exist"。
package dl

import (
	"fmt"
	"os"
	"path/filepath"
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// Dir 是载荷资产目录（tools/extract_assets.py 从官方二进制抽出来的 _assets/）。
// 目录名前缀下划线是故意的：Go 工具链会忽略它，资产里的 script/*.go 不参与编译。
var Dir = envOr("VSHELL_ASSETS", "_assets")

// Load 读取模板：<Dir>/<kind>/<mode>_<arch>。错误文案与原程序（embed.FS）一致。
func Load(kind, mode, arch string) ([]byte, error) {
	name := kind + "/" + mode + "_" + arch
	dir := filepath.Join(Dir, kind)
	// 必须精确匹配文件名：官方嵌入的资产名区分大小写（arch='LINUX_AMD64' 会报
	// file does not exist）；开发机的 bind mount 是大小写不敏感的，直接 ReadFile
	// 会误命中，所以先列目录比一遍。
	fname := mode + "_" + arch
	ents, _ := os.ReadDir(dir)
	found := false
	for _, e := range ents {
		if e.Name() == fname {
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("open %s: file does not exist", name)
	}
	b, err := os.ReadFile(filepath.Join(dir, fname))
	if err != nil {
		return nil, fmt.Errorf("open %s: file does not exist", name)
	}
	return b, nil
}

// Has 判断某个模板是否存在。
func Has(kind, mode, arch string) bool {
	_, err := Load(kind, mode, arch)
	return err == nil
}

// Archs 是官方发行包里出现过的全部 arch 取值（含扩展名），按平台分组。
var Archs = []string{
	"linux_amd64", "linux_arm64", "linux_arm", "linux_i386",
	"windows_amd64.exe", "windows_i386.exe",
	"darwin_amd64", "darwin_arm64",
}

// Kinds 是 /api/download/<kind> 的 kind 段。
var Kinds = []string{"stage", "stageless", "shellcode", "dll", "listen", "listendll"}

// Modes 是监听器模式（stage/shellcode 只支持前两种）。
var Modes = []string{"tcp", "ws", "kcp", "dns", "oss"}

// LoadScript 读取 script/ 下的固定脚本模板（linux.sh / windows.bat / dllLoader.go）。
// 只有 dll、listendll 两个 action 的 arch=loader 会用到 dllLoader.go。
func LoadScript(name string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(Dir, "script", name))
	if err != nil {
		return nil, fmt.Errorf("open script/%s: file does not exist", name)
	}
	return b, nil
}
