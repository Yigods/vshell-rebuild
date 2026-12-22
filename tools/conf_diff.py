#!/usr/bin/env python3
"""conf_diff.py —— conf 连接（登记用）的对拍：官方 8083 vs rebuild 18084。

第 95 轮量出来的官方行为：

  * 握手：版本 x2 → 会话密钥 → 客户端密钥 → `sucs`（官方要 0.9~1.5s，它在查 IP
    归属地；rebuild 固定 ~100ms——这条不比时间）
  * `conf` → 立刻回 `01`；`conf`+[u32 len]+JSON → 回 `01` + 16 位 VerifyKey
  * 登记完**不关**这条 conf 连接：实测 15s/35s 都没 EOF，期间开了 chan 也不关
    （rebuild 以前默认 2ms 后自己关，现在改成不关，VSCONFCLOSE=1 可切回）
  * 已经登记过的 conf 连接再收到 `"main"` / `"chan"` / `"conf"` / 随便什么字节：
    都不应答（`"chan"` 不会触发 chan 的 00 时间帧 —— 官方只在 role 未定时认 role 串）
  * 其中**再收到一条 `"conf"` 之后，连接一断整个进程静默退出**（日志一行不打）

用法（容器内，run.sh 起好环境后；最后一条会故意把两侧进程都弄死，放最后跑）：
    cd /w/rebuild && python3 tools/conf_diff.py
"""
import hashlib
import json
import os
import socket
import sys
import time
import urllib.request as u

from cryptography.hazmat.primitives.ciphers.aead import AESGCM

ORIG = os.environ.get("VS_ORIG", "http://127.0.0.1:8083")
NEW = os.environ.get("VS_NEW", "http://127.0.0.1:18084")
USER, PASS = "admin", "qwe123qwe"
SALT, VKEY = "confdiffsalt", "confdiffvkey"
VER = b"\x05\x00\x00\x004.9.3"
K = hashlib.md5(SALT.encode()).hexdigest().encode()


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

    def read(self, secs, stop=None):
        self.s.settimeout(0.02)
        end = time.time() + secs
        out = []
        while time.time() < end:
            try:
                d = self.s.recv(65536)
            except socket.timeout:
                continue
            except OSError:
                out.append("ERR")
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
                    pt = AESGCM(K).decrypt(body[:12], body[12:], None)
                except Exception:
                    pt = b"<RAW>"
                out.append("<KEY>" if len(pt) == 16 and pt.isalnum() else pt.decode("utf8", "replace")[:30])
                if stop and stop(pt):
                    return out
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
        return True
    except Exception:
        return False


def setup(base, port):
    tok = (call(base, "/api/login", {"username": USER, "password": PASS}).get("result") or {}).get("token", "")
    call(base, "/api/listener/add", {
        "Remark": "confdiff", "ListenAddr": "0.0.0.0:%d" % port,
        "ConnectAddr": "127.0.0.1:%d" % port, "Mode": "tcp", "Vkey": VKEY,
        "EncryptSalt": SALT, "PingInterval": 30, "DisconnectTimeout": 60}, tok)
    items = (call(base, "/api/listener/list", {"page": 1, "pageSize": 500}, tok).get("result") or {}).get("items") or []
    lid = max(x["Id"] for x in items if x.get("Remark") == "confdiff")
    call(base, "/api/listener/stop", {"id": lid}, tok)
    time.sleep(0.15)
    call(base, "/api/listener/start", {"id": lid}, tok)
    time.sleep(0.3)


def register(port):
    """走完 握手 + conf + conf+JSON，返回 (连接, 各步输出)。"""
    c = C(port)
    c.s.sendall(enc(VER) + enc(VER))
    c.read(1.0, stop=lambda p: len(p) == 32)
    c.send(hashlib.md5(VKEY.encode()).hexdigest().encode())
    c.read(3.0, stop=lambda p: b"sucs" in p)      # 官方 sucs 要 0.9~1.5s
    c.send(b"conf")
    r1 = c.read(1.0, stop=lambda p: True)
    js = json.dumps({"HostName": "confdiffhost"}).encode()
    c.send(b"conf" + len(js).to_bytes(4, "little") + js)
    r2 = c.read(1.0, stop=lambda p: len(p) == 16)
    return c, r1, r2


def main():
    p1 = 27200 + (os.getpid() % 200)
    p2 = 27400 + (os.getpid() % 200)
    setup(ORIG, p1)
    setup(NEW, p2)
    same = diff = 0

    def cmp(name, a, b):
        nonlocal same, diff
        if a == b:
            same += 1
            print("  SAME %-18s %s" % (name, json.dumps(a)[:70]))
        else:
            diff += 1
            print("  DIFF %-18s\n    官方: %s\n    重建: %s" % (name, json.dumps(a)[:80], json.dumps(b)[:80]))

    # 1) 握手 → conf → 01 → body → 01 + key
    c1, r1a, r2a = register(p1)
    c2, r1b, r2b = register(p2)
    cmp("conf->01", r1a, r1b)
    cmp("body->01+key", r2a, r2b)
    # 2) 登记完不关连接（1.5s 内没有 EOF）
    cmp("stay_open", c1.read(1.5), c2.read(1.5))
    c1.s.close()
    c2.s.close()

    # 3) 登记完再收 main / chan / 垃圾字节：都不应答、连接也不断
    for name, payload in (("after_main", b"main"), ("after_chan", b"chan"), ("after_junk", b"xyzzy")):
        a, _, _ = register(p1)
        b, _, _ = register(p2)
        a.send(payload)
        b.send(payload)
        cmp(name, a.read(0.8), b.read(0.8))
        a.s.close()
        b.s.close()

    # 4) 再收一条 "conf"：不应答；连接一断进程静默退出（最后跑）
    a, _, _ = register(p1)
    b, _, _ = register(p2)
    a.send(b"conf")
    b.send(b"conf")
    cmp("again_conf", a.read(0.8), b.read(0.8))
    a.s.close()
    b.s.close()
    time.sleep(0.8)
    cmp("again_conf+close", ["dead" if not alive(ORIG) else "alive"], ["dead" if not alive(NEW) else "alive"])
    print("合计 %d 条: SAME=%d DIFF=%d" % (same + diff, same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
