#!/usr/bin/env python3
"""tcp_http_diff.py —— tcp 监听器伪装层（6 字节嗅探 + 假 nginx 页）对拍。

官方 vs rebuild，逐条比：响应字节 + 之后是否关连接。

    python3 tools/tcp_http_diff.py      # 容器里，run.sh 起好两侧
"""
import json
import os
import socket
import sys
import time
import urllib.request as u

ORIG = os.environ.get("VS_ORIG", "http://127.0.0.1:8083")
NEW = os.environ.get("VS_NEW", "http://127.0.0.1:18084")
USER, PASS = "admin", "qwe123qwe"
SALT, VKEY = "tcpsalt", "tcpvkey"


def call(base, path, body=None, tok=None):
    r = u.Request(base + path, data=json.dumps(body or {}).encode(),
                  headers={"Content-Type": "application/json"})
    if tok:
        r.add_header("token", tok)
    with u.urlopen(r, timeout=30) as x:
        return json.loads(x.read() or b"{}")


def setup(base, port):
    tok = (call(base, "/api/login", {"username": USER, "password": PASS}).get("result") or {}).get("token", "")
    call(base, "/api/listener/add", {
        "Remark": "tcphttp", "ListenAddr": "0.0.0.0:%d" % port,
        "ConnectAddr": "127.0.0.1:%d" % port, "Mode": "tcp", "Vkey": VKEY,
        "EncryptSalt": SALT, "PingInterval": 30, "DisconnectTimeout": 60}, tok)
    items = (call(base, "/api/listener/list", {"page": 1, "pageSize": 500}, tok).get("result") or {}).get("items") or []
    lid = max(x["Id"] for x in items if x.get("Remark") == "tcphttp")
    call(base, "/api/listener/stop", {"id": lid}, tok)
    time.sleep(0.15)
    call(base, "/api/listener/start", {"id": lid}, tok)
    time.sleep(0.3)


CASES = {
    "plain_get": b"GET / HTTP/1.1\r\nHost: x\r\n\r\n",
    "plain_post": b"POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n",
    "post_body": b"POST /a HTTP/1.1\r\nHost: x\r\nContent-Length: 5\r\n\r\nhelloGET / HTTP/1.1\r\n",
    "get_ws_headers": b"GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
                      b"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n",
    "get_http10": b"GET / HTTP/1.0\r\nHost: x\r\n\r\n",
    "get_nohost": b"GET / HTTP/1.1\r\n\r\n",
    "get_path": b"GET /a/b/c?x=1&y=2 HTTP/1.1\r\nHost: h\r\nUser-Agent: curl/8\r\n\r\n",
    "get_bad_hdr": b"GET / HTTP/1.1\r\nBad Header Without Colon\r\n\r\n",
    "get_bad_reqline": b"GET /xyz\r\n\r\n",
    "get_hdr_only": b"GET / HTTP/1.1\r\n",
    "get_empty": b"GET \r\n\r\n",
    "put": b"PUT / HTTP/1.1\r\nHost: x\r\n\r\n",
    "head": b"HEAD / HTTP/1.1\r\nHost: x\r\n\r\n",
    "lower_get": b"get / HTTP/1.1\r\nHost: x\r\n\r\n",
    "garbage": b"hello world this is not http\r\n\r\n",
    "pipelined": b"GET / HTTP/1.1\r\nHost: x\r\n\r\nGET / HTTP/1.1\r\nHost: x\r\n\r\n",
    "ws_no_key": b"GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
                 b"Sec-WebSocket-Version: 13\r\n\r\n",
    "ws_ver8": b"GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
               b"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 8\r\n\r\n",
    "ws_no_upgrade_hdr": b"GET /ws HTTP/1.1\r\nHost: x\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"
                         b"Sec-WebSocket-Version: 13\r\n\r\n",
    "ws_post": b"POST /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
               b"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nContent-Length: 0\r\n\r\n",
    "partial_get": b"GET",
    "partial_get2": b"GET ",
    "partial_post": b"POST",
}


def probe(port, raw, half=False):
    s = socket.create_connection(("127.0.0.1", port), timeout=3)
    s.sendall(raw)
    if half:
        try:
            s.shutdown(socket.SHUT_WR)
        except Exception:
            pass
    time.sleep(0.35)
    s.settimeout(0.5)
    out = b""
    try:
        while True:
            d = s.recv(65536)
            if not d:
                break
            out += d
    except Exception:
        pass
    closed = False
    try:
        s.settimeout(0.4)
        closed = (s.recv(1) == b"")
    except Exception:
        pass
    s.close()
    return out.hex() + ("|closed" if closed else "")


def main():
    p1 = 29700 + (os.getpid() % 120)
    p2 = 29900 + (os.getpid() % 120)
    setup(ORIG, p1)
    setup(NEW, p2)
    same = diff = 0
    for name, raw in CASES.items():
        half = name.startswith("partial_")
        a = probe(p1, raw, half)
        b = probe(p2, raw, half)
        if a == b:
            same += 1
            print("  SAME %-16s %s" % (name, a[:64]))
        else:
            diff += 1
            print("  DIFF %-16s\n    官方: %s\n    重建: %s" % (name, a[:140], b[:140]))
    print("合计 %d 条: SAME=%d DIFF=%d" % (len(CASES), same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
