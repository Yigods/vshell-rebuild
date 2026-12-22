#!/usr/bin/env python3
"""按"只留自己要用的架构/模式"裁剪 `_assets/`（441MB → 十几 MB）。

`_assets/` 是**官方原样拷贝**的载荷模板（89 个文件，441MB）：5 种传输模式
（tcp/ws/kcp/dns/oss）× 8 种架构（linux/windows/darwin × amd64/arm64/i386，外加
linux 独有的 ebpf_tcp/ebpf_ws 变体）+ stage/shellcode/dll/script 四类。

上线时绝大多数人只用得到一两种架构，其余全是在浪费镜像体积。这个脚本按
`--keep-arch` / `--keep-mode` 列出（默认只列不删），确认后加 `--apply` 真删。

用法（在 rebuild/ 下）：

    python3 tools/trimassets.py                              # 只统计，不删
    python3 tools/trimassets.py --keep-arch linux_amd64,windows_amd64
    python3 tools/trimassets.py --keep-arch linux_amd64 --keep-mode tcp,ws --apply

注意：删掉的模板在下载接口里会报 `open stage/...: file does not exist`（官方同样如此——
`dl.Specs()` 只报存在的文件，前端下拉框也跟着变），所以删之前想清楚客户端都跑什么系统。
"""
import argparse
import os
import sys

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "_assets")
# 这几类没有"模式"概念（stage 只有 tcp/ws 两套地址拼装、script 是 12K 的脚本模板），
# 一律保留；shellcode/dll/stageless 的单个模板都上 MB，才是裁剪对象。
NO_MODE = {"script"}


def split_name(kind, base):
    """`stageless/tcp_linux_amd64` → ("tcp", "linux_amd64")；`dll/ws_windows_i386.dll` 同理。"""
    if kind in NO_MODE:
        return "", ""
    stem = base
    # 同一份模板会有 .exe / .dll / .bin / .c / .raw.txt 几种壳子，先统一去掉后缀
    for suf in (".dll", ".bin", ".exe", ".raw.txt", ".c"):
        if stem.endswith(suf):
            stem = stem[: -len(suf)]
            break
    mode, _, arch = stem.partition("_")
    if mode == "ebpf":
        # stageless/ebpf_tcp_linux_amd64 → 模式 "ebpf_tcp"
        mode2, _, arch2 = arch.partition("_")
        return "ebpf_" + mode2, arch2
    return mode, arch


def walk():
    out = []
    for kind in sorted(os.listdir(ROOT)):
        d = os.path.join(ROOT, kind)
        if not os.path.isdir(d):
            continue
        for base in sorted(os.listdir(d)):
            p = os.path.join(d, base)
            if os.path.isfile(p):
                out.append((kind, base, p, os.path.getsize(p)))
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--keep-arch", default="", help="逗号分隔，如 linux_amd64,windows_amd64（空=全留）")
    ap.add_argument("--keep-mode", default="", help="逗号分隔，如 tcp,ws（空=全留；ebpf 变体按 ebpf_tcp 写）")
    ap.add_argument("--apply", action="store_true", help="真删（默认只列）")
    a = ap.parse_args()
    keep_arch = {x.strip() for x in a.keep_arch.split(",") if x.strip()}
    keep_mode = {x.strip() for x in a.keep_mode.split(",") if x.strip()}

    files = walk()
    total = sum(f[3] for f in files)
    drop = []
    for kind, base, p, size in files:
        mode, arch = split_name(kind, base)
        if keep_arch and arch and arch not in keep_arch:
            drop.append((kind, base, p, size))
            continue
        if keep_mode and mode and mode not in keep_mode:
            drop.append((kind, base, p, size))
    keep = len(files) - len(drop)
    dsize = sum(d[3] for d in drop)
    print("_assets: %d 个文件 / %.1f MB" % (len(files), total / 1e6))
    print("保留 %d 个 / 删除 %d 个（%.1f MB → 预计剩 %.1f MB）"
          % (keep, len(drop), dsize / 1e6, (total - dsize) / 1e6))
    for kind, base, _, size in drop[:40]:
        print("  - %-22s %-28s %6.1f MB" % (kind, base, size / 1e6))
    if len(drop) > 40:
        print("  ... 另有 %d 个" % (len(drop) - 40))
    if not drop:
        return 0
    if not a.apply:
        print("\n（只是预览，加 --apply 真删）")
        return 0
    for kind, base, p, _ in drop:
        os.remove(p)
    left = sum(f[3] for f in walk())
    print("\n已删除 %d 个文件，_assets 现在 %.1f MB" % (len(drop), left / 1e6))
    print("提醒：删完之后跑一次 `python3 tools/payloads.py`，它会按现存模板重新算期望值。")
    return 0


if __name__ == "__main__":
    sys.exit(main())
