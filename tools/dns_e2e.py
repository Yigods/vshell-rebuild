#!/usr/bin/env python3
"""dns_e2e.py —— DNS 隧道（Mode = dns / doh / dot）的真客户端端到端回归。

用法（容器内，重建版已经在 18084 跑着）:
    python3 tools/dns_e2e.py             # 默认打 http://127.0.0.1:18084
    python3 tools/dns_e2e.py -v
    python3 tools/dns_e2e.py dns         # 只跑某个模式（dns / doh / dot）

做的事：建监听器（DNSDomain=t.vs），拉官方/重建版 linux_arm64 客户端载荷跑起来，
让客户端用 DNS 隧道把虚连接协议送上来，然后走 /api/file/* + /api/terminal/shell，
并验证大响应（多片 / 大文件 cat）——DNS 隧道对大数据量的分片/确认/重传是主要风险面。

三种模式客户端的送法不同（第 81 轮抓包）：
    dns  PublicDNS=host:port                      UDP 上的 DNS 查询
    doh  PublicDNS=https://host:port/dns-query    HTTPS POST /dns-query
    dot  PublicDNS=host:port                      TLS 上 [u16 BE 长度]+DNS 报文
服务端三种都只绑 UDP（第 112 轮实测：官方 doh/dot 的 TCP 端口是拒连的）。
客户端 doh/dot 走的是 HTTPS/DoT，所以这里起一个本地中继把 HTTPS/DoT 翻成 UDP
DNS 查询打到监听器上（相当于真实环境里的公网 DoH/DoT 解析器）。
"""
import base64
import json
import os
import random
import socket
import subprocess
import urllib.parse
import sys
import time
import urllib.request as u

BASE = os.environ.get("VS_BASE", "http://127.0.0.1:18084")
USER, PASS = os.environ.get("VS_USER", "admin"), os.environ.get("VS_PASS", "qwe123qwe")
VERBOSE = "-v" in sys.argv
ARGS = [a for a in sys.argv[1:] if not a.startswith("-")]
TOK = ""
ok = fail = 0


def call(path, body, timeout=30):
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


def post(path, body, timeout=30):
    d, ms = call(path, body, timeout)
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



# ---- doh/dot 中继：官方监听器只绑 UDP，客户端却按 HTTPS/DoT 发查询 ----
# 真客户端 Mode=doh 时往 PublicDNS（公网 DoH 解析器）发 HTTPS POST；解析器再把
# 查询用普通 UDP DNS 打到你的监听器上。dns_e2e 里没有公网解析器，就在本地起一个
# 中继：HTTPS POST /dns-query（DoH）或 TLS + [u16 BE 长度]（DoT）→ 转成 UDP 发给
# 监听器端口，再把 UDP 应答原路返回。这样官方和重建都能跑同一套用例。

_relay_cert = [None]


def relay_cert():
    if _relay_cert[0] is None:
        base = "/tmp/vs_dnsrelay_%d" % os.getpid()
        subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
                        "-keyout", base + ".key", "-out", base + ".crt", "-days", "2",
                        "-subj", "/CN=127.0.0.1"], check=True,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        _relay_cert[0] = (base + ".crt", base + ".key")
    return _relay_cert[0]


def udp_q(port, msg, timeout=5.0):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.settimeout(timeout)
    try:
        s.sendto(msg, ("127.0.0.1", port))
        d, _ = s.recvfrom(8192)
        return d
    finally:
        s.close()


def start_doh_relay(fwd):
    import http.server
    import ssl
    import threading

    class H(http.server.BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def _rsp(self, msg):
            try:
                r = udp_q(fwd, msg)
            except Exception:
                r = b""
            self.send_response(200)
            self.send_header("Content-Type", "application/dns-message")
            self.send_header("Content-Length", str(len(r)))
            self.end_headers()
            self.wfile.write(r)

        def do_POST(self):
            n = int(self.headers.get("Content-Length") or 0)
            self._rsp(self.rfile.read(n))

        def do_GET(self):
            q = urllib.parse.urlparse(self.path).query
            d = urllib.parse.parse_qs(q).get("dns", [""])[0]
            self._rsp(base64.urlsafe_b64decode(d + "=" * (-len(d) % 4)))

        def log_message(self, *a):
            pass

    srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain(*relay_cert())
    srv.socket = ctx.wrap_socket(srv.socket, server_side=True)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv.server_address[1], srv


def start_dot_relay(fwd):
    import ssl
    import struct
    import threading

    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain(*relay_cert())
    ls = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    ls.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    ls.bind(("127.0.0.1", 0))
    ls.listen(32)
    port = ls.getsockname()[1]

    def recvall(c, n):
        buf = b""
        while len(buf) < n:
            d = c.recv(n - len(buf))
            if not d:
                return b""
            buf += d
        return buf

    def handle(c):
        # 每条查询单独一个线程转发（DoT 上客户端会连着塞好几条查询，不并发的话
        # 前一条还在等 UDP 应答就把后面的堵死了 —— 实测官方 dot 会因此慢 ~20s）。
        wlock = threading.Lock()
        try:
            cs = ctx.wrap_socket(c, server_side=True)
        except Exception:
            try:
                c.close()
            except Exception:
                pass
            return

        def worker(ws, msg):
            try:
                r = udp_q(fwd, msg, timeout=20)
            except Exception:
                r = b""
            if not r:
                return
            with wlock:
                try:
                    ws.sendall(struct.pack(">H", len(r)) + r)
                except Exception:
                    pass

        try:
            while True:
                h = recvall(cs, 2)
                if len(h) < 2:
                    return
                ln = struct.unpack(">H", h)[0]
                msg = recvall(cs, ln)
                if len(msg) < ln:
                    return
                threading.Thread(target=worker, args=(cs, msg), daemon=True).start()
        except Exception:
            pass
        finally:
            try:
                c.close()
            except Exception:
                pass

    def serve():
        while True:
            try:
                c, _ = ls.accept()
            except Exception:
                return
            threading.Thread(target=handle, args=(c,), daemon=True).start()

    threading.Thread(target=serve, daemon=True).start()
    return port, ls


def pubdns(mode, port, relay=None):
    if mode == "doh":
        return "https://127.0.0.1:%d/dns-query" % (relay or port)
    if mode == "dot":
        return "127.0.0.1:%d" % (relay or port)
    return "127.0.0.1:%d" % port


def run_mode(mode):
    global TOK
    salt = "dns" + os.urandom(3).hex()
    vkey = "dnsvkey" + os.urandom(3).hex()
    port = random.randint(25000, 26999)
    relay_srv = None
    relay_port = 0
    if mode == "doh":
        relay_port, relay_srv = start_doh_relay(port)
    elif mode == "dot":
        relay_port, relay_srv = start_dot_relay(port)
    r = post("/api/listener/add", {
        "Remark": "dnse2e", "ListenAddr": "0.0.0.0:%d" % port,
        "ConnectAddr": "127.0.0.1:%d" % port, "Mode": mode, "Vkey": vkey,
        "EncryptSalt": salt, "DNSDomain": "t.vs", "MaxDNSsize": 512,
        "PublicDNS": pubdns(mode, port, relay_port),
        "PingInterval": 30, "DisconnectTimeout": 60})
    check(mode + " listener/add", r.get("code") == 0, str(r)[:120])
    items = (post("/api/listener/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
    lids = [x["Id"] for x in items if x.get("Remark") == "dnse2e"]
    if not lids:
        print("listener not found")
        return
    lid = max(lids)
    for op in ("stop", "start"):
        post("/api/listener/" + op, {"id": lid})
        time.sleep(0.3)
    req = u.Request(BASE + "/api/download/stageless?id=%d&arch=linux_arm64" % lid)
    req.add_header("Token", TOK)
    with u.urlopen(req, timeout=60) as r2:
        payload = r2.read()
    pl = "/tmp/vs_dnse2e_%d.bin" % os.getpid()
    open(pl, "wb").write(payload)
    os.chmod(pl, 0o755)

    subprocess.Popen([pl], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    cid = 0
    ready = False
    lastd = {}
    t0 = time.time()
    while time.time() - t0 < 45:
        items = (post("/api/client/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
        new = [i for i in items if i.get("IsConnect") and i.get("Tp") in ("dns", mode)]
        if new:
            cid = max(i["Id"] for i in new)
            d, _ = call("/api/file/ls", {"id": cid, "path": "/"}, 10)
            lastd = d
            ready = d.get("code") == 0
            if ready:
                break
        time.sleep(0.5)
    check(mode + " client online", cid > 0, "cid=%s" % cid)
    items2 = (post("/api/client/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
    row = next((i for i in items2 if i["Id"] == cid), {}) if cid else {}
    _a = row.get("Addr") or ""
    check(mode + " client Addr (16位会话id)", len(_a) == 16 and all(ch in "0123456789abcdef" for ch in _a), "Addr=%r" % _a)
    check(mode + " ls /", ready, str(lastd)[:200])
    try:
        if cid and ready:
            r = post("/api/file/touch", {"id": cid, "path": "/tmp", "target": "dnse2e.txt"})
            check(mode + " touch", r.get("code") == 0, str(r)[:100])
            r = post("/api/file/edit", {"id": cid, "path": "/tmp", "target": "dnse2e.txt", "content": "hello dns"})
            check(mode + " edit", r.get("code") == 0, str(r)[:100])
            r = post("/api/file/cat", {"id": cid, "path": "/tmp", "target": "dnse2e.txt"})
            check(mode + " cat", r.get("code") == 0 and (r.get("result") or {}).get("content") == "hello dns", str(r)[:120])
            r = post("/api/file/mkdir", {"id": cid, "path": "/tmp", "target": "dnse2edir"})
            check(mode + " mkdir", r.get("code") == 0, str(r)[:100])
            r = post("/api/file/rm", {"id": cid, "path": "/tmp", "target": "dnse2e.txt"})
            check(mode + " rm", r.get("code") == 0, str(r)[:100])
            r = post("/api/terminal/shell", {"id": cid, "command": "whoami"}, 40)
            check(mode + " terminal/shell", r.get("code") == 0, str(r)[:100])
            d = "/tmp/dnse2e_many"
            os.makedirs(d, exist_ok=True)
            for i in range(80):
                open("%s/f%04d.txt" % (d, i), "w").write("x")
            r = post("/api/file/ls", {"id": cid, "path": d}, 120)
            n = len((r.get("result") or {}).get("items") or [])
            check(mode + " ls 大目录（多片响应）", r.get("code") == 0 and n == 80, "items=%s" % n)
            txt = "\n".join("line %05d" % i for i in range(400))
            open("/tmp/dnse2e_big.txt", "w").write(txt)
            r = post("/api/file/cat", {"id": cid, "path": "/tmp", "target": "dnse2e_big.txt"}, 180)
            got = (r.get("result") or {}).get("content") or ""
            check(mode + " cat 大文本 (~4KB)", r.get("code") == 0 and len(got) == len(txt), "len=%d/%d" % (len(got), len(txt)))
            big = os.urandom(30 * 1024)
            open("/tmp/dnse2e_big.bin", "wb").write(big)
            r = post("/api/file/cat", {"id": cid, "path": "/tmp", "target": "dnse2e_big.bin"}, 180)
            check(mode + " cat 大二进制 (~30KB)", r.get("code") == 0, str(r)[:80])
    finally:
        subprocess.run("pkill -f ^%s" % pl, shell=True)
        subprocess.run("rm -rf /tmp/dnse2e_many /tmp/dnse2edir /tmp/dnse2e.txt /tmp/dnse2e_big.bin /tmp/dnse2e_big.txt %s" % pl, shell=True)


def main():
    global TOK
    d, _ = call("/api/login", {"username": USER, "password": PASS})
    TOK = (d.get("result") or {}).get("token", "")
    if not TOK:
        print("login failed:", d)
        return 2
    modes = ARGS or ["dns", "doh", "dot"]
    for m in modes:
        if VERBOSE:
            print("==", m)
        run_mode(m)
    print("合计: PASS=%d FAIL=%d" % (ok, fail))
    return 0 if fail == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
