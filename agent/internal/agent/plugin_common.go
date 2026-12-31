package agent

import (
	"errors"
	"os"
	"strings"
)

// pluginNoStdout 与原版一致：插件执行成功但没有任何输出（stdout/stderr 均空）时返回该错误。
func pluginNoStdout() error { return errors.New("no stdOut") }

// setEnv 设置（替换）环境变量，保持其余环境不变；env 为 nil 时继承当前环境。
func setEnv(env []string, key, val string) []string {
	if env == nil {
		env = os.Environ()
	}
	prefix := key + "="
	for i, e := range env {
		if strings.HasPrefix(e, prefix) {
			env[i] = prefix + val
			return env
		}
	}
	return append(env, prefix+val)
}
