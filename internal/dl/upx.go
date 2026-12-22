package dl

import (
	"bytes"
	"errors"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// 官方打包器对 UPX 魔数做了**随机化**（反脱壳）。
//
// 证据：连续 6 次请求同一个 upx=1 载荷，p_info 头（偏移 236）与文件尾部的魔数是
// `<3 个随机可见字符> + '!'`：
//
//	7e 54 5a 21 ("~TZ!")  57 41 59 21 ("WAY!")  58 56 49 21 ("XVI!")
//	75 58 6d 21 ("uXm!")  49 25 49 21 ("I%I!")  76 42 72 21 ("vBr!")
//
// 其余字节（版本 `0e 16`、方法 `08`=nrv2e、级别 `07`、解压桩、校验和）完全一样，
// 所以每次请求只有那 3 个字节不同 —— 这正是"官方 upx 产物每次字节都不同"的来源。
// 副作用是 `upx -d` 在官方产物上直接报 NotPackedException: not packed by UPX，
// 也就是这个随机化确实达到了"防止直接脱壳"的目的。我们照抄。
var upxMagic = []byte("UPX!")

// Pack 对应发行包里的 upx 选项：把载荷压小后再下发。
//
// 官方打包参数（从产物反推，全部有实测依据）：
//   - 方法 nrv2e、默认压缩级别（p_info 里的 `0e 16 08 07`）；
//   - 魔数改成 "!bh!"（两处：偏移 236 附近的 p_info 头、文件尾部 24 字节处的 p_info）。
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
	return randomizeMagic(packed), nil
}

// randomizeMagic 把产物里所有 UPX 魔数随机化，与官方一致：`<3 个随机可见字符> + '!'`。
//
// 除了 p_info 的头和尾部，压缩流里偶尔也会"恰好"出现 "UPX!" 字面量、解压桩里也有
// 一份常量；官方的产物里一个 "UPX!" 都不剩（计数为 0），说明它把所有出现处都改了。
func randomizeMagic(packed []byte) []byte {
	if !bytes.Contains(packed, upxMagic) {
		return packed
	}
	out := make([]byte, len(packed))
	copy(out, packed)
	for i := 0; i+4 <= len(out); i++ {
		if !bytes.Equal(out[i:i+4], upxMagic) {
			continue
		}
		for j := 0; j < 3; j++ {
			out[i+j] = byte(0x21 + rand.Intn(0x7e-0x21+1)) // 可见字符 0x21..0x7e
		}
		out[i+3] = '!'
		i += 3
	}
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
