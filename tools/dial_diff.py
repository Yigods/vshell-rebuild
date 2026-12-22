#!/usr/bin/env python3
"""dial_diff.py —— 服务端主动拨号（/api/client/add）握手对拍：官方 8083 vs rebuild 18084。

假 listen 客户端（python）接受服务端的拨号连接、按真实客户端的顺序回帧，
记录服务端最后一个 4 字节回包（sucs / vkey / limi / …）和 /api/client/add 的响应，
两边逐条比。

帧： [u32 LE len][12B nonce][AES-256-GCM(md5hex(salt) as 32B)ct+tag]
顺序： S>C 会话密钥 → C>S 版本帧×2 → S>C 会话密钥 → C>S 32B 客户端密钥 → S>C 4 字节回包
"""
import hashlib
import json
import os
import socket
import struct
import sys
import re
import threading
import time
import urllib.request as u

from cryptography.hazmat.primitives.ciphers.aead import AESGCM

ORIG = os.environ.get("VS_ORIG", "http://127.0.0.1:8083")
NEW = os.environ.get("VS_NEW", "http://127.0.0.1:18084")
USER, PASS = "admin", "qwe123qwe"


def md5hex(s):
    return hashlib.md5(s.encode()).hexdigest()


def enc(key, pt, d=0x80):
    # 第 100 轮实测：拨号侧（listen 客户端 → 服务端）的 nonce 方向位是 0x80
    # （bit=0 时官方读完第一帧就关连接）；官方自己发的帧方向位是 0。
    n = bytearray(os.urandom(12))
    n[0] = (n[0] & 0x7f) | d
    ct = AESGCM(key).encrypt(bytes(n), pt, None)
    return struct.pack("<I", len(ct) + 12) + bytes(n) + ct


def readn(s, n):
    b = b""
    while len(b) < n:
        d = s.recv(n - len(b))
        if not d:
            raise EOFError("eof")
        b += d
    return b


def read_frame(s):
    ln = struct.unpack("<I", readn(s, 4))[0]
    body = readn(s, ln)
    return body


def dec(key, body):
    n, ct = body[:12], body[12:]
    return AESGCM(key).decrypt(n, ct, None)


def call(base, path, body=None, tok=None):
    r = u.Request(base + path, data=json.dumps(body or {}).encode(),
                  headers={"Content-Type": "application/json"})
    if tok:
        r.add_header("token", tok)
    with u.urlopen(r, timeout=60) as x:
        return json.loads(x.read() or b"{}")


def dial_scenario(base, salt, vkey, k32, extra=None, dirbit=0x80, nver=3):
    """返回 (回包, add 响应 message)。k32 是待发的 32 字节客户端密钥（None=md5hex(vkey)）。

    k32 可以是 bytes，也可以是 bytes 的列表（拆成多帧发）。dirbit=方向位，nver=发几帧版本帧。
    """
    key = md5hex(salt).encode()
    if k32 is None:
        k32 = md5hex(vkey).encode()
    chunks = k32 if isinstance(k32, list) else [k32]
    srv = socket.socket()
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("127.0.0.1", 0))
    srv.listen(4)
    port = srv.getsockname()[1]
    got = {"reply": None, "err": None}

    def acc():
        try:
            c, _ = srv.accept()
        except OSError:
            return
        try:
            c.settimeout(8)
            read_frame(c)                              # S>C 会话密钥
            ver = enc(key, struct.pack("<I", 5) + b"4.9.3", dirbit)
            for _ in range(nver):                      # C>S 版本帧 ×3（官方要 3 帧）
                c.sendall(ver)
                time.sleep(0.25)
            read_frame(c)                              # S>C 会话密钥
            for ch in chunks:                          # C>S 32B 客户端密钥（可拆帧）
                c.sendall(enc(key, ch, dirbit))
            got["reply"] = dec(key, read_frame(c))     # S>C 4 字节回包
        except Exception as e:                          # noqa: BLE001
            got["err"] = "%s: %s" % (type(e).__name__, e)
        finally:
            try:
                c.close()
            except Exception:                           # noqa: BLE001
                pass

    th = threading.Thread(target=acc, daemon=True)
    th.start()
    tok = (call(base, "/api/login", {"username": USER, "password": PASS}).get("result") or {}).get("token", "")
    body = {"ip": "127.0.0.1", "port": port, "tp": "tcp", "salt": salt, "vkey": vkey}
    if extra:
        body.update(extra)
    res = call(base, "/api/client/add", body, tok)
    th.join(timeout=2)
    srv.close()
    rep = got["reply"]
    msg = re.sub(r"127\.0\.0\.1:\d+->127\.0\.0\.1:\d+", "…", str(res.get("message")))
    return (rep.hex() if rep is not None else ("ERR " + str(got["err"])), msg)


def main():
    tok = (call(ORIG, "/api/login", {"username": USER, "password": PASS}).get("result") or {}).get("token", "")
    items = (call(ORIG, "/api/client/list", {"page": 1, "pageSize": 5}, tok).get("result") or {}).get("items") or []
    vk_db = items[0].get("VerifyKey") if items else "x"

    cases = [
        ("vkey_new", "dialdiff", "vk1", None),               # 随便一个没登记过的 vkey
        ("vkey_db", "dialdiff", vk_db, None),                # 用库里某客户端的 VerifyKey 当 vkey
        ("vkey_empty", "dialdiff", "", None),                # 空 vkey
        ("k32_random", "dialdiff", "vk1", b"0123456789abcdef0123456789abcdef"),
        ("k32_zero", "dialdiff", "vk1", b"\x00" * 32),
        ("k32_short", "dialdiff", "vk1", b"short"),
    ]
    cases += [
        ("k32_split", "dialdiff", "vk1", [b"0" * 16, b"1" * 16]),   # 密钥拆两帧
        ("k32_34", "dialdiff", "vk1", b"2" * 34),                   # 34 字节（多 2 字节）
        ("nver2", "dialdiff", "vk1", None),
        ("dir0", "dialdiff", "vk1", None),
    ]
    same = diff = 0
    for name, salt, vkey, k32 in cases:
        kw = {}
        if name == "nver2":
            kw["nver"] = 2
        if name == "dir0":
            kw["dirbit"] = 0
        a = dial_scenario(ORIG, salt, vkey, k32, **kw)
        b = dial_scenario(NEW, salt, vkey, k32, **kw)
        if a == b:
            same += 1
            print("  SAME %-12s %s" % (name, a))
        else:
            diff += 1
            print("  DIFF %-12s\n    官方: %s\n    重建: %s" % (name, a, b))
    print("合计 %d 条: SAME=%d DIFF=%d" % (len(cases), same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
