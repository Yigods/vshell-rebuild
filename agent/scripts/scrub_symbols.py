#!/usr/bin/env python3
"""二进制符号/类型包路径字符串等长混淆（不改动任何偏移、长度前缀或 NUL 终止符）。

原理：
  Go 二进制 pclntab 的 funcnametab 存 NUL 分隔函数名；types 段的 reflect 类型名有长度前缀。
  只要把形如 "core/internal/agent.xxx" 的 ASCII token 原地覆盖为**严格相同长度**的随机
  ASCII 字母数字字符串（保留边界前后字节完全不动，不额外添加或移除 \x00），无论该串在
  funcnametab 还是带长度前缀的 types 池里，长度与结构都保持 100% 合法，运行时不受影响。
  每个文件使用独立随机种子生成映射，同一原串映射到同一混淆串，不同模板之间哈希进一步分化。
"""
import os
import random
import re
import sys

# 匹配自研包路径开头的函数/类型字符串 token（仅可打印 ASCII 标识符字符，遇到 \x00 或长度字节自然停止）
TOKEN_RE = re.compile(rb"core/(?:internal/[a-zA-Z0-9_]+|cmd/[a-zA-Z0-9_/-]+)(?:[A-Za-z0-9_.()*/-]*[A-Za-z0-9_])*")
ALPHABET = b"abcdefghijklmnopqrstuvwxyz0123456789"
FIRST = b"abcdefghijklmnopqrstuvwxyz"


def scrub_file(path):
    d = open(path, "rb").read()
    rng = random.Random(int.from_bytes(os.urandom(16), "big") ^ len(d))
    mapping = {}
    out = bytearray(d)
    count = 0

    def rand_name(n):
        first = FIRST[rng.randrange(len(FIRST)):][:1]
        rest = bytes(ALPHABET[rng.randrange(len(ALPHABET))] for _ in range(n - 1))
        return first + rest

    for m in TOKEN_RE.finditer(d):
        tok = m.group(0)
        if tok not in mapping:
            mapping[tok] = rand_name(len(tok))
        rep = mapping[tok]
        if len(rep) != len(tok):
            raise RuntimeError("length mismatch")
        out[m.start():m.end()] = rep
        count += 1

    with open(path, "wb") as f:
        f.write(out)
    return count, len(mapping)


if __name__ == "__main__":
    for p in sys.argv[1:]:
        c, u = scrub_file(p)
        print(f"scrub_symbols: {os.path.basename(p)} replaced {c} occurrences ({u} unique tokens)")
