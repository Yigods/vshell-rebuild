#!/usr/bin/env python3
"""dp_fuzz.py —— 数据面（监听器）接入流程的健壮性对拍：conf JSON 的各种畸形输入。

做法：建一条 tcp 监听器 → 用真帧（AES-GCM，方向位 0）走完 版本×2 → 会话密钥 →
客户端密钥 → sucs → "conf" → 0x01，然后发一条 `"conf"+[u32 len]+JSON`，看服务端
怎么应答、进程还在不在。

第 88 轮与官方（8083）逐条对拍出来的行为（rebuild 现在逐条一致）：

  | conf JSON                     | 官方行为                                     |
  |-------------------------------|----------------------------------------------|
  | `{}` / `{"HostName":"x"}`     | 正常：回 01 + 16 位 VerifyKey，落库          |
  | `[]` / `123` / `"abc"` /      | **照样登记**（字段零值），回 01 + VerifyKey  |
  | `{"HostName":123}` /          | （能解析成 JSON，只是形状/类型不对 → 不当错）|
  | `{"HostName":null}` /         |                                              |
  | `{"Id":"abc"}`                |                                              |
  | `notjson!!!` / 空串 / 半截 /  | **主进程 panic 退出**（退出码 2、日志啥也不 |
  | 尾随数据 / 尾随逗号 / `null`  | 打），连接直接断，DB 里不留行                |

退出码 2 这一点也是照抄的：官方这边是空指针 panic，rebuild 是 os.Exit(2)。

用法（容器内，/w/dev/cmp/run.sh 起好环境后）：
    cd /w/rebuild && python3 tools/dp_fuzz.py \\
        -base http://127.0.0.1:18084 \\
        -restart "cd /w/rebuild && ./rv -conf conf -db /tmp/rv.db -plugins plugins >> /tmp/rv.log 2>&1 &"

-restart 给的是"被杀之后怎么把服务端重新拉起来"的 shell 命令；不给就只能跑
不杀进程的那几条。
"""
import argparse
import hashlib
import json
import os
import socket
import subprocess
import sys
import time
import urllib.request as u

from cryptography.hazmat.primitives.ciphers.aead import AESGCM

USER, PASS = "admin", "qwe123qwe"
SALT = "dpsalt"
VKEY = "dpvkey11"
VER = b"\x05\x00\x00\x004.9.3"

# name -> (JSON 载荷, 期望：服务端是死是活)
CASES = [
    ("good", '{"HostName":"okhost","UserName":"u1"}', True),
    ("obj", "{}", True),
    ("arr", "[]", True),
    ("num", "123", True),
    ("str", '"abc"', True),
    ("typeerr", '{"HostName":123}', True),
    ("fieldnull", '{"HostName":null}', True),
    ("idnum", '{"Id":"abc"}', True),
    ("null", "null", False),
    ("nullsp", "null ", False),
    ("badjson", "notjson!!!", False),
    ("empty", "", False),
    ("trunc", '{"HostName":', False),
    ("trail", '{"HostName":"x"}{"a":1}', False),
    ("tcomma", '{"HostName":"x",}', False),
]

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


class Cli:
    def __init__(self, base):
        self.base = base
        self.tok = ""

    def call(self, path, body=None, timeout=30):
        r = u.Request(self.base + path, data=json.dumps(body or {}).encode(),
                      headers={"Content-Type": "application/json", "token": self.tok})
        with u.urlopen(r, timeout=timeout) as x:
            return json.loads(x.read() or b"{}")

    def login(self):
        try:
            self.tok = (self.call("/api/login", {"username": USER, "password": PASS}).get("result") or {}).get("token", "")
        except Exception:
            self.tok = ""
        return self.tok

    def alive(self):
        try:
            u.urlopen(self.base + "/api/login", timeout=2)
            return True
        except Exception:
            return bool(self.login())


def enc(key, pt, d=0x00):
    n = bytearray(os.urandom(12))
    n[0] = (n[0] & 0x7f) | d
    ct = AESGCM(key).encrypt(bytes(n), pt, None)
    return len(n + ct).to_bytes(4, "little") + bytes(n) + ct


def read_frames(key, s, secs):
    s.settimeout(0.05)
    end = time.time() + secs
    buf, out = b"", []
    while time.time() < end:
        try:
            d = s.recv(65536)
        except socket.timeout:
            continue
        if not d:
            out.append("<EOF>")
            break
        buf += d
        while len(buf) >= 4:
            n = int.from_bytes(buf[:4], "little")
            if len(buf) < 4 + n:
                break
            body = buf[4:4 + n]
            buf = buf[4 + n:]
            try:
                out.append(AESGCM(key).decrypt(body[:12], body[12:], None).decode("utf-8", "replace"))
            except Exception:
                out.append("<RAW>")
    return out


def run_case(cli, port, key, js, name):
    """返回 (进程是否还活着, 服务端回的帧列表, 新落库的客户端行)"""
    b0 = set(i["Id"] for i in (cli.call("/api/client/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or [])
    s = socket.create_connection(("127.0.0.1", port), timeout=3)
    s.sendall(enc(key, VER) + enc(key, VER))
    read_frames(key, s, 0.5)                                   # 会话密钥
    s.sendall(enc(key, hashlib.md5(VKEY.encode()).hexdigest().encode()))
    read_frames(key, s, 0.6)                                   # sucs
    s.sendall(enc(key, b"conf"))
    read_frames(key, s, 0.4)                                   # 01
    body = js.encode()
    s.sendall(enc(key, b"conf" + len(body).to_bytes(4, "little") + body))
    frames = read_frames(key, s, 0.8)
    try:
        s.close()
    except Exception:
        pass
    time.sleep(0.3)
    live = cli.alive()
    rows = []
    if live:
        try:
            items = (cli.call("/api/client/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
            rows = [(i["Id"], i.get("HostName")) for i in items if i["Id"] not in b0]
        except Exception:
            pass
    return live, frames, rows


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("-base", default="http://127.0.0.1:18084")
    ap.add_argument("-restart", default="", help="杀进程之后用来把服务端重新拉起来的 shell 命令")
    a = ap.parse_args()
    cli = Cli(a.base)
    if not cli.login():
        # 上一次跑完最后一条"杀进程"的用例后服务端本来就是死的，先拉起来。
        if a.restart:
            subprocess.run(a.restart, shell=True)
            t0 = time.time()
            while time.time() - t0 < 20 and not cli.login():
                time.sleep(0.3)
        if not cli.tok:
            print("登录失败：服务端没起来？")
            return 2

    port = 21100 + (os.getpid() % 900)
    key = hashlib.md5(SALT.encode()).hexdigest().encode()

    for name, js, want_alive in CASES:
        if not cli.alive():
            if not a.restart:
                print("  SKIP", name, "（服务端已死且没给 -restart）")
                continue
            subprocess.run(a.restart, shell=True)
            t0 = time.time()
            while time.time() - t0 < 20 and not cli.alive():
                time.sleep(0.3)
            if not cli.alive():
                check(name, False, "重启失败")
                continue
            cli.login()

        cli.call("/api/listener/add", {
            "Remark": "dpfuzz", "ListenAddr": "0.0.0.0:%d" % port,
            "ConnectAddr": "127.0.0.1:%d" % port, "Mode": "tcp", "Vkey": VKEY,
            "EncryptSalt": SALT, "PingInterval": 30, "DisconnectTimeout": 60})
        items = (cli.call("/api/listener/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
        lids = [x["Id"] for x in items if x.get("Remark") == "dpfuzz"]
        if not lids:
            check(name, False, "listener/add 没成功")
            continue
        lid = max(lids)
        cli.call("/api/listener/stop", {"id": lid})
        time.sleep(0.15)
        cli.call("/api/listener/start", {"id": lid})
        time.sleep(0.25)

        live, frames, rows = run_case(cli, port, key, js, name)
        got = "ALIVE" if live else "DEAD"
        want = "ALIVE" if want_alive else "DEAD"
        detail = "payload=%r got=%s frames=%s rows=%s" % (js, got, frames, rows)
        if want_alive:
            # 活着的几条：落库一行、回 01、再回一个 16 位 VerifyKey。
            # （官方的 sucs 有时候晚到 1s 以上，会跟后面的帧挤在一起读出来，
            #  所以不卡帧的顺序，只看有没有 01 + 16 位 key。）
            key_seen = any(len(x) == 16 and x.isalnum() for x in frames)
            good = live and len(rows) == 1 and "\x01" in frames and key_seen
        else:
            good = (not live) and rows == []
        check("%-9s → %s" % (name, want), good, detail)

        if live:
            try:
                for x in items:
                    if x.get("Remark") == "dpfuzz":
                        cli.call("/api/listener/stop", {"id": x["Id"]})
                        cli.call("/api/listener/del", {"id": x["Id"]})
            except Exception:
                pass

    print("合计: PASS=%d FAIL=%d" % (ok, fail))
    return 0 if fail == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
