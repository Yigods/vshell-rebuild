//go:build linux

package agent

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// 对应原版（kardianos/service）Linux systemd 服务安装/卸载：
//   - VI: Z1=服务名 Z2=描述；写 /etc/systemd/system/<name>.service 并 systemctl enable；
//   - VR: 先 systemctl disable（失败原样返回错误，如未安装时 "exit status 1"），再删 unit 并 daemon-reload；
//   - Name 为空校验错误固定为 "Config.Name field is required."；已存在 unit 报 "Init already exists: <path>"；
//   - 成功返回 "Service Install Success" / "Service Remove Success"。

const systemdUnitFormat = `[Unit]
Description=%s
ConditionFileIsExecutable=%s


[Service]
StartLimitInterval=5
StartLimitBurst=10
ExecStart=%s







Restart=always

RestartSec=120
EnvironmentFile=-/etc/sysconfig/%s

[Install]
WantedBy=multi-user.target
`

func installService(name, desc string) (string, error) {
	if name == "" {
		return "", errors.New("Config.Name field is required.")
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if exe, err = filepath.Abs(exe); err != nil {
		return "", err
	}
	confPath := "/etc/systemd/system/" + name + ".service"
	if _, err := os.Stat(confPath); err == nil {
		return "", fmt.Errorf("Init already exists: %s", confPath)
	}
	content := fmt.Sprintf(systemdUnitFormat, desc, exe, exe, name)
	if err := os.WriteFile(confPath, []byte(content), 0644); err != nil {
		return "", err
	}
	// systemd 可用时 daemon-reload + enable（原版实测会建立 multi-user.target.wants 软链）
	_ = exec.Command("systemctl", "daemon-reload").Run()
	if out, err := exec.Command("systemctl", "enable", name+".service").CombinedOutput(); err != nil {
		_ = os.Remove(confPath)
		if len(out) > 0 {
			return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
		}
		return "", err
	}
	return "Service Install Success", nil
}

func removeService(name, _ string) (string, error) {
	if name == "" {
		return "", errors.New("Config.Name field is required.")
	}
	// 先 systemctl disable；不存在时返回 "exit status 1"（与 kardianos/service 一致）
	if _, err := exec.Command("systemctl", "disable", name+".service").CombinedOutput(); err != nil {
		return "", err
	}
	confPath := "/etc/systemd/system/" + name + ".service"
	if err := os.Remove(confPath); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	_ = exec.Command("systemctl", "daemon-reload").Run()
	return "Service Remove Success", nil
}
