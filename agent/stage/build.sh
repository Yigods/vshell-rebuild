#!/bin/sh
# 构建 Stage 小体积加载器模板（Linux 用 stage_linux.c 纯 syscall -nostdlib 静态零 glibc；Windows 用 stage.c）。
# 用法: ./build.sh [输出目录，默认 ../dist/stage]
set -eu

here=$(cd "$(dirname "$0")" && pwd)
OUT=${1:-$here/../dist/stage}
GCC=${GCC:-gcc}
MINGW64=${MINGW64:-x86_64-w64-mingw32-gcc}
MINGW32=${MINGW32:-i686-w64-mingw32-gcc}
GCC_I386=${GCC_I386:-i686-linux-gnu-gcc}
GCC_ARM=${GCC_ARM:-arm-linux-gnueabihf-gcc}
GCC_ARM64=${GCC_ARM64:-aarch64-linux-gnu-gcc}
CFLAGS_LIN="-Os -s -nostdlib -static -ffreestanding -fno-builtin -fno-pie -no-pie -fno-stack-protector -fomit-frame-pointer -fno-asynchronous-unwind-tables -fno-ident -ffunction-sections -fdata-sections -Wl,--build-id=none -Wl,--gc-sections -Wl,-z,max-page-size=4096 -Wl,-e,_start"
CFLAGS_WIN="-Os -s -fno-asynchronous-unwind-tables -fno-ident -ffunction-sections -fdata-sections -Wl,--build-id=none -Wl,--gc-sections"

mkdir -p "$OUT"

build_l() {
	out="$1"; cc="$2"; tok="$3"; code="$4"; shift 4
	"$cc" $CFLAGS_LIN "$@" -DPLATFORM_TOKEN=\"$tok\" -DPLATFORM_CODE=\"$code\" -o "$OUT/$out" "$here/stage_linux.c"
}
build_w() {
	out="$1"; cc="$2"; tok="$3"; code="$4"; shift 4
	"$cc" $CFLAGS_WIN "$@" -DPLATFORM_TOKEN=\"$tok\" -DPLATFORM_CODE=\"$code\" -o "$OUT/$out" "$here/stage.c"
}

build_l tcp_linux_amd64 "$GCC" 'l64   ' "l64"
build_l ws_linux_amd64 "$GCC" 'l64   ' "l64" -DUSE_HTTP
build_l tcp_linux_i386 "$GCC_I386" 'l32   ' "l32" -m32
build_l ws_linux_i386 "$GCC_I386" 'l32   ' "l32" -m32 -DUSE_HTTP
build_l tcp_linux_arm "$GCC_ARM" 'a32   ' "a32" -marm
build_l ws_linux_arm "$GCC_ARM" 'a32   ' "a32" -marm -DUSE_HTTP
build_l tcp_linux_arm64 "$GCC_ARM64" 'a64   ' "a64"
build_l ws_linux_arm64 "$GCC_ARM64" 'a64   ' "a64" -DUSE_HTTP
build_w tcp_windows_amd64.exe "$MINGW64" 'w64   ' "w64" -Wl,--subsystem,windows -lws2_32
build_w ws_windows_amd64.exe "$MINGW64" 'w64   ' "w64" -Wl,--subsystem,windows -lws2_32 -DUSE_HTTP
build_w tcp_windows_i386.exe "$MINGW32" 'w32   ' "w32" -Wl,--subsystem,windows -lws2_32
build_w ws_windows_i386.exe "$MINGW32" 'w32   ' "w32" -Wl,--subsystem,windows -lws2_32 -DUSE_HTTP

# 校验 9 个占位模式在每个模板中恰好出现 1 次（服务端 ReplaceAll 会替换全部出现处）
if command -v python3 >/dev/null 2>&1; then
	python3 - "$OUT" <<'PY'
import os, sys
out = sys.argv[1]
names = [
    "tcp_linux_amd64", "ws_linux_amd64",
    "tcp_linux_i386", "ws_linux_i386",
    "tcp_linux_arm", "ws_linux_arm",
    "tcp_linux_arm64", "ws_linux_arm64",
    "tcp_windows_amd64.exe", "ws_windows_amd64.exe",
    "tcp_windows_i386.exe", "ws_windows_i386.exe",
]
pats = [bytes([k]) * 4 for k in (1, 9, 3, 4, 5, 6, 7, 8)]
bad = False
for n in names:
    p = os.path.join(out, n)
    if not os.path.exists(p):
        print("MISSING", n)
        bad = True
        continue
    d = open(p, "rb").read()
    cnt = [d.count(x) for x in pats]
    pc = d.count(b"\xd9\x03")
    print(f"{n}: size={len(d)} pats={cnt} port={pc}")
    if any(c != 1 for c in cnt) or pc != 1:
        bad = True
sys.exit(1 if bad else 0)
PY
fi

