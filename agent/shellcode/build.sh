#!/bin/sh
# 构建 Windows shellcode 模板（tcp/ws × amd64/i386），需 nasm 与 python3
# 用法: sh build.sh [输出目录，默认 agent/dist/shellcode]
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
OUT=${1:-$HERE/../dist/shellcode}
mkdir -p "$OUT"
build_one() {
  mode=$1; arch=$2; plat=$3; src=$4
  extra=""
  [ "$mode" = "ws" ] && extra="-DWS"
  nasm -f bin -DPLAT="$plat" $extra -o "$OUT/${mode}_windows_${arch}.bin" "$HERE/$src"
  python3 "$HERE/gen_shellcode.py" "$OUT/${mode}_windows_${arch}.bin"
}
build_one tcp amd64 w64 sc64.asm
build_one ws  amd64 w64 sc64.asm
build_one tcp i386  w32 sc32.asm
build_one ws  i386  w32 sc32.asm
echo "built into $OUT"
