#!/usr/bin/env python3
"""tunproxy_diff.py —— 隧道端口上的「代理协议」逐字节对拍（官方 8083 vs 重建 18084）。

隧道 Mode=socks5 / http 时，**代理协议是服务端自己做的**（第 74 轮抓包实录）：
  用户 ── socks5 greeting/request ──▶ 服务端（自己回 05 00 / 05 00 00 01 <本端IP><端口>）
  服务端 ── 06/03(参数帧 Host=目标) + 03(裸数据) ──▶ 客户端（fakeclient 原样回显）
这个工具把各种「正常 + 畸形」的 socks5 / HTTP 代理输入打给两侧的隧道端口，
把服务端吐回来的字节原样录下来，逐条比 SAME / DIFF。

用法（容器内，两侧都起着：sh /w/dev/cmp/run.sh）:
    python3 tools/tunproxy_diff.py
    python3 tools/tunproxy_diff.py -v
"""
import argparse
import json
import os
import random
import shutil
import socket
import struct
import subprocess
import sys
import time
import urllib.request as u

ORIG = os.environ.get("VS_ORIG", "http://127.0.0.1:8083")
NEW = os.environ.get("VS_NEW", "http://127.0.0.1:18084")
USER, PASSWD = "admin", "qwe123qwe"
DUMP = "/tmp/tunp_dump"
verbose = False


def post(base, path, body=None, tok=None, timeout=30):
    data = json.dumps(body or {}).encode()
    r = u.Request(base + path, data=data, headers={"Content-Type": "application/json"})
    if tok:
        r.add_header("token", tok)
    try:
        with u.urlopen(r, timeout=timeout) as x:
            return json.loads(x.read() or b"{}")
    except Exception as e:  # noqa: BLE001
        return {"code": -999, "message": repr(e)}


def free_port(lo=27000, hi=30000):
    # 随机挑：顺序扫每次都拿到同一个最近刚释放的端口，官方/重建那边还没放掉就会
    # 撞 "port open failed"（表现为一条用例空手 CLOSED 的假 DIFF）。
    for _ in range(200):
        p = random.randrange(lo, hi)
        s = socket.socket()
        s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        try:
            s.bind(("0.0.0.0", p))
            s.close()
            return p
        except OSError:
            s.close()
    raise SystemExit("no free port")


def build_fakeclient():
    here = os.path.dirname(os.path.abspath(__file__))
    src = os.path.join(here, "fakeclient", "main.go")
    if os.path.exists("/tmp/fakeclient") and os.path.getmtime("/tmp/fakeclient") >= os.path.getmtime(src):
        return "/tmp/fakeclient"
    subprocess.run(["/usr/local/go/bin/go", "build", "-o", "/tmp/fakeclient",
                    "./tools/fakeclient"], check=True, cwd=os.path.dirname(here))
    return "/tmp/fakeclient"


def probe(port, payload, wait=0.5, keep_open=False):
    """把 payload 打给隧道端口，返回 (收到的字节, 是否被对端关掉)。"""
    try:
        s = socket.create_connection(("127.0.0.1", port), timeout=5)
    except Exception as e:  # noqa: BLE001
        return b"<connect %s>" % type(e).__name__.encode(), True
    out = b""
    closed = False
    try:
        if payload:
            try:
                s.sendall(payload)
            except Exception:  # noqa: BLE001
                pass
        if not keep_open:
            try:
                s.shutdown(socket.SHUT_WR)
            except Exception:  # noqa: BLE001
                pass
        s.settimeout(wait)
        while True:
            try:
                d = s.recv(4096)
            except socket.timeout:
                break
            except Exception:  # noqa: BLE001
                break
            if not d:
                closed = True
                break
            out += d
            if len(out) > 8192:
                break
    finally:
        try:
            s.close()
        except Exception:  # noqa: BLE001
            pass
    return out, closed


def g5(*methods):
    """socks5 greeting：05 NM METHODS..."""
    return bytes([5, len(methods)]) + bytes(methods)


def s5req(cmd, atyp, addr, port):
    return bytes([5, cmd, 0, atyp]) + addr + struct.pack(">H", port)


IP4 = socket.inet_aton("127.0.0.1")
IP6 = socket.inet_pton(socket.AF_INET6, "::1")
# 域名长度字节必须是 11（0x0b）。以前写成 0x09，官方解析成 "example.c" + 端口 "om"，
# 结果"多出 2 字节"的假象（其实是我们把尾巴当端口字节回显）；第 128 轮改正。
DOM = b"\x0bexample.com"


def socks_cases():
    """(名字, 先发的字节, 之后可选再发一段)"""
    return [
        ("greet noauth", g5(0), None),
        ("greet noauth+userpass", g5(0, 2), None),
        ("greet userpass+noauth", g5(2, 0), None),
        ("greet only userpass", g5(2), None),
        ("greet no methods", b"\x05\x00", None),
        ("greet socks4", b"\x04\x01\x00\x50" + IP4 + b"\x00", None),
        ("greet ver6", b"\x06\x01\x00", None),
        ("greet 1 byte", b"\x05", None),
        ("greet empty", b"", None),
        ("connect ipv4", g5(0) + s5req(1, 1, IP4, 8080), None),
        ("connect domain", g5(0) + s5req(1, 3, DOM, 80), None),
        ("connect domain badlen", g5(0) + s5req(1, 3, b"\x09example.com", 80), None),
        ("connect ipv6", g5(0) + s5req(1, 4, IP6, 80), None),
        ("bind ipv4", g5(0) + s5req(2, 1, IP4, 8080), None),
        ("udp assoc ipv4", g5(0) + s5req(3, 1, IP4, 8080), None),
        ("req atyp 7", g5(0) + s5req(1, 7, IP4, 8080), None),
        ("req ver6", g5(0) + bytes([6, 1, 0, 1]) + IP4 + struct.pack(">H", 80), None),
        ("req truncated", g5(0) + b"\x05\x01\x00\x01", None),
        ("greet then data", g5(0) + b"HELLO-DATA", None),
        # 隧道配了 Username/Password 的 auth 组（RFC1929）：
        ("auth greet", g5(0), {"user": "uu", "password": "pp"}),
        ("auth ok", g5(0) + b"\x01\x02uu\x02pp" + s5req(1, 1, IP4, 8080),
         {"user": "uu", "password": "pp"}),
        ("auth badpass", g5(0) + b"\x01\x02uu\x02xx", {"user": "uu", "password": "pp"}),
        ("auth baduser", g5(0) + b"\x01\x02zz\x02pp", {"user": "uu", "password": "pp"}),
        ("auth ver2", g5(0) + b"\x02\x02uu\x02pp", {"user": "uu", "password": "pp"}),
        ("auth no-auth-method", g5(0) + s5req(1, 1, IP4, 8080),
         {"user": "uu", "password": "pp"}),
    ]


AUTH_GET = b"GET http://127.0.0.1:9/a.txt HTTP/1.0\r\nHost: 127.0.0.1:9\r\n" \
    b"Proxy-Authorization: Basic dXU6cHA=\r\n\r\n"
AUTH_GET_BAD = b"GET http://127.0.0.1:9/a.txt HTTP/1.0\r\nHost: 127.0.0.1:9\r\n" \
    b"Proxy-Authorization: Basic dXU6eHg=\r\n\r\n"
AUTH_CONNECT = b"CONNECT 127.0.0.1:443 HTTP/1.1\r\nHost: 127.0.0.1:443\r\n" \
    b"Proxy-Authorization: Basic dXU6cHA=\r\n\r\n"


def http_cases():
    return [
        ("get absolute", b"GET http://127.0.0.1:9/a.txt HTTP/1.0\r\nHost: 127.0.0.1:9\r\n\r\n", None),
        ("get absolute 1.1", b"GET http://127.0.0.1:9/a.txt HTTP/1.1\r\nHost: 127.0.0.1:9\r\n\r\n", None),
        ("connect", b"CONNECT 127.0.0.1:443 HTTP/1.1\r\nHost: 127.0.0.1:443\r\n\r\n", None),
        ("get origin form", b"GET /a.txt HTTP/1.0\r\nHost: 127.0.0.1:9\r\n\r\n", None),
        ("post absolute", b"POST http://127.0.0.1:9/p HTTP/1.0\r\nContent-Length: 3\r\n\r\nabc", None),
        ("garbage", b"HELLO\r\n\r\n", None),
        ("incomplete", b"GET http://", None),
        ("empty", b"", None),
        ("absolute https", b"GET https://127.0.0.1:9/a.txt HTTP/1.0\r\n\r\n", None),
        ("host no port", b"GET http://example.com/x HTTP/1.0\r\nHost: example.com\r\n\r\n", None),
        ("lowercase method", b"get http://127.0.0.1:9/a.txt HTTP/1.0\r\n\r\n", None),
        ("percent path", b"GET http://127.0.0.1:9/a%20b?x=1 HTTP/1.0\r\n\r\n", None),
        # 隧道配了 Username/Password 的 HTTP 代理认证组（408/401 页逐字节对拍）：
        ("auth get noauth", b"GET http://127.0.0.1:9/a.txt HTTP/1.0\r\nHost: 127.0.0.1:9\r\n\r\n",
         {"user": "uu", "password": "pp"}),
        ("auth get ok", AUTH_GET, {"user": "uu", "password": "pp"}),
        ("auth get wrong", AUTH_GET_BAD, {"user": "uu", "password": "pp"}),
        ("auth connect noauth", b"CONNECT 127.0.0.1:443 HTTP/1.1\r\nHost: 127.0.0.1:443\r\n\r\n",
         {"user": "uu", "password": "pp"}),
        ("auth connect ok", AUTH_CONNECT, {"user": "uu", "password": "pp"}),
    ]


class Side:
    """一侧的服务端：建监听器 + 每用例一个新 fakeclient/tunnel（官方一次连上之后
    后续用例会退化：流/通道被占，所以必须逐用例重起，结果才确定）。"""

    def __init__(self, base, tag, fc):
        self.base, self.tag, self.fc = base, tag, fc
        self.tok = (post(base, "/api/login", {"username": USER, "password": PASSWD})
                    .get("result") or {}).get("token")
        if not self.tok:
            raise SystemExit("登录失败: " + base)
        self.lport = free_port()
        self.vkey = "tp" + tag + os.urandom(4).hex() + "v"
        self.salt = "tpsalt"
        post(base, "/api/listener/add", {
            "Remark": tag, "ListenAddr": "0.0.0.0:%d" % self.lport,
            "ConnectAddr": "127.0.0.1:%d" % self.lport, "Mode": "tcp",
            "Vkey": self.vkey, "EncryptSalt": self.salt,
            "PingInterval": 30, "DisconnectTimeout": 60}, self.tok)
        items = (post(base, "/api/listener/list", {"page": 1, "pageSize": 500}, self.tok)
                 .get("result") or {}).get("items") or []
        lids = [x["Id"] for x in items if x.get("Remark") == tag]
        self.lid = max(lids) if lids else 0
        post(base, "/api/listener/start", {"id": self.lid}, self.tok)

    def new_listener(self):
        """每个用例一套全新的 listener + vkey（官方对同一个 client 反复上线会复用
        旧行、旧 chan，状态会串味）。返回 (lid, vkey, salt)。"""
        port = free_port()
        vkey = "tp" + self.tag + os.urandom(4).hex() + "v"
        salt = "tpsalt"
        post(self.base, "/api/listener/add", {
            "Remark": self.tag, "ListenAddr": "0.0.0.0:%d" % port,
            "ConnectAddr": "127.0.0.1:%d" % port, "Mode": "tcp",
            "Vkey": vkey, "EncryptSalt": salt,
            "PingInterval": 30, "DisconnectTimeout": 60}, self.tok)
        items = (post(self.base, "/api/listener/list", {"page": 1, "pageSize": 500}, self.tok)
                 .get("result") or {}).get("items") or []
        lids = [x["Id"] for x in items if x.get("Remark") == self.tag]
        lid = max(lids) if lids else 0
        post(self.base, "/api/listener/start", {"id": lid}, self.tok)
        return lid, port, vkey, salt

    def drop_listener(self, lid):
        post(self.base, "/api/listener/stop", {"id": lid}, self.tok)
        post(self.base, "/api/listener/del", {"id": lid}, self.tok)

    def client(self, port, vkey, salt):
        """起一个 fakeclient，返回 (proc, cid)。"""
        os.makedirs(DUMP, exist_ok=True)
        its = (post(self.base, "/api/client/list", {"page": 1, "pageSize": 300}, self.tok)
               .get("result") or {}).get("items") or []
        id_before = max([i["Id"] for i in its] or [0])
        proc = subprocess.Popen(
            [self.fc, "-addr", "127.0.0.1:%d" % port, "-vkey", vkey,
             "-salt", salt, "-keep", "300s", "-ping", "2s",
             "-ver", "hex:05000000|4.9.3", "-dump", DUMP, "-reply", "TP-REPLY",
             "-tag", self.tag, "-host", self.tag, "-chans", "1"],
            stdout=subprocess.DEVNULL, stderr=subprocess.STDOUT)
        # 认人必须用**这一轮独有的 vkey**：HostName 全都叫 self.tag，上一轮的旧行
        # 还没被标离线时，按 HostName 挑会挑到死客户端（→ 隧道没 chan，假 DIFF）。
        cid = 0
        for _ in range(60):
            its = (post(self.base, "/api/client/list", {"page": 1, "pageSize": 500}, self.tok)
                   .get("result") or {}).get("items") or []
            fr = [i for i in its if i.get("IsConnect") and i.get("VerifyKey") == vkey]
            if fr:
                cid = max(fr, key=lambda i: i["Id"])["Id"]
                break
            time.sleep(0.2)
        return proc, cid

    def one(self, mode, payload, user=None, password=None):
        lid, lport, vkey, salt = self.new_listener()
        proc, cid = self.client(lport, vkey, salt)
        try:
            if not cid:
                return (b"<no-client>", False, False)
            # 等它把 chan 也开起来（在线之后 chan 还要一会儿），否则官方那边
            # 隧道连不上客户端、成功应答（回调里才发）就不来。
            time.sleep(0.8)
            remark = "%s-%s" % (self.tag, mode)
            # 隧道端口要真的听起来（start 回 success 也可能内部 "port open failed"）
            tid = 0
            tport = 0
            for _ in range(3):
                tport = free_port()
                body = {"Remark": remark, "Mode": mode, "ClientId": cid,
                        "Port": tport, "Target": "127.0.0.1:1"}
                if user:
                    body["Username"] = user
                    body["Password"] = password or ""
                r = post(self.base, "/api/tunnel/add", body, self.tok)
                if r.get("code") != 0:
                    return (b"<add " + str(r.get("message")).encode() + b">", False, False)
                items = (post(self.base, "/api/tunnel/list", {"page": 1, "pageSize": 500}, self.tok)
                         .get("result") or {}).get("items") or []
                rows = [x["Id"] for x in items if x.get("Remark") == remark]
                tid = max(rows) if rows else 0
                post(self.base, "/api/tunnel/start", {"id": tid}, self.tok)
                okport = False
                dl = time.time() + 1.0
                while time.time() < dl:
                    try:
                        cs = socket.create_connection(("127.0.0.1", tport), timeout=0.3)
                        cs.close()
                        okport = True
                        break
                    except OSError:
                        time.sleep(0.05)
                if okport:
                    break
                post(self.base, "/api/tunnel/stop", {"id": tid}, self.tok)
                post(self.base, "/api/tunnel/del", {"id": tid}, self.tok)
                tid = 0
            if not tid:
                return (b"<no-port>", False, False)
            time.sleep(0.3)
            b, cl = probe(tport, payload, wait=2.0, keep_open=True)
            b = b.replace(struct.pack(">H", tport), b"\x00\x00")
            b = b.replace(struct.pack("<H", tport), b"\x00\x00")
            echoed = bool(payload) and payload in b
            core = b.replace(payload, b"") if payload else b
            post(self.base, "/api/tunnel/stop", {"id": tid}, self.tok)
            post(self.base, "/api/tunnel/del", {"id": tid}, self.tok)
            return (core, echoed, cl)
        finally:
            try:
                proc.kill()
                proc.wait(timeout=3)
            except Exception:  # noqa: BLE001
                pass
            self.drop_listener(lid)
            time.sleep(0.1)

    def close(self):
        post(self.base, "/api/listener/stop", {"id": self.lid}, self.tok)
        post(self.base, "/api/listener/del", {"id": self.lid}, self.tok)


def run_side(base, tag, fc):
    sd = Side(base, tag, fc)
    out = {}
    try:
        for mode, cases in (("socks5", socks_cases()), ("http", http_cases())):
            for name, payload, extra in cases:
                k = "%s/%-24s" % (mode, name)
                r = sd.one(mode, payload, **(extra or {}))
                # 空手+CLOSED 基本是这一轮的 chan 还没就绪（纯时序噪声），重试两次
                for _ in range(2):
                    if r != (b"", False, True):
                        break
                    time.sleep(0.5)
                    r = sd.one(mode, payload, **(extra or {}))
                out[k] = r
    finally:
        sd.close()
    return out


def norm_s5(b):
    """socks5 应答里每 10 字节一段的「BND 端口」可能是隧道端口也可能是临时端口
    （UDP associate 就是 172.17.0.3:<随机>），比对时把端口抹成 0。"""
    if len(b) >= 12 and b[0] == 0x05:
        out = bytearray(b[:2])
        i = 2
        while i + 10 <= len(b):
            out += b[i:i + 8] + b"\x00\x00"
            i += 10
        out += b[i:]
        return bytes(out)
    return b


def main():
    global verbose
    ap = argparse.ArgumentParser()
    ap.add_argument("-v", action="store_true")
    a = ap.parse_args()
    verbose = a.v
    fc = build_fakeclient()
    a_out = run_side(ORIG, "tpo", fc)
    b_out = run_side(NEW, "tpr", fc)
    keys = sorted(set(a_out) | set(b_out))
    same = diff = 0
    for k in keys:
        x, y = a_out.get(k, (b"", False, False)), b_out.get(k, (b"", False, False))
        if k.startswith("socks5/"):
            x = (norm_s5(x[0]),) + tuple(x[1:])
            y = (norm_s5(y[0]),) + tuple(y[1:])
        if x[:2] == y[:2]:
            same += 1
            if verbose:
                print("  SAME %-32s core=%s echo=%s%s" % (
                    k, x[0][:60].hex(), x[1], " CLOSED" if x[2] else ""))
        else:
            diff += 1
            print("  DIFF %-32s\n    官方: core=%s echo=%s%s\n    重建: core=%s echo=%s%s" % (
                k, x[0][:120].hex(), x[1], " CLOSED" if x[2] else "",
                y[0][:120].hex(), y[1], " CLOSED" if y[2] else ""))
        if x[2] != y[2] and verbose:
            print("       (只差 CLOSED 标记: 官方=%s 重建=%s)" % (x[2], y[2]))
    print("合计 %d 条: SAME=%d DIFF=%d" % (len(keys), same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
