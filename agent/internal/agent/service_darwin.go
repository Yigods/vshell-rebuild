//go:build darwin

package agent

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// macOS launchd 服务安装/卸载（对应 kardianos/service launchd 格式）：
// VI：写 /Library/LaunchDaemons/<name>.plist（RunAtLoad + KeepAlive）并 launchctl load -w；
// VR：launchctl unload 后删除 plist。

const launchdPlistFormat = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>WorkingDirectory</key>
	<string>/</string>
</dict>
</plist>
`

func xmlEscape(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

func installService(name, desc string) (string, error) {
	if name == "" {
		return "", errors.New("Config.Name field is required.")
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	exe, _ = filepath.Abs(exe)
	plistPath := "/Library/LaunchDaemons/" + name + ".plist"
	if _, err := os.Stat(plistPath); err == nil {
		return "", fmt.Errorf("Init already exists: %s", plistPath)
	}
	_ = desc
	content := fmt.Sprintf(launchdPlistFormat, xmlEscape(name), xmlEscape(exe))
	if err := os.WriteFile(plistPath, []byte(content), 0644); err != nil {
		return "", err
	}
	_ = exec.Command("launchctl", "unload", plistPath).Run()
	if out, err := exec.Command("launchctl", "load", "-w", plistPath).CombinedOutput(); err != nil {
		_ = os.Remove(plistPath)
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
	plistPath := "/Library/LaunchDaemons/" + name + ".plist"
	_ = exec.Command("launchctl", "unload", "-w", plistPath).Run()
	if err := os.Remove(plistPath); err != nil {
		return "", err
	}
	return "Service Remove Success", nil
}
