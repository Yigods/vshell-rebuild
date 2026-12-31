package dl

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// 官方打包器对 UPX 指纹做了**随机化**（反脱壳/反 AV 特征）。
//
// 连续 6 次请求同一个 upx=1 载荷，p_info 头（偏移 236）与文件尾部的魔数都是
// `<3 个随机可见字符> + '!'`，例如：
//
//	7e 54 5a 21 ("~TZ!")  57 41 59 21 ("WAY!")  58 56 49 21 ("XVI!")
//	75 58 6d 21 ("uXm!")  49 25 49 21 ("I%I!")  76 42 72 21 ("vBr!")
//
// 参考项目实现进一步确认：官方同时擦除 PE stamp、UPX0/1/2 节名以及 `$Info:`/`$Id:`
// 横幅正文（全部等长随机可打印字符）。副作用是 `upx -d` 在官方产物上直接报
// NotPackedException: not packed by UPX，达到"防止直接脱壳"的目的。我们照抄。

// Pack 对应发行包里的 upx 选项：把载荷压小后再下发。
//
// 官方打包参数（从产物反推，全部有实测依据）：
//   - 方法 nrv2e、默认压缩级别（p_info 里的 `0e 16 08 07`）；
//   - 打包后完整擦除/随机化 UPX 指纹（见 mangleUPX）。
//
// 我们做同样的事，再用 vendored 的 upx 兜底：
//  1. PATH 里有 upx 就用它；
//  2. 否则用 tools/bin/upx-linux-<GOARCH>（仓库自带，离线和容器里都能跑）；
//  3. 都没有就原样返回，不影响可用性。
//
// 体积对照（同一份 7,864,320 字节的 tcp_linux_amd64 模板）：官方 2,877,380；
// 我们 upx 4.2.4 --nrv2e 2,854,576（-0.8%，官方那 22.8KB 差异来自它用的 UPX 构建
// 版本/分块参数，产物本来也只有结构可比——官方自己两次请求的字节也不相同）。
func Pack(data []byte) ([]byte, error) {
	bin, err := upxPath()
	if err != nil {
		return data, err
	}
	dir, err := os.MkdirTemp("", "vshell-upx-")
	if err != nil {
		return data, err
	}
	defer os.RemoveAll(dir)
	src := filepath.Join(dir, "payload")
	if err := os.WriteFile(src, data, 0o755); err != nil {
		return data, err
	}
	var out bytes.Buffer
	cmd := exec.Command(bin, "-q", "--nrv2e", src)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return data, err
	}
	packed, err := os.ReadFile(src)
	if err != nil {
		return data, err
	}
	if len(packed) >= len(data) {
		return data, errors.New("upx 未减小体积")
	}
	return mangleUPX(packed), nil
}

// mangleUPX 按官方口径擦除 UPX 指纹（对齐参考项目与原版实测）：
//   - PE stamp "4.22\x00UPX!" (9B) -> 9 个随机可打印字符；
//   - 其余所有 "UPX!" 共用同一组 "<3 随机可打印>!"（同一份载荷只随机一次前缀）；
//   - PE 节名 "UPX0"/"UPX1"/"UPX2" -> 各自 4 个随机可打印字符；
//   - "$Info: ... $" / "$Id: ... $" 的正文替换为等长随机可打印 ASCII(0x21..0x7e)。
func mangleUPX(b []byte) []byte {
	out := bytes.ReplaceAll(b, []byte("4.22\x00UPX!"), randPrintable(9))
	magic := append(randPrintable(3), '!')
	out = bytes.ReplaceAll(out, []byte("UPX!"), magic)
	for _, name := range []string{"UPX0", "UPX1", "UPX2"} {
		out = bytes.ReplaceAll(out, []byte(name), randPrintable(4))
	}
	out = randomizeUPXBanner(out, "$Info: ")
	out = randomizeUPXBanner(out, "$Id: ")
	return out
}

// randPrintable 返回 n 个随机可打印 ASCII 字节（0x21..0x7e）。
func randPrintable(n int) []byte {
	const lo, hi = 0x21, 0x7e
	span := hi - lo + 1
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		for i := range buf {
			buf[i] = byte(lo + i%span)
		}
		return buf
	}
	for i := range buf {
		buf[i] = byte(lo + int(buf[i])%span)
	}
	return buf
}

// randomizeUPXBanner 在 out 中定位 "<prefix><正文> $\n"（或 NUL），把正文替换成等长
// 随机可打印字符。随机化后不再出现 "UPX"/"UPX 4.xx" 横幅特征。
func randomizeUPXBanner(out []byte, prefix string) []byte {
	pre := []byte(prefix)
	i := bytes.Index(out, pre)
	if i < 0 {
		return out
	}
	start := i + len(pre)
	end := -1
	for j := start; j+2 < len(out); j++ {
		if out[j] == ' ' && out[j+1] == '$' && (out[j+2] == '\n' || out[j+2] == 0) {
			end = j
			break
		}
	}
	if end < 0 || end <= start {
		return out
	}
	buf := randPrintable(end - start)
	// 随机串里若碰巧出现连续的 '$' 或换行会破坏横幅边界；0x21..0x7e 不含换行，
	// 但为保持与官方一致的“等长随机可打印”，只避开会形成结束标记的 " $" 组合。
	for k := 0; k+1 < len(buf); k++ {
		if buf[k] == ' ' && buf[k+1] == '$' {
			buf[k] = 'A'
		}
	}
	if len(buf) > 0 && buf[len(buf)-1] == ' ' {
		buf[len(buf)-1] = 'A'
	}
	copy(out[start:end], buf)
	return out
}

// upxPath 依次找 PATH、仓库自带的 binaries。
func upxPath() (string, error) {
	if p, err := exec.LookPath("upx"); err == nil {
		return p, nil
	}
	name := "upx-linux-" + runtime.GOARCH
	var dirs []string
	if exe, err := os.Executable(); err == nil {
		// <安装目录>/tools/bin/upx-...（deploy 出来的单文件在 dist/ 时也往上一层找）
		base := filepath.Dir(exe)
		dirs = append(dirs, filepath.Join(base, "tools", "bin"),
			filepath.Join(base, "..", "tools", "bin"))
	}
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, filepath.Join(wd, "tools", "bin"),
			filepath.Join(wd, "..", "tools", "bin"))
	}
	for _, d := range dirs {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			// 有些发行/拷贝会丢执行位，补上
			if st.Mode().Perm()&0o111 == 0 {
				_ = os.Chmod(p, st.Mode().Perm()|0o755)
			}
			return p, nil
		}
	}
	return "", errors.New("upx not found")
}
