#!/bin/sh
# 交叉编译并打包（产物在 dist/）
#   ./deploy/build.sh              → 当前平台
#   ./deploy/build.sh linux/amd64 linux/arm64 darwin/arm64 windows/amd64
set -e
cd "$(dirname "$0")/.."
GO=${GO:-go}
command -v "$GO" >/dev/null 2>&1 || { [ -x /usr/local/go/bin/go ] && GO=/usr/local/go/bin/go; }
command -v "$GO" >/dev/null 2>&1 || { echo "找不到 go，可用 GO=/path/to/go 指定" >&2; exit 1; }
VERSION=$(./rv -version 2>/dev/null | awk '{print $3}')
[ -n "$VERSION" ] || VERSION=4.9.3
mkdir -p dist
targets=${*:-"$("$GO" env GOOS)/$("$GO" env GOARCH)"}
for t in $targets; do
  os=${t%/*}; arch=${t#*/}
  out=dist/vshell-$VERSION-$os-$arch
  if [ "$os" = windows ]; then out=$out.exe; fi
  echo "==> $out"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch "$GO" build -trimpath -ldflags "-s -w" -o "$out" .
done
if [ -n "$PACK" ]; then
  for f in dist/vshell-*; do
    case "$f" in
      *.tar.gz) continue ;;
    esac
    # tools/bin 里是 vendored 的 upx（upx=1 打载荷用），一起打包
    tar -czf "$f.tar.gz" "$f" _assets conf schema.sql README.md tools/bin
  done
  echo "==> dist/*.tar.gz"
fi
