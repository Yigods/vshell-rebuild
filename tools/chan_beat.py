#!/usr/bin/env python3
"""chan_beat.py —— chan 连接上的服务端心跳节奏对拍（第 89 轮实测）。

做法：登记一个客户端 → 用它的 md5(VerifyKey) 开一条 chan 连接 → 发 "chan" 这一帧
（之后什么也不发），看服务端主动发什么；再发一帧客户端 ping（00 + 客户端时间，
**头帧和载荷帧是两个帧**），看服务端的应答。

官方（8083）实测：

  拿到 role=chan 后 **立刻**（~1ms）发一帧 00 + 服务端时间（RFC3339Nano，30 字节），
  之后每 **10s** 再发一帧（0.000s / 10.002s）；
  客户端 ping 上来只回一帧 **08**（把客户端时间原样送回）——不再跟着发 00。

以前 rebuild 的默认档是"收到 ping 回 08 + 00"、并且 role=chan 之后什么都不发，
两边看起来都像"08+00"，但那是因为官方的 00 本来就在 role 那一刻发出来了（跟
客户端的 ping 只差零点几毫秒，抓包上粘在一起）。

用法（容器内）：
    python3 tools/chan_beat.py -base http://127.0.0.1:18084
可加 -ticker 10 再验证 10s 周期那一笔（会多等 10 秒）。
"""
import argparse
import hashlib
import json
import os
import socket
import sys
import time
import urllib.request as u

from cryptography.hazmat.primitives.ciphers.aead import AESGCM

SALT = "chanbeatsalt"
VKEY = "chanbeatvk1"
VER = b"\x05\x00\x00\x004.9.3"
USER, PASS = "admin", "qwe123qwe"

ok = 0
fail = 0


def check(desc, cond, detail=""):
    global ok, fail
    if cond:
        ok += 1
        print("  PASS", desc)
    else:
        fail += 1
        print("  FAIL", desc, detail)


class Conn:
    def __init__(self, port, key):
        self.s = socket.create_connection(("127.0.0.1", port), timeout=3)
        self.key = key
        self.buf = b""

    def enc(self, pt):
        n = bytearray(os.urandom(12))
        n[0] &= 0x7f                      # 客户端→服务端方向位是 0
        ct = AESGCM(self.key).encrypt(bytes(n), pt, None)
        b = bytes(n) + ct
        return len(b).to_bytes(4, "little") + b

    def send(self, pt):
        self.s.sendall(self.enc(pt))

    def read(self, secs):
        self.s.settimeout(0.03)
        end = time.time() + secs
        out = []
        while time.time() < end:
            try:
                d = self.s.recv(65536)
            except socket.timeout:
                continue
            if not d:
                out.append((time.time(), None, None))
                break
            self.buf += d
            while len(self.buf) >= 4:
                n = int.from_bytes(self.buf[:4], "little")
                if len(self.buf) < 4 + n:
                    break
                body = self.buf[4:4 + n]
                self.buf = self.buf[4 + n:]
                try:
                    out.append((time.time(), AESGCM(self.key).decrypt(body[:12], body[12:], None), None))
                except Exception:
                    out.append((time.time(), b"<RAW>", None))
        return out


def handshake(port, key, clientkey):
    c = Conn(port, key)
    c.s.sendall(c.enc(VER) + c.enc(VER))
    t0 = time.time()
    while time.time() - t0 < 2.0:
        if any(p and len(p) == 32 for _, p, _ in c.read(0.05)):
            break
    c.send(clientkey)
    t0 = time.time()
    while time.time() - t0 < 2.5:
        if any(p == b"sucs" for _, p, _ in c.read(0.05)):
            break
    return c


def classify(frames):
    """把 (t, payload) 拆成 [(t, 帧类型, 载荷)]，头帧(7 字节)和载荷帧成对。"""
    out = []
    i = 0
    while i < len(frames):
        t, p, _ = frames[i]
        if p is None:
            out.append((t, "EOF", b""))
            i += 1
            continue
        if len(p) == 7 and p[0] in (0x00, 0x08) and p[1:5] == b"\xff\xff\xff\xff":
            body = b""
            if i + 1 < len(frames) and len(frames[i + 1][1]) == int.from_bytes(p[5:7], "little"):
                body = frames[i + 1][1]
                i += 1
            out.append((t, "00" if p[0] == 0 else "08", body))
        else:
            out.append((t, "?", p))
        i += 1
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("-base", default="http://127.0.0.1:18084")
    ap.add_argument("-ticker", type=float, default=0, help="再验证 N 秒周期那一笔（0=不验）")
    a = ap.parse_args()
    base = a.base

    state = {"tok": ""}

    def call(path, body=None, timeout=30):
        r = u.Request(base + path, data=json.dumps(body or {}).encode(),
                      headers={"Content-Type": "application/json", "token": state["tok"]})
        with u.urlopen(r, timeout=timeout) as x:
            return json.loads(x.read() or b"{}")

    state["tok"] = (call("/api/login", {"username": USER, "password": PASS}).get("result") or {}).get("token", "")
    if not state["tok"]:
        print("登录失败")
        return 2

    port = 24000 + (os.getpid() % 500)
    call("/api/listener/add", {"Remark": "chanbeat", "ListenAddr": "0.0.0.0:%d" % port,
          "ConnectAddr": "127.0.0.1:%d" % port, "Mode": "tcp", "Vkey": VKEY, "EncryptSalt": SALT,
          "PingInterval": 30, "DisconnectTimeout": 60})
    items = (call("/api/listener/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
    lids = [x["Id"] for x in items if x.get("Remark") == "chanbeat"]
    lid = max(lids)
    call("/api/listener/stop", {"id": lid}); time.sleep(0.1)
    call("/api/listener/start", {"id": lid}); time.sleep(0.2)

    key = hashlib.md5(SALT.encode()).hexdigest().encode()
    try:
        # 登记一个客户端，拿回 VerifyKey
        c = handshake(port, key, hashlib.md5(VKEY.encode()).hexdigest().encode())
        c.send(b"conf"); c.read(0.4)
        js = json.dumps({"HostName": "chanbeathost"}).encode()
        c.send(b"conf" + len(js).to_bytes(4, "little") + js)
        vk = None
        t0 = time.time()
        while time.time() - t0 < 2.0 and not vk:
            for _, p, _ in c.read(0.1):
                if p and len(p) == 16 and p.isalnum():
                    vk = p.decode()
        c.s.close()
        check("conf 登记拿到 VerifyKey", bool(vk), vk)
        if not vk:
            return 1

        cc = handshake(port, key, hashlib.md5(vk.encode()).hexdigest().encode())
        t_chan = time.time()
        cc.send(b"chan")
        fr = classify(cc.read(0.6))
        first = fr[0] if fr else None
        check("channel: role=chan 后立刻收到 00（服务端时间）",
              bool(first) and first[1] == "00" and first[0] - t_chan < 0.3 and
              first[2].startswith(b"20") and first[2].endswith(b"Z"),
              str([(round(t - t_chan, 3), k, b[:32]) for t, k, b in fr]))
        if first and first[1] == "00":
            check("channel: 00 的载荷是 30 字节 RFC3339Nano", len(first[2]) == 30, first[2])

        # 客户端 ping：头帧 + 载荷帧（两个帧）
        body = b"2026-12-16T00:00:00.000000000Z"
        t_ping = time.time()
        cc.send(b"\x00\xff\xff\xff\xff" + len(body).to_bytes(2, "little"))
        cc.send(body)
        fr2 = classify(cc.read(0.5))
        kinds = [k for _, k, _ in fr2]
        check("channel: 客户端 ping 后只回一帧 08（回显客户端时间）",
              kinds == ["08"] and fr2[0][2] == body,
              str([(round(t - t_ping, 3), k, b[:32]) for t, k, b in fr2]))

        if a.ticker > 0:
            fr3 = classify(cc.read(a.ticker + 1.5))
            got = [t - t_ping for t, k, _ in fr3 if k == "00"]
            check("channel: %.0fs 周期那一笔 00" % a.ticker,
                  len(got) == 1 and abs(got[0] - a.ticker) < 1.0,
                  str([round(x, 2) for x in got]))
        cc.s.close()
    finally:
        try:
            call("/api/listener/stop", {"id": lid})
            call("/api/listener/del", {"id": lid})
        except Exception:
            pass

    print("合计: PASS=%d FAIL=%d" % (ok, fail))
    return 0 if fail == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
