#!/bin/sh
# 构建 Windows DLL 载荷模板（c-shared，需 Go + mingw-w64；130 上已验证）。
# 用法: ./build_dll.sh [输出目录，默认 dist/dll]
set -eu
OUT=${1:-dist/dll}
MINGW64=${MINGW64:-x86_64-w64-mingw32-gcc}
MINGW32=${MINGW32:-i686-w64-mingw32-gcc}
mkdir -p "$OUT"
CGO_ENABLED=1 GOOS=windows GOARCH=amd64 CC="$MINGW64" \
  go build -buildmode=c-shared -trimpath -ldflags "-s -w" -o "$OUT/tcp_windows_amd64.dll" ./cmd/corebin-dll
CGO_ENABLED=1 GOOS=windows GOARCH=386 CC="$MINGW32" \
  go build -buildmode=c-shared -trimpath -ldflags "-s -w" -o "$OUT/tcp_windows_i386.dll" ./cmd/corebin-dll
for m in ws kcp dns doh dot oss; do
  cp "$OUT/tcp_windows_amd64.dll" "$OUT/${m}_windows_amd64.dll"
  cp "$OUT/tcp_windows_i386.dll" "$OUT/${m}_windows_i386.dll"
done
rm -f "$OUT"/*.h 2>/dev/null || true
# 校验配置占位区各恰好 1 处
if command -v python3 >/dev/null 2>&1; then
  python3 - "$OUT" <<'PY'
import os, sys
out = sys.argv[1]
for n in ["tcp_windows_amd64.dll", "tcp_windows_i386.dll"]:
    d = open(os.path.join(out, n), "rb").read()
    c = d.count(b"\x19" * 0x5000)
    print(f"{n}: size={len(d)} config189x20480={c}")
    if c != 1:
        sys.exit(1)
PY
fi
