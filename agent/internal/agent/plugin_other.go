//go:build !linux && !windows

package agent

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// runPluginPlatform：darwin 等平台，ELF 风格执行；dylib 走 DYLD_INSERT_LIBRARIES + /bin/ls。
func runPluginPlatform(data []byte, name, procArg, _ string) (string, error) {
	ext := strings.ToLower(filepath.Ext(name))
	if ext == ".dylib" || ext == ".so" {
		dir, err := os.MkdirTemp("", "vshl-plugin-*")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(dir)
		p := filepath.Join(dir, "plugin"+ext)
		if err := os.WriteFile(p, data, 0755); err != nil {
			return "", err
		}
		cmd := exec.Command("/bin/ls")
		cmd.Env = setEnv(cmd.Env, "DYLD_INSERT_LIBRARIES", p)
		out, runErr := cmd.CombinedOutput()
		if runErr != nil && len(out) == 0 {
			return "", runErr
		}
		if len(out) == 0 {
			return "", errors.New("no stdOut")
		}
		return string(out), nil
	}
	dir, err := os.MkdirTemp("", "vshl-plugin-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if name == "" {
		name = "plugin"
	}
	p := filepath.Join(dir, filepath.Base(name))
	if err := os.WriteFile(p, data, 0755); err != nil {
		return "", err
	}
	cmd := exec.Command(p, strings.Fields(procArg)...)
	cmd.Dir = dir
	out, runErr := cmd.CombinedOutput()
	if runErr != nil && len(out) == 0 {
		return "", runErr
	}
	if len(out) == 0 {
		return "", errors.New("no stdOut")
	}
	return string(out), nil
}
