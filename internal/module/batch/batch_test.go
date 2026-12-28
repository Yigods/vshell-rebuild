package batch

import (
	"strings"
	"testing"
)

func TestCheckBatchCommand(t *testing.T) {
	bad := []string{
		"hping3 --flood 127.0.0.1",
		"python3 ddos.py --target 10.0.0.5",
		"slowloris 10.0.0.5 -p 80",
		"echo flood test",
		"loic http://target",
		"hping3 -S --flood target",
		":(){ :|:& };:",
	}
	for _, c := range bad {
		if err := checkBatchCommand(c); err == nil {
			t.Errorf("expected blocked command: %q", c)
		}
	}
	ok := []string{
		"hostname",
		"uname -a",
		"systemctl status sshd --no-pager",
		"echo hello world",
		"ipconfig /all",
		"df -h",
		"whoami && id",
	}
	for _, c := range ok {
		if err := checkBatchCommand(c); err != nil {
			t.Errorf("unexpected block for %q: %v", c, err)
		}
	}
}

func TestBuildWrapper(t *testing.T) {
	got := buildWrapper(shellWindows, "whoami\nver", "__VSB_T")
	want := "echo __VSB_T_S\r\nwhoami\r\nver\r\necho __VSB_T_E %errorlevel%\r\n"
	if got != want {
		t.Fatalf("windows wrapper\n got=%q\nwant=%q", got, want)
	}
	got = buildWrapper(shellPOSIX, "uname -a", "__VSB_T")
	want = "echo __VSB_T_S\nuname -a\necho __VSB_T_E $?\n"
	if got != want {
		t.Fatalf("posix wrapper\n got=%q\nwant=%q", got, want)
	}
}

func TestParseMarkerOutputWindows(t *testing.T) {
	raw := "\x1b[0m\x1b[0K\x1b]0;  - whoami\x07Microsoft Windows [版本 10.0.26200.10251]\x1b[0K\x1b[?25l\r\n" +
		"(c) Microsoft Corporation。保留所有权利。\x1b[0K\r\n" +
		"C:\\Users\\27814\\vswin>echo __VSB_W_S\x1b[0K\r\n" +
		"__VSB_W_S\x1b[0K\r\n\x1b[0K\r\n" +
		"C:\\Users\\27814\\vswin>whoami\x1b[0K\r\n\x1b[0K\x1b[?25h\x1b]0; \x07yigod\\27814\x1b[0K\r\n\x1b[?25l\r\n" +
		"C:\\Users\\27814\\vswin>echo __VSB_W_E %errorlevel%\x1b[0K\r\n" +
		"__VSB_W_E 0\x1b[0K\r\n\r\nC:\\Users\\27814\\vswin>\x1b[0K\x1b[?25h"
	code, out, ok := parseMarkerOutput([]byte(raw), "__VSB_W", shellWindows, "whoami")
	if !ok || code != 0 {
		t.Fatalf("complete=%v code=%d", ok, code)
	}
	if out != `yigod\27814` {
		t.Fatalf("out=%q", out)
	}
}

func TestParseMarkerOutputPOSIX(t *testing.T) {
	raw := "Last login: Mon Dec 28 15:00:00 2026\r\n" +
		"user@lab:~$ echo __VSB_L_S\n__VSB_L_S\n" +
		"user@lab:~$ uname -a\nLinux lab 6.1 #1 SMP x86_64 GNU/Linux\n" +
		"user@lab:~$ echo __VSB_L_E $?\n__VSB_L_E 0\nuser@lab:~$ "
	code, out, ok := parseMarkerOutput([]byte(raw), "__VSB_L", shellPOSIX, "uname -a")
	if !ok || code != 0 {
		t.Fatalf("complete=%v code=%d", ok, code)
	}
	if out != "Linux lab 6.1 #1 SMP x86_64 GNU/Linux" {
		t.Fatalf("out=%q", out)
	}
	// 非零退出码
	raw2 := "u@h:~$ echo M_S\nM_S\nu@h:~$ false\nu@h:~$ echo M_E $?\nM_E 1\n"
	code2, out2, ok2 := parseMarkerOutput([]byte(raw2), "M", shellPOSIX, "false")
	if !ok2 || code2 != 1 || out2 != "" {
		t.Fatalf("false: complete=%v code=%d out=%q", ok2, code2, out2)
	}
}

func TestParseMarkerOutputMultilineAndPartial(t *testing.T) {
	raw := "root@box:~# echo __VSB_M_S\n__VSB_M_S\n" +
		"root@box:~# echo one\none\n" +
		"root@box:~# echo two\ntwo\n" +
		"root@box:~# echo __VSB_M_E $?\n__VSB_M_E 0\n"
	code, out, ok := parseMarkerOutput([]byte(raw), "__VSB_M", shellPOSIX, "echo one\necho two")
	if !ok || code != 0 || out != "one\ntwo" {
		t.Fatalf("multiline complete=%v code=%d out=%q", ok, code, out)
	}
	// 只有开始标记，没有结束标记
	partial := "u@h:~$ echo Q_S\nQ_S\nu@h:~$ echo working\nstill running\n"
	_, out, ok = parseMarkerOutput([]byte(partial), "Q", shellPOSIX, "echo working")
	if ok || !strings.Contains(out, "still running") {
		t.Fatalf("partial complete=%v out=%q", ok, out)
	}
}

func TestTruncateUTF8(t *testing.T) {
	s := "abcdef中文"
	got := truncateUTF8(s, 8)
	if got != "abcdef" {
		t.Fatalf("got %q", got)
	}
	if truncateUTF8(s, len(s)) != s {
		t.Fatal("should keep full string")
	}
}
