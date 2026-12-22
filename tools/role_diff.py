#!/usr/bin/env python3
"""role_diff.py —— role 之后"后续帧怎么读"的对拍（官方 8083 vs 重建版 18084）。

第 93 轮量出来的官方行为（官方拿到 role 之后把连接的后续字节当**字节流**解析，
跨帧拼接，不是"一帧一条消息"）：

  main 连接：按 [u32 LE 长度][消息体] 读 ——
    长度 0 / > 0x20000 → 关连接；读满一条消息也关（消息体一条都不认）；
    字节不够（长度头不全 / 主体不全）→ 挂着等。
  chan 连接：按 7 字节帧头（type + u32 流号 + u16 len）解析 ——
    type=06（开流）→ 官方**进程静默退出**（5 个字节就够；这条放最后跑）；
    type∈{00,03,04,08} 的 len > 4085 → 关连接；
    type=00（ping）且 len=0 → 关连接；
    type=05 按 13 字节整帧算；其它 type 只占 5 字节；
    头不完整 → 挂着等。
  （这两条在 rebuild 里是 internal/core/proto.go 的 roleFeed()。）

用法（容器内，sh /w/dev/cmp/run.sh 起好环境后）：
    cd /w/rebuild && python3 tools/role_diff.py
说明：最后一条 type=06 会把两侧进程都弄死（官方就是这么设计的 bug），跑完要重新
run.sh；本脚本把这条放最后，并且两侧都用它做"进程死没死"的对照。
"""
import hashlib
import json
import os
import socket
import struct
import sys
import time
import urllib.request as u

from cryptography.hazmat.primitives.ciphers.aead import AESGCM

ORIG = os.environ.get("VS_ORIG", "http://127.0.0.1:8083")
NEW = os.environ.get("VS_NEW", "http://127.0.0.1:18084")
USER, PASS = "admin", "qwe123qwe"
SALT, VKEY = "rolediffsalt", "rolediffvkey"
VER = b"\x05\x00\x00\x004.9.3"


def key_of(salt):
    return hashlib.md5(salt.encode()).hexdigest().encode()


K = key_of(SALT)


def enc(pt):
    n = bytearray(os.urandom(12))
    n[0] &= 0x7f
    ct = AESGCM(K).encrypt(bytes(n), pt, None)
    return len(ct + bytes(n)).to_bytes(4, "little") + bytes(n) + ct


class C:
    def __init__(self, port):
        self.s = socket.create_connection(("127.0.0.1", port), timeout=3)
        self.buf = b""

    def send(self, pt):
        self.s.sendall(enc(pt))

    def read(self, secs):
        self.s.settimeout(0.05)
        end = time.time() + secs
        out = []
        while time.time() < end:
            try:
                d = self.s.recv(65536)
            except socket.timeout:
                continue
            except OSError:
                out.append("<EOF>")
                break
            if not d:
                out.append("<EOF>")
                break
            self.buf += d
            while len(self.buf) >= 4:
                n = int.from_bytes(self.buf[:4], "little")
                if len(self.buf) < 4 + n:
                    break
                body = self.buf[4:4 + n]
                self.buf = self.buf[4 + n:]
                try:
                    out.append(AESGCM(K).decrypt(body[:12], body[12:], None))
                except Exception:
                    out.append("<RAW>")
        return out


def call(base, path, body=None, tok=None):
    r = u.Request(base + path, data=json.dumps(body or {}).encode(),
                  headers={"Content-Type": "application/json"})
    if tok:
        r.add_header("token", tok)
    with u.urlopen(r, timeout=30) as x:
        return json.loads(x.read() or b"{}")


def alive(base):
    try:
        u.urlopen(base + "/api/version", timeout=3).read()
        return True
    except u.HTTPError:
        return True      # 404 也算活着
    except Exception:
        return False


def setup(base, port):
    # run.sh 刚起完时 /api/version 能应答，但登录拿到的 token 偶尔还过不了鉴权（401），
    # 这里重试几次。
    tok = ""
    for _ in range(20):
        try:
            tok = (call(base, "/api/login", {"username": USER, "password": PASS}).get("result") or {}).get("token", "")
            call(base, "/api/listener/list", {"page": 1, "pageSize": 1}, tok)
            break
        except Exception:
            time.sleep(0.5)
    call(base, "/api/listener/add", {
        "Remark": "rolediff", "ListenAddr": "0.0.0.0:%d" % port,
        "ConnectAddr": "127.0.0.1:%d" % port, "Mode": "tcp", "Vkey": VKEY,
        "EncryptSalt": SALT, "PingInterval": 30, "DisconnectTimeout": 60}, tok)
    items = (call(base, "/api/listener/list", {"page": 1, "pageSize": 500}, tok).get("result") or {}).get("items") or []
    lid = max(x["Id"] for x in items if x.get("Remark") == "rolediff")
    call(base, "/api/listener/stop", {"id": lid}, tok)
    time.sleep(0.15)
    call(base, "/api/listener/start", {"id": lid}, tok)
    time.sleep(0.25)
    # 用 conf 连接登记一个客户端，拿到 VerifyKey（后面 chan/main 连接要用它的 md5）
    c = C(port)
    c.s.sendall(enc(VER) + enc(VER))
    t0 = time.time()
    while time.time() - t0 < 8.0:
        if any(isinstance(x, bytes) and len(x) == 32 for x in c.read(0.05)):
            break
    c.send(hashlib.md5(VKEY.encode()).hexdigest().encode())
    c.read(0.4)
    c.send(b"conf")
    c.read(0.2)
    js = json.dumps({"HostName": "rolediffhost"}).encode()
    c.send(b"conf" + len(js).to_bytes(4, "little") + js)
    vk = None
    t0 = time.time()
    while time.time() - t0 < 8.0 and not vk:
        for x in c.read(0.1):
            if isinstance(x, bytes) and len(x) == 16 and x.isalnum():
                vk = x.decode()
    c.s.close()
    ck = hashlib.md5(vk.encode()).hexdigest().encode()
    return lid, tok, ck


def hs(port, ck):
    c = C(port)
    c.s.sendall(enc(VER) + enc(VER))
    t0 = time.time()
    while time.time() - t0 < 8.0:
        if any(isinstance(x, bytes) and len(x) == 32 for x in c.read(0.05)):
            break
    c.send(ck)
    t0 = time.time()
    # 官方 sucs 前有一次 IP 归属地查询（opendata.baidu.com）——网络不通时会拖到几秒，
    # 等太短就会把 sucs 当成"后续帧的回复"（表现为 ["sucs","<EOF>"] 这种假 DIFF）。
    while time.time() - t0 < 8.0:
        o = c.read(0.05)
        if any(isinstance(x, bytes) and b"sucs" in x for x in o):
            break
    return c


def run_case(port, ck, role, seq, wait=0.7):
    c = hs(port, ck)
    c.send(role.encode())
    c.read(0.3)
    for p in seq:
        c.send(p)
        time.sleep(0.05)
    out = c.read(wait)
    c.s.close()
    return [x.decode("utf8", "replace") if isinstance(x, bytes) else x for x in out]


def h(t, st, n):
    return bytes([t]) + st.to_bytes(4, "little") + n.to_bytes(2, "little")


def u32(n):
    return struct.pack("<I", n)


CASES = [
    # ---- main：字节流 [u32 len][body] ----
    ("main", "1byte", [b"x"]),
    ("main", "3byte", [b"abc"]),
    ("main", "len0", [u32(0)]),
    ("main", "len1_wait", [u32(1)]),
    ("main", "len1_body", [u32(1), b"A"]),
    ("main", "len2_obj", [u32(2) + b"{}"]),
    ("main", "len4_abcd", [u32(4) + b"abcd"]),
    ("main", "len16_body", [u32(16), b"A" * 16]),
    ("main", "len0x10000", [u32(0x10000)]),
    ("main", "len0x10001", [u32(0x10001)]),
    ("main", "len0x20000", [u32(0x20000)]),
    ("main", "len0x100000", [u32(0x100000)]),
    ("main", "len_ffffffff", [u32(0xffffffff)]),
    ("main", "split_head2", [u32(4)[:2], u32(4)[2:] + b"abcd"]),
    ("main", "split_body", [u32(2), b"A", b"B"]),
    ("main", "two_msgs", [u32(2) + b"{}", u32(2) + b"{}"]),
    ("main", "json_obj", [u32(2) + b"{}"]),
    ("main", "json_cand", [u32(17) + b'{"HostName": "h" }']),
    # ---- chan：7 字节帧头流 ----
    ("chan", "1byte", [b"x"]),
    ("chan", "4byte", [b"\x00\x00\x00\x00"]),
    ("chan", "6byte_obj", [b"\x02\x00\x00\x00{}"]),
    ("chan", "twelve", [b"0123456789ab"]),
    ("chan", "hundred_a", [b"a" * 100]),
    ("chan", "ctl1", [h(1, 0xffffffff, 0)]),
    ("chan", "ctl3", [h(3, 0xffffffff, 0)]),
    ("chan", "ctl7", [h(7, 0xffffffff, 0)]),
    ("chan", "ctl9", [h(9, 0xffffffff, 0)]),
    ("chan", "t1_4086", [h(1, 1, 4086)]),
    ("chan", "t5_13b", [h(5, 1, 0) + b"\x00" * 8]),
    ("chan", "t3_4085", [h(3, 1, 4085)]),
    ("chan", "t3_4086", [h(3, 1, 4086)]),
    ("chan", "t4_4086", [h(4, 1, 4086)]),
    ("chan", "t0_4085", [h(0, 1, 4085)]),
    ("chan", "t0_4086", [h(0, 1, 4086)]),
    ("chan", "t8_4086", [h(8, 1, 4086)]),
    ("chan", "t0_n0", [h(0, 1, 0)]),
    ("chan", "t0_n0_ff", [h(0, 0xffffffff, 0)]),
    ("chan", "unknown_13", [h(0xff, 1, 0) + b"\x00" * 6]),
    ("chan", "split_over", [h(3, 1, 4160)[:4], h(3, 1, 4160)[4:]]),
    ("chan", "split_ok", [h(3, 1, 4)[:4], h(3, 1, 4)[4:]]),
    ("chan", "ping_ok", [h(0, 0xffffffff, 30), b"2026-12-16T05:00:00.000000000Z"]),
    ("chan", "ping_n3", [h(0, 0xffffffff, 3), b"abc"]),
    ("chan", "ping_len_mismatch", [h(0, 0xffffffff, 30), b"abc"]),
]


def main():
    p1 = 26000 + (os.getpid() % 300)
    p2 = 26400 + (os.getpid() % 300)
    lid1, tok1, ck1 = setup(ORIG, p1)
    lid2, tok2, ck2 = setup(NEW, p2)
    same = diff = 0
    for role, name, seq in CASES:
        a = run_case(p1, ck1, role, seq)
        b = run_case(p2, ck2, role, seq)
        if a == b:
            same += 1
            print("  SAME %-4s %-16s %s" % (role, name, json.dumps(a)[:56]))
        else:
            diff += 1
            print("  DIFF %-4s %-16s\n    官方: %s\n    重建: %s" % (role, name, json.dumps(a)[:70], json.dumps(b)[:70]))
    # 最后跑 type=06：两侧进程都会静默退出
    dead1 = dead2 = False
    for p, ck, tag in ((p1, ck1, "官方"), (p2, ck2, "重建")):
        try:
            run_case(p, ck, "chan", [h(6, 1, 0)], wait=1.0)
        except Exception:
            pass
        time.sleep(0.5)
    dead1 = not alive(ORIG)
    dead2 = not alive(NEW)
    if dead1 == dead2:
        same += 1
        print("  SAME chan type06_crash    进程退出=%s" % dead1)
    else:
        diff += 1
        print("  DIFF chan type06_crash    官方退出=%s 重建退出=%s" % (dead1, dead2))
    print("合计 %d 条: SAME=%d DIFF=%d" % (len(CASES) + 1, same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
