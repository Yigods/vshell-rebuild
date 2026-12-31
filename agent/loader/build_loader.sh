#!/bin/sh
# 构建自有 x64 / x86 RDI 原地反射加载器（纯位置无关 flat binary）。
# 用法: sh build_loader.sh [输出目录]（在 130 Linux 上执行，需 nasm、mingw-w64、objcopy、objdump、python3）
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
OUT=${1:-"$HERE/../dist/loader"}
mkdir -p "$OUT"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

cat > "$WORK/loader.ld" <<'LD'
SECTIONS {
  .text : {
    *(.text)
    *(.text.*)
    *(.rdata)
    *(.rdata.*)
    *(.rodata)
    *(.rodata.*)
    *(.data)
    *(.data.*)
  }
}
LD

build_one() {
  arch=$1
  if [ "$arch" = "amd64" ]; then
    ASM=$HERE/prefix_x64.asm
    NASM_FMT=win64
    CC=x86_64-w64-mingw32-gcc
    LD=x86_64-w64-mingw32-ld
    OBJCOPY=x86_64-w64-mingw32-objcopy
    OBJDUMP=x86_64-w64-mingw32-objdump
    ENTRY=loader_entry_point
    CFLAGS_EXTRA=""
  else
    ASM=$HERE/prefix_x86.asm
    NASM_FMT=win32
    CC=i686-w64-mingw32-gcc
    LD=i686-w64-mingw32-ld
    OBJCOPY=i686-w64-mingw32-objcopy
    OBJDUMP=i686-w64-mingw32-objdump
    ENTRY=_loader_entry_point
    CFLAGS_EXTRA="-mpreferred-stack-boundary=2"
  fi

  nasm -f "$NASM_FMT" -o "$WORK/prefix_$arch.o" "$ASM"
  # shellcheck disable=SC2086
  "$CC" -c -Os -ffreestanding -fno-builtin -fno-stack-protector -fno-pie -fno-ident \
    -fno-asynchronous-unwind-tables -fno-unwind-tables $CFLAGS_EXTRA \
    -o "$WORK/loader_$arch.o" "$HERE/loader.c"

  # 链接为固定基址 0x100000 的 PE，再抽 .text 平坦二进制；同时验证基址重定位目录为空（证明纯 PIC）
  "$LD" -T "$WORK/loader.ld" --image-base=0x100000 --entry="$ENTRY" --subsystem=windows \
    -o "$WORK/loader_$arch.exe" "$WORK/prefix_$arch.o" "$WORK/loader_$arch.o"
  "$OBJCOPY" -O binary -j .text "$WORK/loader_$arch.exe" "$OUT/rdi_loader_windows_${arch}.bin"

  python3 - "$WORK/loader_$arch.exe" "$OUT/rdi_loader_windows_${arch}.bin" "$OBJDUMP" "$arch" <<'PY'
import subprocess, sys, re
pe, flat, od, arch = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4]
info = subprocess.check_output([od, "-x", pe], text=True)
rel_size = None
for line in info.splitlines():
    m = re.search(r"Entry\s+5\s+([0-9a-fA-F]+)\s+([0-9a-fA-F]+)", line)
    if m:
        rel_size = int(m.group(2), 16)
        break
data = open(flat, "rb").read()
print(f"loader {arch}: flat_size={len(data)} reloc_dir_size={rel_size}")
if rel_size != 0 or not data:
    raise SystemExit("ERROR: loader contains base relocations or empty .text (not PIC-safe)!")
PY
}

build_one amd64
build_one i386
