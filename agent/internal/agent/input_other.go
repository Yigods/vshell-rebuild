//go:build !linux && !windows && !darwin

package agent

// 其它平台（darwin 等）暂不支持屏幕控制注入：空实现。

func screenInputMove(absX, absY, canvasW, canvasH int) {}

func screenInputButton(button string, down bool) {}

func screenInputClick(button string) {}

func screenInputWheel(direction string, amount int) {}

func screenInputKey(key string, mods screenModifiers) {}
