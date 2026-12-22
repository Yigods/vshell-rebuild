"""socks5 cmd=3（UDP ASSOCIATE）数据面对拍（官方 8083 vs 重建 18084）。

第 127 轮实测官方行为（fakeclient 当客户端）：
  1. 握手 cmd=3 → 回 `05 00 00 01 <LAN IP> <临时端口>`（UDP socket 绑 [::]:端口）
  2. 关联端口收到**一个**数据报 → 开一条 `ConnType:"udp5"` 的流：
     Host=""、LocalProxy=false、RemoteAddr=**TCP 用户连接**的地址（不是 UDP 源）、
     Req 里 Pass/Type/Z1..Z5 全空、Fileref null、Option.Timeout=5000000000
  3. 紧跟一帧裸数据 = **整个数据报原文**（含 socks5 UDP 头 00 00 00 01 + IP + 端口）
  4. 客户端回帧（`[u32 len]["->|"正文"|<-"]`）→ 去掉 4 字节长度前缀后原样发回 UDP 用户
  5. 回完一包就关：UDP socket 关、TCP 连接 EOF（后面的数据报不再处理）
  6. 附注：fakeclient 若把 udp5 当流回显裸数据帧（FCUDP5=1），官方 4.9.3 会以 exit 2
     直接退出（崩溃），所以这里默认让它按普通请求回 `->|<reply>|<-`。

用法（容器内）: python3 tools/s5udp_diff.py [-v]
"""
import json
import os
import re
import shutil
import socket
import struct
import subprocess
import sys
import time
import urllib.error
import urllib.request as u

ORIG = "http://127.0.0.1:8083"
NEW = "http://127.0.0.1:18084"
USER, PASS = "admin", "qwe123qwe"
VERBOSE = "-v" in sys.argv
ok = fail = 0


def jpost(base, path, body=None, tok=None, timeout=60):
    req = u.Request(base + path, data=json.dumps(body or {}).encode(), method="POST",
                    headers={"Content-Type": "application/json", "token": tok or ""})
    raw = u.urlopen(req, timeout=timeout).read().decode("utf-8", "replace")
    try:
        return json.loads(raw)
    except Exception:  # noqa: BLE001
        return {"raw": raw}


def free_port(lo=24000, hi=29000):
    for p in range(lo, hi):
        s = socket.socket()
        try:
            s.bind(("0.0.0.0", p))
            return p
        except OSError:
            pass
        finally:
            s.close()
    raise SystemExit("no free port")


def cmp(name, a, b):
    global ok, fail
    if isinstance(a, str) and isinstance(b, str) and a != b and len(a) > 110 and len(b) > 110:
        i = next((i for i in range(min(len(a), len(b))) if a[i] != b[i]), min(len(a), len(b)))
        a = "%s... len=%d diff@%d" % (a[max(0, i - 30):i + 30], len(a), i)
        b = "%s... len=%d diff@%d" % (b[max(0, i - 30):i + 30], len(b), i)
    if a == b:
        ok += 1
        if VERBOSE:
            print("OK   %-34s %s" % (name, str(a)[:70]))
    else:
        fail += 1
        print("DIFF %-34s\n   原: %s\n   新: %s" % (name, str(a)[:140], str(b)[:140]))


class Side:
    """起一套 listener + fakeclient + socks5 隧道，量一个 UDP 数据报的完整链路。"""

    def __init__(self, base, tag):
        self.base, self.tag = base, tag
        self.tok = (jpost(base, "/api/login", {"username": USER, "password": PASS})
                    .get("result") or {}).get("token")

    def setup(self, reply="1"):
        self.vkey = "s5u" + os.urandom(4).hex()
        lport = free_port()
        self.tag2 = self.tag + os.urandom(2).hex()
        jpost(self.base, "/api/listener/add", {
            "Remark": self.tag2, "ListenAddr": "0.0.0.0:%d" % lport,
            "ConnectAddr": "127.0.0.1:%d" % lport, "Mode": "tcp", "Vkey": self.vkey,
            "EncryptSalt": "s5salt", "PingInterval": 30, "DisconnectTimeout": 60}, self.tok)
        items = (jpost(self.base, "/api/listener/list", {"page": 1, "pageSize": 99}, self.tok)
                 .get("result") or {}).get("items") or []
        self.lid = [i["Id"] for i in items if i.get("Remark") == self.tag2][-1]
        jpost(self.base, "/api/listener/start", {"id": self.lid}, self.tok)
        self.dump = "/tmp/s5u_%s_%s" % (self.tag, self.tag2)
        shutil.rmtree(self.dump, ignore_errors=True)
        os.makedirs(self.dump, exist_ok=True)
        self.fc = subprocess.Popen(
            ["/tmp/fakeclient", "-addr", "127.0.0.1:%d" % lport, "-vkey", self.vkey,
             "-salt", "s5salt", "-keep", "120s", "-ping", "2s", "-ver", "hex:05000000|4.9.3",
             "-dump", self.dump, "-tag", self.tag, "-reply", reply, "-chans", "1"],
            stdout=open("/tmp/s5u_%s.log" % self.tag2, "w"), stderr=subprocess.STDOUT)
        cid = 0
        for _ in range(80):
            its = (jpost(self.base, "/api/client/list", {"page": 1, "pageSize": 200}, self.tok)
                   .get("result") or {}).get("items") or []
            hit = [i for i in its if i.get("VerifyKey") == self.vkey and i.get("IsConnect")]
            if hit:
                cid = max(i["Id"] for i in hit)
                break
            time.sleep(0.2)
        self.sport = free_port()
        jpost(self.base, "/api/tunnel/add", {
            "ClientId": cid, "Mode": "socks5", "Port": self.sport, "Remark": self.tag2}, self.tok)
        items = (jpost(self.base, "/api/tunnel/list", {"page": 1, "pageSize": 99}, self.tok)
                 .get("result") or {}).get("items") or []
        self.tid = [i["Id"] for i in items if i.get("Remark") == self.tag2][-1]
        jpost(self.base, "/api/tunnel/start", {"id": self.tid}, self.tok)
        # 等隧道端口真的听起来（官方 start 有时会先回 success 再绑端口）
        dl = time.time() + 5
        while time.time() < dl:
            try:
                s = socket.create_connection(("127.0.0.1", self.sport), timeout=0.5)
                s.close()
                break
            except OSError:
                time.sleep(0.1)
        time.sleep(0.3)
        self.cid = cid

    def teardown(self):
        self.fc.terminate()
        try:
            jpost(self.base, "/api/tunnel/stop", {"id": self.tid}, self.tok)
            jpost(self.base, "/api/tunnel/del", {"id": self.tid}, self.tok)
            jpost(self.base, "/api/listener/stop", {"id": self.lid}, self.tok)
            jpost(self.base, "/api/listener/del", {"id": self.lid}, self.tok)
            jpost(self.base, "/api/client/dellist", {"id": self.cid}, self.tok)
        except Exception:  # noqa: BLE001
            pass

    def assoc(self):
        """建立一条 cmd=3 关联，返回 (tcp conn, bnd ip, bnd port, 回包 hex)。"""
        c = socket.create_connection(("127.0.0.1", self.sport), timeout=10)
        c.sendall(b"\x05\x01\x00")
        g = c.recv(2)
        c.sendall(b"\x05\x03\x00\x01\x00\x00\x00\x00\x00\x00")
        rep = c.recv(10)
        return c, socket.inet_ntoa(rep[4:8]), struct.unpack(">H", rep[8:10])[0], g.hex() + rep.hex()

    def dumps(self):
        return sorted(os.listdir(self.dump))

    def read_dumps(self):
        out = []
        for f in self.dumps()[:3]:
            with open(os.path.join(self.dump, f), "rb") as fh:
                out.append(fh.read().decode("utf-8", "replace"))
        return out


def norm_env(s):
    """RemoteAddr 的端口两边不同（TCP 源端口），归一。"""
    return re.sub(r'"RemoteAddr":"([^"]+):\d+"', r'"RemoteAddr":"\1:P"', s)


def _one_side(side, base, reply, dgram):
    sd = Side(base, side)
    sd.setup(reply)
    try:
        c, ip, port, hs = sd.assoc()
        uc = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        uc.settimeout(3)
        uc.sendto(dgram, (ip, port))
        try:
            resp = uc.recvfrom(2048)[0].hex()
        except Exception:  # noqa: BLE001
            resp = "timeout"
        c.settimeout(2)
        try:
            tcp = "EOF" if c.recv(1) == b"" else "data"
        except Exception as e:  # noqa: BLE001
            tcp = type(e).__name__
        time.sleep(0.4)
        ds = sd.read_dumps()
        out = {"hs": hs[:16], "ip": ip, "resp": resp, "tcp": tcp,
               "n_dump": len(ds), "env": norm_env(ds[0]) if ds else "",
               "data": ds[1] if len(ds) > 1 else ""}
        # 第二个数据报：两边都不再理（关联已结束）。官方自己就是竞态：多数时候
        # timeout，偶尔在 chan 还没关时把第二包也回了，所以只记不判。
        uc.settimeout(1)
        uc.sendto(dgram, (ip, port))
        try:
            out["resp2"] = uc.recvfrom(2048)[0].hex()
        except Exception:  # noqa: BLE001
            out["resp2"] = "timeout"
        uc.close()
        c.close()
        return out
    finally:
        sd.teardown()


def do_case(tag, reply, dgram):
    """对两边各跑一次「cmd3 关联 → 发一个数据报 → 读回包」，比响应/信封/数据帧/TCP 关闭。"""
    res = {}
    for side, base in (("o", ORIG), ("n", NEW)):
        # 偶发：tunnel/chan 还没就绪 → 一个信封都没有（n_dump==0），重来一次；
        # 或只落到普通请求信封而没有 udp5 流（n_dump>=1 但不是 udp5）也重来。
        r = None
        for _ in range(5):
            r = _one_side(side, base, reply, dgram)
            if r.get("n_dump") and "udp5" in (r.get("env") or ""):
                break
            time.sleep(0.5)
        res[side] = r
    for k in ("hs", "ip", "resp", "tcp", "n_dump", "env", "data"):
        cmp("%s %s" % (tag, k), res["o"].get(k), res["n"].get(k))
    if VERBOSE:
        print("     %-30s resp2 原=%s 新=%s" % (tag, res["o"].get("resp2"), res["n"].get("resp2")))


def main():
    if not os.path.exists("/tmp/fakeclient"):
        subprocess.run(["/usr/local/go/bin/go", "build", "-o", "/tmp/fakeclient",
                        "./tools/fakeclient"], cwd="/w/rebuild", check=True)

    def dg(addr, payload):
        return b"\x00\x00\x00\x01" + addr + payload

    v4 = socket.inet_aton("127.0.0.1") + struct.pack(">H", 9999)
    do_case("basic", "1", dg(v4, b"E0"))
    do_case("reply-hello", "hello", dg(v4, b"hello-payload"))
    do_case("reply-empty", "", dg(v4, b"x"))
    do_case("payload-2k", "1", dg(v4, b"A" * 2000))
    do_case("payload-empty", "1", dg(v4, b""))
    # ATYP=3（域名）头也照原样转（官方不解析，直接整包塞进数据帧）
    host = b"example.com"
    do_case("atyp-domain", "1",
            b"\x00\x00\x00\x03" + bytes([len(host)]) + host + struct.pack(">H", 80) + b"DOM")
    print("合计 %d 项: SAME=%d DIFF=%d" % (ok + fail, ok, fail))
    sys.exit(1 if fail else 0)


main()
