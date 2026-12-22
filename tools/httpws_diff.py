#!/usr/bin/env python3
"""httpws_diff.py —— 管理面两个 WebSocket 接口的 HTTP 升级层对拍（官方 vs rebuild）。

  /api/terminal/ws、/api/screen/ws（internal/httpx/ws.go 的 Upgrade）

逐条发原始 HTTP 请求（带有效 token），比：响应头字节 + 是否立刻关连接。

**要先有一个在线客户端**（比如起个 listener + `tools/fakeclient`），否则两个接口
都在"升级前"就回 `client is close`，等于只测到鉴权那一段。脚本会自动找
`/api/client/list` 里 `IsConnect=True` 的那条当 id（两边各自找）。

    python3 tools/httpws_diff.py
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


def call(base, path, body=None, tok=None):
    r = u.Request(base + path, data=json.dumps(body or {}).encode(),
                  headers={"Content-Type": "application/json"})
    if tok:
        r.add_header("token", tok)
    with u.urlopen(r, timeout=30) as x:
        return json.loads(x.read() or b"{}")


def login(base):
    return (call(base, "/api/login", {"username": USER, "password": PASS}).get("result") or {}).get("token", "")


UP = ["Upgrade: websocket", "Connection: Upgrade",
      "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==", "Sec-WebSocket-Version: 13"]


def req(path, up, method="GET", proto="HTTP/1.1", host="127.0.0.1"):
    lines = [("%s %s %s" % (method, path, proto)).encode()]
    if host:
        lines.append(("Host: " + host).encode())
    lines += [h.encode() for h in up]
    return b"\r\n".join(lines) + b"\r\n\r\n"


def online_id(base, tok):
    """找一个在线客户端（IsConnect=True）的 Id；没有就回 1。"""
    items = (call(base, "/api/client/list", {"page": 1, "pageSize": 500}, tok).get("result") or {}).get("items") or []
    for it in items:
        if it.get("IsConnect"):
            return it["Id"]
    return 1


def cases(tok, cid=1):
    def p(q=""):
        return "/api/terminal/ws?id=%d&token=%s%s" % (cid, tok, q)
    out = [
        ("ok", p(), UP),
        ("no_upgrade", p(), []),
        ("no_conn", p(), ["Upgrade: websocket", "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==",
                          "Sec-WebSocket-Version: 13"]),
        ("no_upg_hdr", p(), ["Connection: Upgrade", "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==",
                             "Sec-WebSocket-Version: 13"]),
        ("upg_case", p(), ["Upgrade: WebSocket", "Connection: Upgrade",
                           "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==", "Sec-WebSocket-Version: 13"]),
        ("no_key", p(), ["Upgrade: websocket", "Connection: Upgrade", "Sec-WebSocket-Version: 13"]),
        ("short_key", p(), ["Upgrade: websocket", "Connection: Upgrade", "Sec-WebSocket-Key: YWJj"]),
        ("ver8", p(), ["Upgrade: websocket", "Connection: Upgrade",
                       "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==", "Sec-WebSocket-Version: 8"]),
        ("post", p(), UP),
        ("http10", p(), UP),
        ("no_host", p(), UP),
        ("id0", "/api/terminal/ws?id=0&token=%s" % tok, UP),
        ("id999", "/api/terminal/ws?id=999&token=%s" % tok, UP),
        ("noid", "/api/terminal/ws?token=%s" % tok, UP),
        ("bad_id", "/api/terminal/ws?id=abc&token=%s" % tok, UP),
        ("screen_ok", "/api/screen/ws?id=%d&token=%s" % (cid, tok), UP),
        ("screen_noup", "/api/screen/ws?id=%d&token=%s" % (cid, tok), []),
        ("screen_id999", "/api/screen/ws?id=999&token=%s" % tok, UP),
        ("proto_ws", p(), [h if not h.startswith("Sec-WebSocket-Version") else
                           "Sec-WebSocket-Protocol: %s" % tok for h in UP]),
    ]
    return out


def probe(port, raw):
    s = socket.create_connection(("127.0.0.1", port), timeout=3)
    s.sendall(raw)
    time.sleep(0.35)
    s.settimeout(0.5)
    out = b""
    try:
        while len(out) < 4096:
            d = s.recv(4096)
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
    head, _, body = out.partition(b"\r\n\r\n")
    ls = head.split(b"\r\n")
    status = ls[0].decode("latin1")
    hdrs = sorted(x.decode("latin1") for x in ls[1:] if not x[:5].lower() == b"date:")
    if status.startswith("HTTP/1.1 101"):
        # 101 之后的帧不确定（终端/屏幕数据），只比握手头
        return " | ".join([status] + hdrs)
    return "%s | %s | body=%s | closed=%s" % (status, " ".join(hdrs), body.hex(), closed)


def main():
    to, tn = login(ORIG), login(NEW)
    co, cn = online_id(ORIG, to), online_id(NEW, tn)
    print("在线客户端 id: 官方 %d / 重建 %d" % (co, cn))
    same = diff = 0
    for name, path, up in cases(to, co):
        path_n = path.replace(to, tn).replace("id=%d&" % co, "id=%d&" % cn)
        if name == "post":
            a = probe(8083, req(path, up, method="POST"))
            b = probe(18084, req(path_n, up, method="POST"))
        elif name == "http10":
            a = probe(8083, req(path, up, proto="HTTP/1.0"))
            b = probe(18084, req(path_n, up, proto="HTTP/1.0"))
        elif name == "no_host":
            a = probe(8083, req(path, up, host=""))
            b = probe(18084, req(path_n, up, host=""))
        else:
            a = probe(8083, req(path, up))
            b = probe(18084, req(path_n, up))
        if a == b:
            same += 1
            print("  SAME %-14s %s" % (name, a[:90]))
        else:
            diff += 1
            print("  DIFF %-14s\n    官方: %s\n    重建: %s" % (name, a[:160], b[:160]))
    print("合计 %d 条: SAME=%d DIFF=%d" % (len(cases(to)), same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
