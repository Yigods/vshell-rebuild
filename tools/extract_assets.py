#!/usr/bin/env python3
"""从官方二进制里把 go:embed 的载荷资产原样抽出来。

原理：Go 的 embed.FS 在 .rodata 里是一串 48 字节记录
      (namePtr u64, nameLen u64, dataPtr u64, dataLen u64, hash[16])
      指针是加载后的虚拟地址，VA = 文件偏移 + 0x10000。
用法：
      python3 tools/extract_assets.py <官方二进制> _assets
"""
import os
import re
import struct
import sys

VA_DELTA = 0x10000
NAME_RE = re.compile(rb'^[A-Za-z0-9_.\-]+(/[A-Za-z0-9_.\-]+)+$')


def main(bin_path, out_dir):
    d = open(bin_path, 'rb').read()
    n = len(d)

    def u64(o):
        return struct.unpack_from('<Q', d, o)[0]

    def record(off):
        if off + 48 > n:
            return None
        np, nl, dp, dl = u64(off), u64(off + 8), u64(off + 16), u64(off + 24)
        if not (4 <= nl <= 200 and 0 < dl <= 60 * 1024 * 1024):
            return None
        no, do = np - VA_DELTA, dp - VA_DELTA
        if not (0 <= no < n - nl and 0 <= do < n and do + dl <= n):
            return None
        name = d[no:no + nl]
        if not NAME_RE.match(name):
            return None
        return name.decode(), do, dl

    found = {}
    i = 0
    while i < n - 48:
        if record(i):
            j, recs = i, []
            while True:
                r = record(j)
                if not r:
                    break
                recs.append(r)
                j += 48
            if len(recs) >= 2:
                for name, do, dl in recs:
                    found.setdefault(name, (do, dl))
                i = j
                continue
        i += 8

    total = 0
    for name, (off, ln) in sorted(found.items()):
        path = os.path.join(out_dir, name)
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, 'wb') as f:
            f.write(d[off:off + ln])
        total += ln
    print("抽出 %d 个资产, 共 %.1f MB -> %s" % (len(found), total / 1048576, out_dir))


if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2] if len(sys.argv) > 2 else "_assets")
