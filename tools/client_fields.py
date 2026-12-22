#!/usr/bin/env python3
"""client_fields.py —— /api/client/* 全字段语义矩阵（PLAN 1.7，第 132 轮）。

五段对拍（官方 8083 vs 重建 18084，每边独立跑同一组用例）：

  A. /api/client/editremark：id/remark 的键大小写、值形状（字符串/数字/bool/null/
     对象/数组/超长/Unicode/换行）、缺键、找不到客户端；比原始响应字节 + 库里的 Remark。
  B. 普通接入 conf（fakeclient -confjson 带全套字段连 listener）：Id 非 0 直接当主键、
     VerifyKey 非空原样保留/空则随机 16、Remark/MaxConn/NowConn/PingCheckTime/
     RateLimit/Flow*/Location/Addr 落库、NoStore/NoDisplay 拒收（恒 0）、Status 强制 1、
     IsConnect 照抄 conf；以及只被 md5(VerifyKey) 直接认出的 main/chan 才写运行态
     Addr/Location（IP 兜底的连接不写）。含令牌桶：容量 (RateLimit?:16384)*1024，
     conf 带 `"Rate": {...}` 且 RateLimit!=0 时桶上线即空，RateLimit=0/带 null 仍满值。
  C. /api/client/add + 假 listen 对端（完整 conf→main/chan 反向握手）的 conf 字段矩阵：
     Id/VerifyKey（含短/长/固定）、Remark/Flow*/MaxConn/NowConn/PingCheckTime/RateLimit/
     IsConnect/Status/NoStore/NoDisplay/Tp、字段名大小写；conf 全字段照抄落库，Id 非 0
     当主键，NoStore/NoDisplay 恒 0，Status 强制 1。
  D. /api/client/add 请求字段矩阵（小写精确键）：remark/id/verifykey/RateLimit/MaxConn/
     NoStore/Display/FlowLimit/HostName/Location/Addr/Status/IsConnect 等请求字段官方
     全部忽略；host 覆盖 ip:port 生效、wsaddr 忽略、ebpf 真值先拨 5 字节标记连接。
  E. 删除三接口在线语义（假对端自动开流/回应）：
     /api/client/delfile   → 只发 DSELF 不信删库；回 ERROR:// 去前缀透传错误，否则
                             "delete success"；离线 "connection error"、无行 "client id not found"。
     /api/client/delprocess→ 先删库，在线再发 EXIT（错误忽略）；恒 "delete success"。
     /api/client/dellist   → 逐个先删库，在线依次发 DSELF、EXIT（错误忽略），最后关 chan；
                             无行/离线也 "delete success"。比两边的请求 JSON 逐字节。

说明：`Rate.PyZh_GL` 在 add 段按 0/非 0 归类（窗口 3s 附近可能受执行耗时影响）；
精确容量/窗口由 B 段普通接入（<1s 内读数）钉住。
"""
import hashlib
import json
import os
import re
import socket
import sqlite3
import subprocess
import sys
import threading
import time
import urllib.error as ue
import urllib.request as u

from cryptography.hazmat.primitives.ciphers.aead import AESGCM

ORIG = "http://127.0.0.1:8083"
NEW = "http://127.0.0.1:18084"
USER, PASS = "admin", "qwe123qwe"
ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
ORIG_DB = "/w/dev/cmp/db/data.db"
NEW_DB = "/tmp/rv.db"
SALT = "cfsalt"
KEY = hashlib.md5(SALT.encode()).hexdigest().encode()
SAME = DIFF = 0


def check(name, cond, detail=""):
    global SAME, DIFF
    if cond:
        SAME += 1
        print("SAME %-46s %s" % (name, detail[:110]), flush=True)
    else:
        DIFF += 1
        print("DIFF %-46s %s" % (name, detail[:400]), flush=True)


def post_raw(base, path, body, tok="", timeout=20):
    req = u.Request(base + path, data=json.dumps(body or {}).encode(),
                    headers={"Content-Type": "application/json", "token": tok})
    try:
        r = u.urlopen(req, timeout=timeout)
        return r.status, r.read()
    except ue.HTTPError as e:
        return e.code, e.read()


def jpost(base, path, body=None, tok="", timeout=20):
    st, raw = post_raw(base, path, body or {}, tok, timeout)
    try:
        return st, json.loads(raw or b"{}")
    except Exception:
        return st, {"_raw": raw[:120].decode("utf8", "replace")}


def login(base):
    return jpost(base, "/api/login", {"username": USER, "password": PASS})[1]["result"]["token"]


def list_clients(base, tok):
    return (jpost(base, "/api/client/list", {"page": 1, "pageSize": 2000}, tok)[1]
            .get("result") or {}).get("items") or []


def db_row(db, cid):
    con = sqlite3.connect("file:%s?mode=ro" % db, uri=True)
    try:
        cols = [r[1] for r in con.execute("PRAGMA table_info(clients)")]
        rr = con.execute("SELECT * FROM clients WHERE Id=?", (cid,)).fetchone()
        if not rr:
            return None
        d = dict(zip(cols, rr))
        return {k: (int(v) if isinstance(v, bool) else v) for k, v in d.items()}
    finally:
        con.close()


def free_port():
    s = socket.socket()
    s.bind(("0.0.0.0", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def fakeclient_bin():
    p = os.environ.get("FAKECLIENT", "/tmp/fakeclient")
    if not os.path.exists(p):
        subprocess.run([os.environ.get("GO", "/usr/local/go/bin/go"), "build", "-o", p, "./tools/fakeclient"],
                       cwd=ROOT, check=True)
    return p


# ---------- 假客户端协议帧 ----------
def enc_frame(pt):
    n = bytearray(os.urandom(12))
    n[0] = (n[0] & 0x7f) | 0x80
    ct = AESGCM(KEY).encrypt(bytes(n), pt, None)
    b = bytes(n) + ct
    return len(b).to_bytes(4, "little") + b


def readn(c, n):
    b = b""
    while len(b) < n:
        d = c.recv(n - len(b))
        if not d:
            raise EOFError()
        b += d
    return b


def read_pt(c):
    ln = int.from_bytes(readn(c, 4), "little")
    if ln > 1 << 20:
        raise ValueError("bad frame len %d" % ln)
    body = readn(c, ln)
    return AESGCM(KEY).decrypt(body[:12], body[12:], None)


class Peer:
    """假 listen 客户端：接受 /api/client/add 反向拨号，跑 conf→main/chan 握手；
    chan 上按真客户端口径回应服务器请求（05×2 + 03 + 首片 u32=正文帧长 + 07）。"""

    def __init__(self, vkey, conf, reply=b"ok"):
        self.vkey = vkey
        self.conf = conf
        self.reply = reply  # bytes | callable(data)->bytes|None | None(不回)
        self.stop = False
        self.reg = False
        self.n = 0
        self.key = vkey
        self.magic = 0
        self.conns = []
        self.reqs = []  # [(ch, text, t)]
        self.events = []
        self.srv = socket.socket()
        self.srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.srv.bind(("127.0.0.1", 0))
        self.srv.listen(30)
        self.port = self.srv.getsockname()[1]
        threading.Thread(target=self.serve, daemon=True).start()

    def serve(self):
        while not self.stop:
            try:
                c, _ = self.srv.accept()
            except OSError:
                return
            self.conns.append(c)
            threading.Thread(target=self.handle, args=(c,), daemon=True).start()

    def handle(self, c):
        role = None
        try:
            c.settimeout(10)
            head = readn(c, 4)
            if head == b"\x66\x32\x87\x88":
                readn(c, 1)
                self.magic += 1
                c.close()
                return
            ln = int.from_bytes(head, "little")
            body = readn(c, ln)
            pt = AESGCM(KEY).decrypt(body[:12], body[12:], None)
            if len(pt) != 32:
                return
            for _ in range(3):
                c.sendall(enc_frame(b"\x05\x00\x00\x004.9.3"))
                time.sleep(0.04)
            if len(read_pt(c)) != 32:
                return
            kc = hashlib.md5((self.vkey if not self.reg else self.key).encode()).hexdigest().encode()
            c.sendall(enc_frame(kc))
            if read_pt(c) != b"sucs":
                return
            if not self.reg:
                c.sendall(enc_frame(b"conf"))
                if read_pt(c) != b"\x01":
                    return
                js = json.dumps(self.conf).encode()
                c.sendall(enc_frame(b"conf" + len(js).to_bytes(4, "little") + js))
                if read_pt(c) != b"\x01":
                    return
                self.key = read_pt(c).decode("utf8", "replace")
                self.reg = True
                c.close()
                return
            self.n += 1
            role = b"main" if self.n == 1 else b"chan"
            c.sendall(enc_frame(role))
            c.settimeout(None)
            while not self.stop:
                pt = read_pt(c)
                if len(pt) == 5 and pt[0] == 6:
                    ch = pt[1:5]
                    c.sendall(enc_frame(b"\x01" + ch))
                    continue
                if len(pt) == 7 and pt[0] in (3, 4):
                    hdr = pt
                    ch = hdr[1:5]
                    n = int.from_bytes(hdr[5:7], "little")
                    frame = read_pt(c)
                    if len(frame) != n or hdr[0] != 3:
                        continue
                    if len(frame) >= 4:
                        dl = int.from_bytes(frame[:4], "little")
                        data = frame[4:4 + dl]
                    else:
                        data = frame
                    self.reqs.append((ch, data.decode("utf8", "replace"), time.time()))
                    self.handle_req(c, ch, data)
                elif len(pt) == 7 and int.from_bytes(pt[1:5], "little") == 0xffffffff:
                    # 00 ping → 回 08 回显
                    if pt[0] == 0:
                        body = read_pt(c)
                        rh = bytearray(pt)
                        rh[0] = 8
                        c.sendall(enc_frame(bytes(rh)) + enc_frame(body))
                elif len(pt) == 13 and pt[0] == 5:
                    continue
        except Exception as e:
            self.events.append((role, type(e).__name__, str(e)[:50], time.time()))

    def handle_req(self, c, ch, data):
        if self.reply is None:
            return
        rb = self.reply(data) if callable(self.reply) else self.reply
        if rb is None:
            return
        if isinstance(rb, str):
            rb = rb.encode()
        for rc in (0, 0):
            a = bytearray(13)
            a[0] = 5
            a[1:5] = ch
            a[5:9] = rc.to_bytes(4, "little")
            a[9:13] = (191996).to_bytes(4, "little")
            c.sendall(enc_frame(bytes(a)))
        buf = b"->|" + rb + b"|<-"
        payload = len(buf).to_bytes(4, "little") + buf
        hdr = bytes([3]) + ch + len(payload).to_bytes(2, "little")
        c.sendall(enc_frame(hdr) + enc_frame(payload))
        fin = bytes([7]) + ch
        c.sendall(enc_frame(fin))

    def close(self):
        self.stop = True
        for c in self.conns:
            try:
                c.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            try:
                c.close()
            except OSError:
                pass
        try:
            self.srv.close()
        except OSError:
            pass


BASE_CONF = {"HostName": "cfh", "UserName": "u", "OsName": "linux", "LocalIP": "1.2.3.4",
             "ProcessName": "p", "Tp": "tcp"}


def norm_row(row, db=None, host=None, random_vk=False, rate_class=True):
    if row is None:
        return None
    r = dict(row)
    if host and r.get("HostName") == host:
        r["HostName"] = "<h>"
        if r.get("Remark") == host:
            r["Remark"] = "<h>"
    if db is not None:
        d = dict(db)
        if host and d.get("HostName") == host:
            d["HostName"] = "<h>"
            if d.get("Remark") == host:
                d["Remark"] = "<h>"
        if random_vk:
            for x in (r, d):
                if isinstance(x.get("VerifyKey"), str) and re.fullmatch(r"[0-9A-Za-z]{16}", x["VerifyKey"]):
                    x["VerifyKey"] = "<rand16>"
        if isinstance(r.get("Rate"), dict):
            v = r["Rate"].get("PyZh_GL")
            r["Rate"] = {"PyZh_GL": (0 if v == 0 else 1) if rate_class else v}
        return r, d
    if random_vk and isinstance(r.get("VerifyKey"), str) and re.fullmatch(r"[0-9A-Za-z]{16}", r["VerifyKey"]):
        r["VerifyKey"] = "<rand16>"
    if isinstance(r.get("Rate"), dict):
        v = r["Rate"].get("PyZh_GL")
        r["Rate"] = {"PyZh_GL": (0 if v == 0 else 1) if rate_class else v}
    return r


def add_mock(base, tok, db, host, conf_extra, req_extra, vkey, use_host=False, timeout=25):
    conf = dict(BASE_CONF)
    conf.update(conf_extra)
    if "HostName" not in conf:
        conf["HostName"] = host
    peer = Peer(vkey, conf, reply=b"ok")
    before = {x["Id"] for x in list_clients(base, tok)}
    body = {"ip": "127.0.0.1", "port": peer.port, "tp": "tcp", "salt": SALT, "vkey": vkey}
    if use_host:
        body["ip"], body["port"] = "127.0.0.1", 1
        body["host"] = "127.0.0.1:%d" % peer.port
    body.update(req_extra)
    st, res = jpost(base, "/api/client/add", body, tok, timeout=timeout)
    row = None
    for _ in range(30):
        items = list_clients(base, tok)
        new = [x for x in items if x["Id"] not in before]
        if new:
            row = new[-1]
            break
        time.sleep(0.1)
    drow = db_row(db, row["Id"]) if row else None
    if row:
        jpost(base, "/api/client/dellist", {"id": row["Id"]}, tok)
    peer.close()
    time.sleep(0.1)
    return st, res, row, drow, peer


def test_add_request_matrix():
    cases = [
        ("base", {}),
        ("req_remark_id", {"remark": "rr", "id": 777, "Id": 777}),
        ("req_vk", {"verifykey": "vv", "VerifyKey": "vv"}),
        ("req_rate", {"RateLimit": 123, "rateLimit": 123, "rate": 123}),
        ("req_limits", {"MaxConn": 9, "maxConn": 9, "NoStore": True, "NoDisplay": True,
                        "Display": True, "FlowLimit": 55, "NowConn": 3, "PingCheckTime": 9}),
        ("req_names", {"HostName": "reqh", "Location": "RL", "Addr": "1.2.3.4",
                       "Status": False, "IsConnect": True, "Tp": "ws"}),
        ("req_wsaddr", {"wsaddr": "ws://127.0.0.1:1/ws"}),
        ("req_host_over", {}),
        ("req_ebpf_true", {"ebpf": True}),
        ("req_ebpf_str", {"ebpf": "true"}),
        ("req_ebpf_one", {"ebpf": 1}),
        ("req_ebpf_yes", {"ebpf": "yes"}),
        ("req_ebpf_zero", {"ebpf": 0}),
    ]
    for idx, (name, extra) in enumerate(cases):
        host = "crq%d" % idx
        got = {}
        for side, base, db in (("o", ORIG, ORIG_DB), ("n", NEW, NEW_DB)):
            tok = TOKS[side]
            st, res, row, drow, peer = add_mock(base, tok, db, host, {}, extra,
                                                "rq%s%d" % (side, idx), use_host=(name == "req_host_over"))
            got[side] = (st, res, norm_row(row, drow, host, random_vk=True), peer.magic > 0)
        o, n = got["o"], got["n"]
        check("add-req[%s]" % name, o == n, "o=%r n=%r" % (o, n))


def test_add_conf_matrix():
    cases = [
        ("minimal", {}, True),
        ("vk_empty", {"VerifyKey": ""}, True),
        ("vk_short", {"VerifyKey": "abcde"}, False),
        ("vk_16", {"VerifyKey": "fixedkey12345678"}, False),
        ("vk_32", {"VerifyKey": "d" * 32}, False),
        ("id555", {"Id": 555}, True),
        ("full", {"Id": 555, "IsConnect": True, "VerifyKey": "fixedkey12345678", "Tp": "kcp",
                  "Addr": "9.9.9.9", "Remark": "cr", "Status": False, "LocalIP": "10.1.2.3",
                  "UserName": "cu", "HostName": "chost", "Location": "CLoc", "OsName": "cos",
                  "ProcessName": "cproc", "PingCheckTime": 77, "RateLimit": 123,
                  "Flow": {"InletFlow": 11, "ExportFlow": 22, "FlowLimit": 333},
                  "NoStore": True, "NoDisplay": True, "MaxConn": 9, "NowConn": 4}, False),
        ("flow", {"InletFlow": 11, "ExportFlow": 22, "FlowLimit": 333}, True),
        ("rate_obj", {"RateLimit": 123, "Rate": {"PyZh_GL": 5}}, True),
        ("rate_null", {"RateLimit": 123, "Rate": None}, True),
        ("rate_rl0_obj", {"Rate": {"PyZh_GL": 5}}, True),
        ("rate_empty_obj", {"Rate": {}}, True),
        ("case_keys", {"localip": "8.8.8.8", "hostname": "xhost", "remark": "rlow"}, True),
    ]
    for idx, (name, extra, rnd) in enumerate(cases):
        host = "chost" if name == "full" else "chf%d" % idx
        got = {}
        for side, base, db in (("o", ORIG, ORIG_DB), ("n", NEW, NEW_DB)):
            ce = dict(extra)
            if name != "full":
                ce["HostName"] = host
            tok = TOKS[side]
            st, res, row, drow, _ = add_mock(base, tok, db, host, ce, {}, "cc%s%d" % (side, idx))
            got[side] = (st, res, norm_row(row, drow, host, random_vk=rnd))
        o, n = got["o"], got["n"]
        check("add-conf[%s]" % name, o == n, "o=%r n=%r" % (o, n))


def test_normal_conf_matrix():
    fc = fakeclient_bin()
    cases = [
        ("minimal", {}, False, False),
        ("id555", {"Id": 555}, False, False),
        ("vk_custom", {"VerifyKey": "customkey1234567"}, False, False),
        ("vk_empty", {"VerifyKey": ""}, True, False),
        ("isconn", {"IsConnect": True}, False, False),
        ("fields", {"Remark": "cr", "MaxConn": 9, "NowConn": 4, "PingCheckTime": 77,
                    "RateLimit": 123, "Flow": {"InletFlow": 11, "ExportFlow": 22, "FlowLimit": 333},
                    "NoStore": True, "NoDisplay": True, "Status": False, "IsConnect": True,
                    "Location": "CLoc", "Addr": "9.9.9.9", "Tp": "kcp"}, False, False),
        ("case_keys", {"localip": "8.8.8.8", "remark": "rlow"}, False, False),
        ("rate_rl1", {"RateLimit": 1}, False, True),
        ("rate_rl123", {"RateLimit": 123}, False, True),
        ("rate_rl123_obj", {"RateLimit": 123, "Rate": {"PyZh_GL": 5}}, False, True),
        ("rate_rl123_null", {"RateLimit": 123, "Rate": None}, False, True),
        ("rate_rl0_obj", {"Rate": {"PyZh_GL": 5}}, False, True),
    ]
    for idx, (name, extra, rnd, rate_exact) in enumerate(cases):
        got = {}
        for side, base, db in (("o", ORIG, ORIG_DB), ("n", NEW, NEW_DB)):
            tok = TOKS[side]
            lport = free_port()
            remark = "cfn%s%d" % (side, idx)
            jpost(base, "/api/listener/add", {
                "Remark": remark, "ListenAddr": "0.0.0.0:%d" % lport,
                "ConnectAddr": "127.0.0.1:%d" % lport, "Mode": "tcp",
                "Vkey": "fn%d" % idx, "EncryptSalt": "fs%d" % idx,
                "PingInterval": 30, "DisconnectTimeout": 60}, tok)
            ls = (jpost(base, "/api/listener/list", {"page": 1, "pageSize": 500}, tok)[1]
                  .get("result") or {}).get("items") or []
            lid = [x for x in ls if x.get("Remark") == remark][0]["Id"]
            jpost(base, "/api/listener/start", {"id": lid}, tok)
            host = "cn%s%d" % (side, idx)
            conf = {"HostName": host, "UserName": "u", "OsName": "linux",
                    "LocalIP": "1.2.3.4", "ProcessName": "p", "Tp": "tcp"}
            conf.update(extra)
            p = subprocess.Popen(
                [fc, "-addr", "127.0.0.1:%d" % lport, "-vkey", "fn%d" % idx,
                 "-salt", "fs%d" % idx, "-host", host,
                 "-confjson", json.dumps(conf), "-reply", "{}", "-keep", "2s",
                 "-ver", "hex:05000000|4.9.3"],
                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            row = None
            for _ in range(50):
                items = list_clients(base, tok)
                hit = [x for x in items if x.get("HostName") == host]
                if hit:
                    row = hit[0]
                    break
                time.sleep(0.1)
            time.sleep(0.5)
            if row:
                hit = [x for x in list_clients(base, tok) if x["Id"] == row["Id"]]
                if hit:
                    row = hit[0]
            p.terminate()
            try:
                p.wait(timeout=2)
            except Exception:
                p.kill()
            drow = db_row(db, row["Id"]) if row else None
            if row:
                jpost(base, "/api/client/dellist", {"id": row["Id"]}, tok)
            jpost(base, "/api/listener/stop", {"id": lid}, tok)
            jpost(base, "/api/listener/del", {"id": lid}, tok)
            got[side] = norm_row(row, drow, host, random_vk=rnd, rate_class=not rate_exact)
            time.sleep(0.1)
        o, n = got["o"], got["n"]
        check("normal-conf[%s]" % name, o == n, "o=%r n=%r" % (o, n))


def test_editremark_matrix():
    bodies = [
        ("str", {"id": 2, "remark": "hello"}),
        ("unicode", {"id": "2", "remark": "你好🌍"}),
        ("float-id", {"id": 2.0, "remark": "a\nb\t\"c\\d"}),
        ("bool-id", {"id": True, "remark": "bool-id"}),
        ("arr-id", {"id": [2], "remark": "arr-id"}),
        ("notfound", {"id": 99999, "remark": "nf"}),
        ("null", {"id": 2, "remark": None}),
        ("int", {"id": 2, "remark": 5}),
        ("bool", {"id": 2, "remark": False}),
        ("obj", {"id": 2, "remark": {"k": 1}}),
        ("arr", {"id": 2, "remark": ["a"]}),
        ("long", {"id": 2, "remark": "x" * 4096}),
        ("upper-remark", {"id": 2, "Remark": "upper"}),
        ("upper-id", {"Id": 2, "remark": "upperid"}),
        ("missing-remark", {"id": 2}),
        ("bad-id", {"id": "abc", "remark": "badid"}),
        ("extra", {"id": 2, "remark": "ok", "extra": {"x": 1}}),
    ]
    orig = {}
    for side, base in (("o", ORIG), ("n", NEW)):
        tok = TOKS[side]
        for cid in (1, 2):
            it = [x for x in list_clients(base, tok) if x["Id"] == cid]
            orig[(side, cid)] = it[0]["Remark"] if it else ""
    for name, body in bodies:
        got = {}
        for side, base in (("o", ORIG), ("n", NEW)):
            tok = TOKS[side]
            st, raw = post_raw(base, "/api/client/editremark", body, tok)
            cur = {}
            for cid in (1, 2):
                it = [x for x in list_clients(base, tok) if x["Id"] == cid]
                cur[cid] = it[0]["Remark"] if it else None
            got[side] = (st, raw, cur)
        o, n = got["o"], got["n"]
        check("editremark[%s]" % name, o == n, "o=%r n=%r" % (o, n))
    for side, base in (("o", ORIG), ("n", NEW)):
        tok = TOKS[side]
        for cid in (1, 2):
            jpost(base, "/api/client/editremark", {"id": cid, "remark": orig[(side, cid)]}, tok)


def test_delete_matrix():
    """E. 删除三接口：在线请求序列/响应/落库 + 离线/无行。"""
    # 1) delfile 在线 reply 矩阵
    cases = [
        ("ok", b"ok"),
        ("error", b"ERROR://boom"),
        ("error-empty", b"ERROR://"),
        ("single-colon", b"ERROR:plain"),
        ("leading-space", b"  ERROR://x"),
        ("marker-inside", b"OK->|ERROR://x"),
        ("empty", b""),
        ("error-nl", b"ERROR://a\nb"),
    ]
    for idx, (name, reply) in enumerate(cases):
        got = {}
        for side, base in (("o", ORIG), ("n", NEW)):
            tok = TOKS[side]
            peer = Peer("df%s%d" % (side, idx), {"HostName": "dfh%d" % idx, "Tp": "tcp"}, reply=reply)
            st, res = jpost(base, "/api/client/add", {
                "ip": "127.0.0.1", "port": peer.port, "tp": "tcp", "salt": SALT,
                "vkey": "df%s%d" % (side, idx)}, tok)
            row = [x for x in list_clients(base, tok) if x["HostName"] == "dfh%d" % idx][0]
            time.sleep(0.15)
            peer.reqs.clear()
            st2, raw = post_raw(base, "/api/client/delfile", {"id": row["Id"]}, tok, timeout=8)
            exists = any(x["Id"] == row["Id"] for x in list_clients(base, tok))
            reqs = [x[1] for x in peer.reqs]
            got[side] = (st2, raw, exists, reqs)
            peer.close()
            time.sleep(0.1)
            jpost(base, "/api/client/dellist", {"id": row["Id"]}, tok, timeout=8)
        o, n = got["o"], got["n"]
        check("delfile-online[%s]" % name, o == n, "o=%r n=%r" % (o, n))

    # 2) delfile 离线/无行
    got = {}
    for side, base in (("o", ORIG), ("n", NEW)):
        tok = TOKS[side]
        its = list_clients(base, tok)
        off = next((x["Id"] for x in its if not x.get("IsConnect")), 0)
        got[side] = (
            post_raw(base, "/api/client/delfile", {"id": off}, tok),
            post_raw(base, "/api/client/delfile", {"id": 99999}, tok),
            post_raw(base, "/api/client/delfile", {"Id": off}, tok),
        )
    check("delfile-offline/missing", got["o"] == got["n"], "o=%r n=%r" % (got["o"], got["n"]))

    # 3) delprocess 在线（含回错、无行、离线）
    for idx, (name, reply) in enumerate([("ok", b"ok"), ("err", b"ERROR://x")]):
        got = {}
        for side, base in (("o", ORIG), ("n", NEW)):
            tok = TOKS[side]
            peer = Peer("dp%s%d" % (side, idx), {"HostName": "dph%d" % idx, "Tp": "tcp"}, reply=reply)
            jpost(base, "/api/client/add", {
                "ip": "127.0.0.1", "port": peer.port, "tp": "tcp", "salt": SALT,
                "vkey": "dp%s%d" % (side, idx)}, tok)
            row = [x for x in list_clients(base, tok) if x["HostName"] == "dph%d" % idx][0]
            time.sleep(0.15)
            peer.reqs.clear()
            st2, raw = post_raw(base, "/api/client/delprocess", {"id": row["Id"]}, tok, timeout=8)
            exists = any(x["Id"] == row["Id"] for x in list_clients(base, tok))
            reqs = [x[1] for x in peer.reqs]
            got[side] = (st2, raw, exists, reqs)
            peer.close()
            time.sleep(0.1)
            if exists:
                jpost(base, "/api/client/dellist", {"id": row["Id"]}, tok, timeout=8)
        check("delprocess-online[%s]" % name, got["o"] == got["n"], "o=%r n=%r" % (got["o"], got["n"]))

    got = {}
    for side, base in (("o", ORIG), ("n", NEW)):
        tok = TOKS[side]
        got[side] = (post_raw(base, "/api/client/delprocess", {"id": 99999}, tok),
                     post_raw(base, "/api/client/delprocess", {"Id": 99999}, tok))
    check("delprocess-missing", got["o"] == got["n"], "o=%r n=%r" % (got["o"], got["n"]))

    # 4) dellist 在线：DSELF→EXIT 顺序、忽略 ERROR、删行；多 id + 缺号
    for idx, (name, reply) in enumerate([("ok", b"ok"), ("err", b"ERROR://boom")]):
        got = {}
        for side, base in (("o", ORIG), ("n", NEW)):
            tok = TOKS[side]
            peers, rows = [], []
            for k in range(2):
                peer = Peer("dl%s%d%d" % (side, idx, k),
                            {"HostName": "dlh%d%d" % (idx, k), "Tp": "tcp"}, reply=reply)
                jpost(base, "/api/client/add", {
                    "ip": "127.0.0.1", "port": peer.port, "tp": "tcp", "salt": SALT,
                    "vkey": "dl%s%d%d" % (side, idx, k)}, tok)
                row = [x for x in list_clients(base, tok) if x["HostName"] == "dlh%d%d" % (idx, k)][0]
                peers.append(peer)
                rows.append(row["Id"])
            time.sleep(0.15)
            for peer in peers:
                peer.reqs.clear()
            body = {"id": [rows[0], 99998, rows[1]]} if name == "ok" else {"id": rows[0]}
            st2, raw = post_raw(base, "/api/client/dellist", body, tok, timeout=8)
            left = [x["Id"] for x in list_clients(base, tok) if x["Id"] in rows]
            reqs = [[x[1] for x in p.reqs] for p in peers]
            got[side] = (st2, raw, left, reqs)
            for peer in peers:
                peer.close()
            for rid in rows:
                jpost(base, "/api/client/dellist", {"id": rid}, tok, timeout=8)
            time.sleep(0.1)
        check("dellist-online[%s]" % name, got["o"] == got["n"], "o=%r n=%r" % (got["o"], got["n"]))

    got = {}
    for side, base in (("o", ORIG), ("n", NEW)):
        tok = TOKS[side]
        got[side] = (post_raw(base, "/api/client/dellist", {"id": 99999}, tok),
                     post_raw(base, "/api/client/dellist", {"Id": 99999}, tok),
                     post_raw(base, "/api/client/dellist", {"id": [99997, 99998]}, tok))
    check("dellist-missing", got["o"] == got["n"], "o=%r n=%r" % (got["o"], got["n"]))


def main():
    global TOKS
    TOKS = {"o": login(ORIG), "n": login(NEW)}
    sel = set(sys.argv[1:])
    secs = [("edit", test_editremark_matrix), ("normal", test_normal_conf_matrix),
            ("addconf", test_add_conf_matrix), ("addreq", test_add_request_matrix),
            ("delete", test_delete_matrix)]
    for name, fn in secs:
        if not sel or name in sel:
            fn()
    print("合计 %d 项: SAME=%d DIFF=%d" % (SAME + DIFF, SAME, DIFF))
    return 0 if DIFF == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
