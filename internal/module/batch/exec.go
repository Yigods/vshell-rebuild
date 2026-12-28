package batch

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vshell/rebuild/internal/core"
)

type shellStyle int

const (
	shellPOSIX shellStyle = iota
	shellWindows
)

func resolveShellStyle(s string) (shellStyle, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto":
		return shellStyle(-1), nil // 按目标主机 OsName 决定
	case "windows", "cmd", "cmd.exe":
		return shellWindows, nil
	case "posix", "sh", "bash", "linux":
		return shellPOSIX, nil
	default:
		return shellPOSIX, fmt.Errorf("unsupported shell %q (auto/windows/posix)", s)
	}
}

func styleForClient(style shellStyle, osName string) shellStyle {
	if style != shellStyle(-1) {
		return style
	}
	if strings.Contains(strings.ToLower(osName), "windows") {
		return shellWindows
	}
	return shellPOSIX
}

// forbiddenBatchPatterns 拦截明显的 DDoS/流量攻击/泛洪命令。
// 这是批量控制入口的防误用护栏，不是完整的安全沙箱；真正的隔离应由受控实验环境
// 的网络分段与授权流程保证。批量控制本身不提供任何攻击/洪水能力。
var forbiddenBatchPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bddos\b`),
	regexp.MustCompile(`(?i)\b(hping3|slowloris|goldeneye|loic|hoic|xerxes|ufonet|mhddos|pyloris|torshammer|synflood|udpflood|httpflood|icmpflood)\b`),
	regexp.MustCompile(`(?i)(^|\s)--?flood(\s|=|$)`),
	regexp.MustCompile(`(?i)\bflood(?:ing)?\b`),
	// fork bomb / 明显破坏性递归炸弹
	regexp.MustCompile(`:\s*\(\s*\)\s*\{.*:\s*\|\s*:\s*&`),
}

func checkBatchCommand(cmd string) error {
	for _, re := range forbiddenBatchPatterns {
		if re.MatchString(cmd) {
			return errors.New("批量控制禁止执行流量攻击/泛洪类命令（DDoS/hping3/--flood 等）；仅用于已授权主机的批量运维与受控实验编排")
		}
	}
	return nil
}

func buildWrapper(style shellStyle, command, marker string) string {
	cmd := strings.TrimRight(strings.ReplaceAll(command, "\r\n", "\n"), "\n")
	if style == shellWindows {
		cmd = strings.ReplaceAll(cmd, "\n", "\r\n")
		return fmt.Sprintf("echo %s_S\r\n%s\r\necho %s_E %%errorlevel%%\r\n", marker, cmd, marker)
	}
	return fmt.Sprintf("echo %s_S\n%s\necho %s_E $?\n", marker, cmd, marker)
}

func newMarker() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "__VSB_" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("__VSB_%d", time.Now().UnixNano())
}

// batchRW 是终端流与批量执行驱动之间的适配器：输入队列写给终端，输出累积用于解析。
type batchRW struct {
	mu       sync.Mutex
	in       bytes.Buffer
	inSig    chan struct{}
	stop     chan struct{}
	stopOnce sync.Once
	out      []byte
	tail     []byte
	overflow bool
}

func newBatchRW() *batchRW {
	return &batchRW{inSig: make(chan struct{}, 1), stop: make(chan struct{})}
}

func (r *batchRW) QueueInput(p []byte) {
	r.mu.Lock()
	r.in.Write(p)
	r.mu.Unlock()
	select {
	case r.inSig <- struct{}{}:
	default:
	}
}

func (r *batchRW) Read(p []byte) (int, error) {
	for {
		select {
		case <-r.stop:
			return 0, io.EOF
		default:
		}
		r.mu.Lock()
		if r.in.Len() > 0 {
			n, _ := r.in.Read(p)
			r.mu.Unlock()
			return n, nil
		}
		r.mu.Unlock()
		select {
		case <-r.inSig:
		case <-r.stop:
			return 0, io.EOF
		}
	}
}

func (r *batchRW) Write(p []byte) (int, error) {
	r.mu.Lock()
	if len(r.out) < maxBatchCaptureBytes {
		remain := maxBatchCaptureBytes - len(r.out)
		if len(p) <= remain {
			r.out = append(r.out, p...)
		} else {
			r.out = append(r.out, p[:remain]...)
			r.overflow = true
		}
	} else {
		r.overflow = true
	}
	r.tail = append(r.tail, p...)
	if len(r.tail) > maxBatchTailBytes {
		r.tail = append([]byte(nil), r.tail[len(r.tail)-maxBatchTailBytes:]...)
	}
	r.mu.Unlock()
	return len(p), nil
}

func (r *batchRW) Snapshot() ([]byte, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.overflow {
		return append([]byte(nil), r.out...), false
	}
	combined := make([]byte, 0, len(r.out)+len(r.tail))
	combined = append(combined, r.out...)
	combined = append(combined, r.tail...)
	return combined, true
}

func (r *batchRW) Close() {
	r.stopOnce.Do(func() { close(r.stop) })
}

func (m *Module) runOnClient(t execTarget, command string, timeout time.Duration, styleHint shellStyle) hostResult {
	start := time.Now()
	res := hostResult{ClientID: t.ID, HostName: t.HostName, OS: t.OS, Remark: t.Remark, Status: "failed"}
	style := styleForClient(styleHint, t.OS)
	marker := newMarker()
	rw := newBatchRW()
	rw.QueueInput([]byte(buildWrapper(style, command, marker)))

	var opened atomic.Bool
	done := make(chan struct{})
	cfg := core.StreamCfg{
		ConnType: "terminal", Host: "v", RemoteAddr: "v",
		Pass: "v", Type: "terminal", Z1: "terminal",
		OnOpen: func() { opened.Store(true) },
	}
	go func() {
		defer close(done)
		m.run.ServeStream(t.ID, cfg, rw)
	}()

	deadline := time.Now().Add(timeout)
	var partial string
	completed := false
	for {
		snap, overflow := rw.Snapshot()
		if code, out, complete := parseMarkerOutput(snap, marker, style, command); complete {
			ec := code
			res.ExitCode = &ec
			res.Output = out
			if code == 0 {
				res.Status = "success"
			} else {
				res.Status = "failed"
			}
			if overflow {
				res.Truncated = true
			}
			completed = true
			break
		} else if out != "" {
			partial = out
		}
		select {
		case <-done:
			// 流提前结束：再解析一次，避免末帧刚好在 done 之前到达。
			snap, overflow = rw.Snapshot()
			if code, out, complete := parseMarkerOutput(snap, marker, style, command); complete {
				ec := code
				res.ExitCode = &ec
				res.Output = out
				if code == 0 {
					res.Status = "success"
				} else {
					res.Status = "failed"
				}
				if overflow {
					res.Truncated = true
				}
				completed = true
			} else if !opened.Load() {
				res.Status = "no_chan"
				res.Error = "no available channel or terminal stream open failed"
			} else {
				res.Status = "failed"
				res.Error = "terminal stream closed before command completed"
				res.Output = partial
			}
			goto finish
		default:
		}
		if time.Now().After(deadline) {
			res.Status = "timeout"
			res.Error = fmt.Sprintf("command timed out after %ds", int(timeout.Seconds()))
			res.Output = partial
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !completed && res.Output == "" && partial != "" {
		res.Output = partial
	}

finish:
	rw.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	res.ElapsedMS = time.Since(start).Milliseconds()
	if len(res.Output) > maxBatchOutputBytes {
		res.Output = truncateUTF8(res.Output, maxBatchOutputBytes)
		res.Truncated = true
	}
	return res
}

func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	b := []byte(s[:max])
	for len(b) > 0 && !utf8ValidTail(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}

func utf8ValidTail(b []byte) bool {
	// 去掉截断在 UTF-8 多字节字符中间的尾字节
	if len(b) == 0 {
		return true
	}
	// 找到最后一个非续字节
	i := len(b) - 1
	for i >= 0 && b[i]&0xC0 == 0x80 {
		i--
	}
	if i < 0 {
		return false
	}
	need := 1
	switch {
	case b[i]&0x80 == 0:
		need = 1
	case b[i]&0xF8 == 0xF0:
		need = 4
	case b[i]&0xF0 == 0xE0:
		need = 3
	case b[i]&0xE0 == 0xC0:
		need = 2
	default:
		return false
	}
	return len(b)-i == need
}

func stripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c == 0x1b {
			if i+1 < len(s) && s[i+1] == '[' {
				i += 2
				for i < len(s) && !(s[i] >= 0x40 && s[i] <= 0x7e) {
					i++
				}
				if i < len(s) {
					i++
				}
				continue
			}
			if i+1 < len(s) && s[i+1] == ']' {
				i += 2
				for i < len(s) && s[i] != 0x07 && s[i] != 0x1b {
					i++
				}
				if i < len(s) && s[i] == 0x07 {
					i++
				} else if i+1 < len(s) && s[i] == 0x1b && s[i+1] == '\\' {
					i += 2
				}
				continue
			}
			i += 2
			continue
		}
		if c < 0x20 && c != '\n' && c != '\r' && c != '\t' {
			i++
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

func splitCleanLines(raw []byte) []string {
	s := stripANSI(string(raw))
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Split(s, "\n")
}

// parseMarkerOutput 从终端流输出里解析开始/结束标记与退出码。
// 返回清理后的输出；complete=false 时 out 是可用于超时/失败展示的部分输出。
func parseMarkerOutput(raw []byte, marker string, style shellStyle, command string) (int, string, bool) {
	lines := splitCleanLines(raw)
	startTok := marker + "_S"
	endTok := marker + "_E"
	start := -1
	for i, ln := range lines {
		if strings.TrimSpace(ln) == startTok {
			start = i
			break
		}
	}
	if start < 0 {
		// 还未看到开始标记（例如命令还没开始执行）：返回清理后的尾部作为部分输出。
		partial := cleanBatchLines(tailLines(lines, 80), marker, style, command)
		return -1, partial, false
	}
	for i := start + 1; i < len(lines); i++ {
		ts := strings.TrimSpace(lines[i])
		if ts == "" {
			continue
		}
		fields := strings.Fields(ts)
		if len(fields) >= 2 && fields[0] == endTok {
			if code, err := strconv.Atoi(fields[1]); err == nil {
				body := lines[start+1 : i]
				return code, cleanBatchLines(body, marker, style, command), true
			}
		}
	}
	body := lines[start+1:]
	return -1, cleanBatchLines(body, marker, style, command), false
}

func tailLines(lines []string, n int) []string {
	if len(lines) <= n {
		return lines
	}
	return lines[len(lines)-n:]
}

func cleanBatchLines(lines []string, marker string, style shellStyle, command string) string {
	var cmdLines []string
	for _, c := range strings.Split(strings.ReplaceAll(command, "\r\n", "\n"), "\n") {
		c = strings.TrimRight(c, " \t")
		if strings.TrimSpace(c) != "" {
			cmdLines = append(cmdLines, c)
		}
	}
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		ln = strings.TrimRight(ln, " \t")
		ts := strings.TrimSpace(ln)
		if strings.Contains(ts, marker+"_S") || strings.Contains(ts, marker+"_E") {
			continue
		}
		if ts != "" && isEchoedCommand(ln, cmdLines) {
			continue
		}
		// 单独的 shell 提示符行
		if isBarePrompt(ln, style) {
			continue
		}
		out = append(out, ln)
	}
	// trim leading/trailing blank lines
	for len(out) > 0 && strings.TrimSpace(out[0]) == "" {
		out = out[1:]
	}
	for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

func isEchoedCommand(line string, cmdLines []string) bool {
	for _, cl := range cmdLines {
		if cl == "" || !strings.HasSuffix(line, cl) {
			continue
		}
		prefix := strings.TrimRight(strings.TrimSuffix(line, cl), " \t")
		if prefix == "" {
			continue
		}
		last := prefix[len(prefix)-1]
		if last == '>' || last == '$' || last == '#' || last == '%' || last == ']' {
			return true
		}
		// Windows 提示符里可能带空格，例如 "PS C:\\> "
		if strings.HasSuffix(strings.TrimSpace(prefix), ">") {
			return true
		}
	}
	return false
}

func isBarePrompt(line string, style shellStyle) bool {
	ts := strings.TrimSpace(line)
	if ts == "" {
		return false
	}
	if style == shellWindows {
		if strings.HasSuffix(ts, ">") && len(ts) <= 240 && !strings.ContainsAny(ts, "\n") {
			// 典型 cmd 提示符 C:\path> 或 PS C:\path>
			if strings.Contains(ts, ":\\") || strings.HasPrefix(ts, "PS ") || ts == ">" {
				return true
			}
		}
	}
	if strings.HasSuffix(ts, "$") || strings.HasSuffix(ts, "#") || strings.HasSuffix(ts, "%") {
		if strings.Contains(ts, "@") || strings.Contains(ts, ":") {
			// user@host:~$ / [user@host ~]#
			return len(ts) <= 240
		}
	}
	return false
}
