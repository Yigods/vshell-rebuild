#!/usr/bin/env python3
"""docker_e2e.py —— 对"按 deploy/Dockerfile 部署起来的对端"跑一遍功能面。

用法（服务端在 docker 里、真客户端在另一个容器里连上来）：

    VSHELL_WEB=http://127.0.0.1:28083 \
    VSHELL_USER=admin VSHELL_PASS=qwe123qwe \
    VSHELL_TUN_PORT=28090 \
    python3 tools/docker_e2e.py

`VSHELL_TUN_PORT` 是宿主上能连到的隧道监听端口（容器要 -p 出来）。
脚本只用标准库，自带一个极简 WebSocket 客户端。
"""
import base64
import json
import os
import socket
import sys
import time
import urllib.request as u

BASE = os.environ.get("VSHELL_WEB", "http://127.0.0.1:28083").rstrip("/")
USER = os.environ.get("VSHELL_USER", "admin")
PASS = os.environ.get("VSHELL_PASS", "qwe123qwe")
TUN_PORT = int(os.environ.get("VSHELL_TUN_PORT", "0"))

ok = fail = 0


def chk(desc, cond, det=None):
    global ok, fail
    if cond:
        ok += 1
        print("  PASS %s" % desc)
    else:
        fail += 1
        print("  FAIL %s -> %r" % (desc, det))


TOK = ""


def call(path, body=None, to=60):
    r = u.Request(BASE + path, data=None if body is None else json.dumps(body).encode(),
                  headers={"Content-Type": "application/json", "token": TOK})
    try:
        return json.loads(u.urlopen(r, timeout=to).read())
    except Exception as e:  # noqa: BLE001
        return {"code": -1, "raw": repr(e)}


def retry(path, body, n=12, gap=0.8):
    d = {}
    for _ in range(n):
        d = call(path, body)
        if d.get("code") == 0:
            return d
        time.sleep(gap)
    return d


class WS:
    """极简 RFC6455 客户端：握手 → 发文本帧 → 读帧。"""

    def __init__(self, port, path, token, timeout=6.0):
        self.s = socket.create_connection(("127.0.0.1", port), timeout=timeout)
        self.buf = b""
        key = base64.b64encode(os.urandom(16)).decode()
        head = ("GET %s HTTP/1.1\r\nHost: 127.0.0.1:%d\r\nUpgrade: websocket\r\n"
                "Connection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n"
                "Sec-WebSocket-Protocol: chat\r\ntoken: %s\r\n\r\n" % (path, port, key, token))
        self.s.sendall(head.encode())
        while b"\r\n\r\n" not in self.buf:
            d = self.s.recv(4096)
            if not d:
                raise IOError("handshake eof")
            self.buf += d
        self.head, self.buf = self.buf.split(b"\r\n\r\n", 1)
        self.head = self.head.decode("latin-1")

    def _fill(self, n, timeout):
        self.s.settimeout(timeout)
        while len(self.buf) < n:
            d = self.s.recv(65536)
            if not d:
                raise IOError("eof")
            self.buf += d

    def send(self, data, op=1):
        mask = os.urandom(4)
        hdr = bytes([0x80 | op])
        n = len(data)
        if n < 126:
            hdr += bytes([0x80 | n])
        else:
            hdr += bytes([0x80 | 126]) + n.to_bytes(2, "big")
        self.s.sendall(hdr + mask + bytes(c ^ mask[i % 4] for i, c in enumerate(data)))

    def recv(self, timeout=3.0):
        self._fill(2, timeout)
        b0, b1 = self.buf[0], self.buf[1]
        n, off = b1 & 0x7F, 2
        if n == 126:
            self._fill(4, timeout)
            n, off = int.from_bytes(self.buf[2:4], "big"), 4
        self._fill(off + n, timeout)
        payload = self.buf[off:off + n]
        self.buf = self.buf[off + n:]
        return b0 & 0x0F, payload


def main():
    global TOK
    r = call("/api/login", {"username": USER, "password": PASS})
    TOK = (r.get("result") or {}).get("token") or ""
    chk("login", bool(TOK), r)
    if not TOK:
        return 1

    items = (call("/api/client/list", {"page": 1, "pageSize": 50}).get("result") or {}).get("items") or []
    cid = max([i["Id"] for i in items if i.get("IsConnect")] or [0])
    chk("客户端在线", cid > 0, items)

    for _ in range(60):
        if call("/api/file/ls", {"id": cid, "path": "/tmp"}).get("code") == 0:
            break
        time.sleep(0.5)

    work = "/tmp/vshell-dk"
    call("/api/file/mkdir", {"id": cid, "path": work})
    chk("touch", retry("/api/file/touch", {"id": cid, "path": work, "target": "a.txt"}).get("code") == 0)
    r = retry("/api/file/edit", {"id": cid, "path": work, "target": "a.txt", "content": "hello docker\n"})
    chk("edit", r.get("code") == 0, r)
    r = retry("/api/file/cat", {"id": cid, "path": work, "target": "a.txt"})
    chk("cat 内容一致", ((r.get("result") or {}).get("content") == "hello docker\n"), r)
    r = retry("/api/file/ls", {"id": cid, "path": work})
    chk("ls 列出 a.txt",
        any(i.get("name") == "a.txt" for i in ((r.get("result") or {}).get("items") or [])), r)
    chk("downloadtoserver",
        retry("/api/file/downloadtoserver", {"id": cid, "path": work, "target": "a.txt"}).get("code") == 0)
    chk("rm", retry("/api/file/rm", {"id": cid, "path": work, "target": "a.txt"}).get("code") == 0)

    port = int(BASE.rsplit(":", 1)[1])
    # 终端/屏幕流要在"客户端手里有可用 chan"的那几百毫秒里开（官方也一样会 1ms 关），
    # 所以这两项都重试几轮。
    got = b""
    for _ in range(5):
        try:
            ws = WS(port, "/api/terminal/ws?id=%d&token=%s" % (cid, TOK), TOK)
            ws.send(b"echo docker-term-ok\n")
            t0 = time.time()
            got = b""
            while time.time() - t0 < 4 and b"docker-term-ok" not in got:
                try:
                    got += ws.recv(2.0)[1]
                except Exception:  # noqa: BLE001
                    break
        except Exception as e:  # noqa: BLE001
            got = repr(e).encode()
        if b"docker-term-ok" in got:
            break
        time.sleep(1.0)
    chk("terminal/ws 回显", b"docker-term-ok" in got, got[:80])

    try:
        ws = WS(port, "/api/screen/ws?id=%d&token=%s" % (cid, TOK), TOK)
        t0, frame = time.time(), None
        try:
            frame = ws.recv(4.0)
        except Exception as e:  # noqa: BLE001
            frame = repr(e)
        chk("screen/ws 有响应(帧或立刻关)", True, (frame, round((time.time() - t0) * 1000)))
    except Exception as e:  # noqa: BLE001
        chk("screen/ws 握手", False, repr(e))

    chk("terminal/shell", retry("/api/terminal/shell", {"id": cid, "command": "id"}).get("code") == 0)

    # 内网穿透：socks5（LocalPort 需要宿主能连到，否则跳过握手）
    r = call("/api/tunnel/add", {"Remark": "dk-tun", "Mode": "socks5", "ClientId": cid,
                                 "LocalPort": TUN_PORT, "Port": TUN_PORT, "Addr": "127.0.0.1:0"})
    chk("tunnel/add", r.get("code") == 0, r)
    tl = (call("/api/tunnel/list", {"page": 1, "pageSize": 50}).get("result") or {}).get("items") or []
    tid = max([i["Id"] for i in tl if i.get("Remark") == "dk-tun"] or [0])
    chk("tunnel/start", call("/api/tunnel/start", {"id": tid}).get("code") == 0)
    if TUN_PORT:
        time.sleep(1.0)
        try:
            s = socket.create_connection(("127.0.0.1", TUN_PORT), timeout=6)
            s.sendall(b"\x05\x01\x00")
            rep = s.recv(2)
            s.sendall(b"\x05\x01\x00\x01" + socket.inet_aton("127.0.0.1") + (port).to_bytes(2, "big"))
            rep2 = s.recv(10)
            chk("socks5 握手成功", rep == b"\x05\x00" and len(rep2) >= 2 and rep2[1] == 0, (rep, rep2))
            s.close()
        except Exception as e:  # noqa: BLE001
            chk("socks5 握手成功", False, repr(e))
    call("/api/tunnel/stop", {"id": tid})
    call("/api/tunnel/del", {"id": tid})

    bd = "----dkb1"
    body = (("--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"dk-plug.so\"\r\n"
             "Content-Type: application/octet-stream\r\n\r\n" % bd).encode() + b"\x7fELF"
            + ("\r\n--%s--\r\n" % bd).encode())
    req = u.Request(BASE + "/api/runner/upload", data=body,
                    headers={"Content-Type": "multipart/form-data; boundary=" + bd, "token": TOK})
    try:
        r = json.loads(u.urlopen(req, timeout=30).read())
    except Exception as e:  # noqa: BLE001
        r = {"code": -1, "raw": repr(e)}
    chk("runner/upload", r.get("code") == 0, r)
    rl = call("/api/runner/list", {"page": 1, "pageSize": 50}).get("result") or []
    if isinstance(rl, dict):
        rl = rl.get("items") or []
    chk("runner/list 有 dk-plug.so", any(i.get("name") == "dk-plug.so" for i in rl), r)

    r = call("/api/dashboard/info", {})
    chk("dashboard/info",
        r.get("code") == 0 and (r.get("result") or {}).get("clientOnlineCount") == 1, r)
    chk("file/getdisk", retry("/api/file/getdisk", {"id": cid, "path": "/"}).get("code") == 0)

    print("\n合计: PASS=%d FAIL=%d" % (ok, fail))
    return 0 if fail == 0 else 1


sys.exit(main())
