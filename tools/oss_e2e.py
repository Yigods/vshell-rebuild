#!/usr/bin/env python3
"""oss_e2e.py —— OSS 隧道（Mode = oss）的真客户端端到端回归。

用法（容器内，重建版已经在 18084 跑着）:
    python3 tools/oss_e2e.py             # 默认打 http://127.0.0.1:18084
    python3 tools/oss_e2e.py -v

做的事：进程内起一个对象存储桩（HTTP，GET/PUT/DELETE 一个 dict），建 oss 监听器
（OssUrl 指向桩），拉 linux_arm64 客户端载荷跑起来，让客户端用 OSS 隧道把虚连接
协议送上来，然后走 /api/file/* + /api/terminal/shell，并验证大响应（多片/大文件）。

OSS 隧道（第 82 轮抓包还原）：
    服务端不绑端口，只当 HTTP 客户端轮询对象存储：
      公告频道 "logo"：GET md5("logo")w.jpg 拿客户端公告的 "<ip:port>"，
                       PUT md5("logo")r.jpg = "<公告>|sso|ok"
      每个公告名是一个独立频道：服务端 GET  md5(name)w.jpg 收、PUT md5(name)r.jpg 发
    对象内容 = [16B IV][AES-256-CFB]，key = md5hex(EncryptSalt)；
    明文 = [u32 crc32(其后)][消息]...，消息 = [cid u32][typ u16][f2 u16][a u32][c u32][d u32][len u32][data]
"""
import hashlib
import json
import os
import random
import subprocess
import sys
import threading
import time
import urllib.request as u
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

BASE = os.environ.get("VS_BASE", "http://127.0.0.1:18084")
USER, PASS = os.environ.get("VS_USER", "admin"), os.environ.get("VS_PASS", "qwe123qwe")
VERBOSE = "-v" in sys.argv
TOK = ""
ok = fail = 0


def call(path, body, timeout=60):
    data = None if body is None else json.dumps(body).encode()
    req = u.Request(BASE + path, data=data, method="POST" if body is not None else "GET")
    req.add_header("Content-Type", "application/json")
    if TOK:
        req.add_header("Token", TOK)
    t = time.time()
    try:
        with u.urlopen(req, timeout=timeout) as r:
            raw = r.read()
    except Exception as e:
        return {"raw": str(e)}, (time.time() - t) * 1000
    try:
        return json.loads(raw), (time.time() - t) * 1000
    except Exception:
        return {"raw": raw[:200].decode("utf-8", "replace")}, (time.time() - t) * 1000


def post(path, body, timeout=60):
    d, ms = call(path, body, timeout)
    return d


def postr(path, body, timeout=60, tries=6):
    """OSS 隧道每轮要等 300ms 轮询，chan 供给的窗口容易错过（"connection error"），
    测试目的不是压 chan 供给，所以碰到 connection error 就重试几轮。"""
    d = {}
    for _ in range(tries):
        d = post(path, body, timeout)
        if d.get("code") == 0 or d.get("message") != "connection error":
            return d
        time.sleep(1.0)
    return d


def check(name, cond, detail=""):
    global ok, fail
    if cond:
        ok += 1
        if VERBOSE:
            print("  PASS", name, detail)
    else:
        fail += 1
        print("  FAIL", name, detail)


# ---- 对象存储桩 ----

class Store:
    def __init__(self):
        self.data = {}
        self.lock = threading.Lock()
        self.puts = 0
        self.gets = 0

    def serve(self):
        st = self

        class H(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *a):
                pass

            def do_GET(self):
                with st.lock:
                    v = st.data.get(self.path)
                    st.gets += 1
                if v is None:
                    self.send_response(404)
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return
                self.send_response(200)
                self.send_header("Content-Length", str(len(v)))
                self.end_headers()
                self.wfile.write(v)

            def do_PUT(self):
                n = int(self.headers.get("Content-Length") or 0)
                b = self.rfile.read(n) if n else b""
                with st.lock:
                    st.data[self.path] = b
                    st.puts += 1
                self.send_response(200)
                self.send_header("Content-Length", "0")
                self.end_headers()

            do_POST = do_PUT

            def do_DELETE(self):
                with st.lock:
                    st.data.pop(self.path, None)
                self.send_response(204)
                self.send_header("Content-Length", "0")
                self.end_headers()

        srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
        self.port = srv.server_address[1]
        srv.daemon_threads = True
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        return srv


def run():
    global TOK
    st = Store()
    srv = st.serve()
    salt = "oss" + os.urandom(3).hex()
    vkey = "ossvkey" + os.urandom(3).hex()
    r = post("/api/listener/add", {
        "Remark": "osse2e", "ListenAddr": "0.0.0.0:0", "ConnectAddr": "127.0.0.1:0",
        "Mode": "oss", "Vkey": vkey, "EncryptSalt": salt,
        "OssUrl": "http://127.0.0.1:%d/oss" % st.port,
        "PingInterval": 30, "DisconnectTimeout": 60})
    check("listener/add", r.get("code") == 0, str(r)[:120])
    items = (post("/api/listener/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
    lids = [x["Id"] for x in items if x.get("Remark") == "osse2e"]
    if not lids:
        print("listener not found")
        srv.shutdown()
        return
    lid = max(lids)
    for op in ("stop", "start"):
        post("/api/listener/" + op, {"id": lid})
        time.sleep(0.3)
    req = u.Request(BASE + "/api/download/stageless?id=%d&arch=linux_arm64" % lid)
    req.add_header("Token", TOK)
    with u.urlopen(req, timeout=60) as r2:
        payload = r2.read()
    pl = "/tmp/vs_osse2e_%d.bin" % os.getpid()
    open(pl, "wb").write(payload)
    os.chmod(pl, 0o755)

    subprocess.Popen([pl], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    cid = 0
    ready = False
    t0 = time.time()
    while time.time() - t0 < 60:
        items = (post("/api/client/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
        new = [i for i in items if i.get("IsConnect") and i.get("Tp") == "oss"]
        if new:
            cid = max(i["Id"] for i in new)
            d, _ = call("/api/file/ls", {"id": cid, "path": "/"}, 15)
            ready = d.get("code") == 0
            if ready:
                break
        time.sleep(0.5)
    check("client online", cid > 0, "cid=%s" % cid)
    check("ls /", ready, "t=%.1fs puts=%d gets=%d" % (time.time() - t0, st.puts, st.gets))
    items2 = (post("/api/client/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
    row = next((i for i in items2 if i["Id"] == cid), {}) if cid else {}
    check("client Addr", row.get("Addr") == "127.0.0.1", "Addr=%r" % row.get("Addr"))
    try:
        if cid and ready:
            r = postr("/api/file/touch", {"id": cid, "path": "/tmp", "target": "osse2e.txt"})
            check("touch", r.get("code") == 0, str(r)[:100])
            r = postr("/api/file/edit", {"id": cid, "path": "/tmp", "target": "osse2e.txt", "content": "hello oss"})
            check("edit", r.get("code") == 0, str(r)[:100])
            r = postr("/api/file/cat", {"id": cid, "path": "/tmp", "target": "osse2e.txt"})
            check("cat", r.get("code") == 0 and (r.get("result") or {}).get("content") == "hello oss", str(r)[:120])
            r = postr("/api/file/mkdir", {"id": cid, "path": "/tmp", "target": "osse2edir"})
            check("mkdir", r.get("code") == 0, str(r)[:100])
            r = postr("/api/file/rm", {"id": cid, "path": "/tmp", "target": "osse2e.txt"})
            check("rm", r.get("code") == 0, str(r)[:100])
            r = postr("/api/terminal/shell", {"id": cid, "command": "whoami"}, 60)
            check("terminal/shell", r.get("code") == 0, str(r)[:100])
            d = "/tmp/osse2e_many"
            os.makedirs(d, exist_ok=True)
            for i in range(80):
                open("%s/f%04d.txt" % (d, i), "w").write("x")
            r = postr("/api/file/ls", {"id": cid, "path": d}, 180)
            n = len((r.get("result") or {}).get("items") or [])
            check("ls 大目录（多片响应）", r.get("code") == 0 and n == 80, "items=%s" % n)
            txt = "\n".join("line %05d" % i for i in range(400))
            open("/tmp/osse2e_big.txt", "w").write(txt)
            r = postr("/api/file/cat", {"id": cid, "path": "/tmp", "target": "osse2e_big.txt"}, 180)
            got = (r.get("result") or {}).get("content") or ""
            check("cat 大文本 (~4KB)", r.get("code") == 0 and len(got) == len(txt), "len=%d/%d" % (len(got), len(txt)))
            big = os.urandom(20 * 1024)
            open("/tmp/osse2e_big.bin", "wb").write(big)
            r = postr("/api/file/cat", {"id": cid, "path": "/tmp", "target": "osse2e_big.bin"}, 180)
            gotb = (r.get("result") or {}).get("file") or (r.get("result") or {}).get("content") or ""
            check("cat 大二进制 (~20KB)", r.get("code") == 0, str(r)[:80])
    finally:
        subprocess.run("pkill -f ^%s" % pl, shell=True)
        subprocess.run("rm -rf /tmp/osse2e_many /tmp/osse2edir /tmp/osse2e.txt /tmp/osse2e_big.bin /tmp/osse2e_big.txt %s" % pl, shell=True)
        post("/api/listener/del", {"id": lid})
        srv.shutdown()


def main():
    global TOK
    d, _ = call("/api/login", {"username": USER, "password": PASS})
    TOK = (d.get("result") or {}).get("token", "")
    if not TOK:
        print("login failed:", d)
        return 2
    run()
    print("合计: PASS=%d FAIL=%d" % (ok, fail))
    return 0 if fail == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
