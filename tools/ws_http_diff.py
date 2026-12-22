#!/usr/bin/env python3
"""ws_http_diff.py —— ws 监听器的 HTTP 升级层对拍：官方 8083 vs rebuild 18084。

第 96 轮量出来的官方规则（`internal/core/ws.go` 的 upgradeWS 照着改）：

  * 非 HTTP（不是 "GET "/"POST " 开头）→ 直接关（一个字都不回）
  * 请求行畸形（"GARBAGE / HTTP/1.1" / "GET / HTTP/abc" / 空行）→ 直接关
  * 请求行没问题、MIME 头行坏掉（没有冒号）→ 400 `malformed HTTP request`（22B，无换行）
  * Upgrade 判定**只看**：方法 == GET、HTTP/1.1、Host 非空、有 Sec-WebSocket-Version 头、
      Sec-WebSocket-Key 是 16 字节 base64。**不看 Upgrade / Connection 头**
      （一个都不给、或 Connection 写成 keep-alive，照样 101）。不满足 → 假 nginx 页（717B）
  * Sec-WebSocket-Version 有但不是 "13"（含空串、含 "13, 8"）→ 426 + Sec-WebSocket-Version: 13
      + `handshake error: bad "Sec-WebSocket-Version" header`（51B，无换行），然后关连接
  * 全过 → 101 + Sec-WebSocket-Accept；之后是**裸 core 帧**（不做 WebSocket 分帧）

用法（容器内，run.sh 起好环境后）：
    cd /w/rebuild && python3 tools/ws_http_diff.py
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
SALT, VKEY = "wshttpsalt", "wsvkey"


def call(base, path, body=None, tok=None):
    r = u.Request(base + path, data=json.dumps(body or {}).encode(),
                  headers={"Content-Type": "application/json"})
    if tok:
        r.add_header("token", tok)
    with u.urlopen(r, timeout=30) as x:
        return json.loads(x.read() or b"{}")


def setup(base, port):
    tok = (call(base, "/api/login", {"username": USER, "password": PASS}).get("result") or {}).get("token", "")
    lid = 0
    for _ in range(5):
        call(base, "/api/listener/add", {
            "Remark": "wshttp", "ListenAddr": "0.0.0.0:%d" % port,
            "ConnectAddr": "ws://127.0.0.1:%d/ws" % port,
            "WsConnectAddr": "ws://127.0.0.1:%d/ws" % port, "Mode": "ws", "Vkey": VKEY,
            "EncryptSalt": SALT, "PingInterval": 30, "DisconnectTimeout": 60}, tok)
        items = (call(base, "/api/listener/list", {"page": 1, "pageSize": 500}, tok).get("result") or {}).get("items") or []
        ids = [x["Id"] for x in items if x.get("Remark") == "wshttp"]
        if ids:
            lid = max(ids)
            break
        time.sleep(0.3)
    if not lid:
        raise SystemExit("listener/add 没成功: " + base)
    call(base, "/api/listener/stop", {"id": lid}, tok)
    time.sleep(0.15)
    call(base, "/api/listener/start", {"id": lid}, tok)
    time.sleep(0.3)


K = "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ=="
V = "Sec-WebSocket-Version: 13"


def req(lines, proto="HTTP/1.1", method="GET", path="/ws"):
    return ("%s %s %s\r\n" % (method, path, proto)).encode() + "".join(l + "\r\n" for l in lines).encode() + b"\r\n"


CASES = {
    "ok_ws": req(["Host: x", "Upgrade: websocket", "Connection: Upgrade", K, V]),
    "plain_get": b"GET / HTTP/1.1\r\nHost: x\r\n\r\n",
    "no_key": req(["Host: x", "Upgrade: websocket", "Connection: Upgrade", V]),
    "no_upgrade_hdr": req(["Host: x", "Connection: Upgrade", K, V]),
    "no_conn": req(["Host: x", "Upgrade: websocket", K, V]),
    "conn_keepalive": req(["Host: x", "Upgrade: websocket", "Connection: keep-alive", K, V]),
    "only_keyver": req(["Host: x", K, V]),
    "ver_8": req(["Host: x", "Upgrade: websocket", "Connection: Upgrade", K, "Sec-WebSocket-Version: 8"]),
    "ver_13_8": req(["Host: x", "Upgrade: websocket", "Connection: Upgrade", K, "Sec-WebSocket-Version: 13, 8"]),
    "ver_empty": req(["Host: x", "Upgrade: websocket", "Connection: Upgrade", K, "Sec-WebSocket-Version: "]),
    "no_version": req(["Host: x", "Upgrade: websocket", "Connection: Upgrade", K]),
    "ver8_nokey": req(["Host: x", "Upgrade: websocket", "Connection: Upgrade", "Sec-WebSocket-Version: 8"]),
    "bad_key": req(["Host: x", "Upgrade: websocket", "Connection: Upgrade", "Sec-WebSocket-Key: notbase64!!", V]),
    "short_key": req(["Host: x", "Upgrade: websocket", "Connection: Upgrade", "Sec-WebSocket-Key: YWJj", V]),
    "no_host": req(["Upgrade: websocket", "Connection: Upgrade", K, V]),
    "post": req(["Host: x", "Upgrade: websocket", "Connection: Upgrade", K, V], method="POST"),
    "post_plain": b"POST /ws HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n",
    "put": b"PUT /ws HTTP/1.1\r\nHost: x\r\n\r\n",
    "garbage_method": b"GARBAGE / HTTP/1.1\r\nHost: x\r\n\r\n",
    "http10": req(["Host: x", "Upgrade: websocket", "Connection: Upgrade", K, V], proto="HTTP/1.0"),
    "bad_version_line": b"GET /ws HTTP/abc\r\nHost: x\r\n\r\n",
    "bad_reqline": b"GET /ws HTTP/1.1\r\nBad Header Without Colon\r\n\r\n",
    "empty_req": b"\r\n\r\n",
    "garbage": b"hello world this is not http\r\n\r\n",
    "path_root": req(["Host: x", "Upgrade: websocket", "Connection: Upgrade", K, V], path="/"),
    "origin_evil": req(["Host: x", "Upgrade: websocket", "Connection: Upgrade", K, V, "Origin: http://evil.com"]),
}


def probe(port, raw):
    s = socket.create_connection(("127.0.0.1", port), timeout=3)
    s.sendall(raw)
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
        s.settimeout(0.5)
        closed = (s.recv(1) == b"")
    except Exception:
        pass
    s.close()
    return out.hex() + ("|closed" if closed else "")


def main():
    p1 = 29300 + (os.getpid() % 150)
    p2 = 29500 + (os.getpid() % 150)
    setup(ORIG, p1)
    setup(NEW, p2)
    same = diff = 0
    for name, raw in CASES.items():
        a = probe(p1, raw)
        b = probe(p2, raw)
        if a == b:
            same += 1
            print("  SAME %-16s %s" % (name, a[:70]))
        else:
            diff += 1
            print("  DIFF %-16s\n    官方: %s\n    重建: %s" % (name, a[:120], b[:120]))
    print("合计 %d 条: SAME=%d DIFF=%d" % (len(CASES), same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
