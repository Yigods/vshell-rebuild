#!/usr/bin/env python3
"""headers_diff.py —— HTTP **响应头和头顺序**的逐字节对拍（官方 8083 vs 重建 18084）。

compare.py / routes_diff.py 只比响应体（外加 static 那两个头），所以"头和头顺序"
这一类差异一直没被覆盖：第 106 轮随手看一眼 401 就发现重建多带了
`X-Content-Type-Options: nosniff`、`Content-Type` 也被排到了前面（都是因为用了
`http.Error`）。这个工具把**状态行 + 全部响应头（含顺序）+ 空行**逐字节比。

对每条路由发两种请求：
  * 带 token、body `{}`（正常/鉴权通过路径）；
  * 不带 token（401/鉴权失败路径）。
再补几条静态资源请求（`/`、`/index.html`、`/nope`、`/app.config.js`、`/logo.png`）。
`Date` 归一化（两边各取当前时间），其余头原样比。

用法（容器内，run.sh 起好环境后）：
    cd /w/rebuild && python3 tools/headers_diff.py
"""
import json
import re
import socket
import sys

ORIG = ("127.0.0.1", 8083)
NEW = ("127.0.0.1", 18084)
USER, PASS = "admin", "qwe123qwe"
ROUTES = "/w/re2src/routes.txt"
DATE_RE = re.compile(rb"(?im)^Date: .*$")
# dashboard/info 里的 cpu/disk 是环境采样值，位数会变 → Content-Length 跟着变
CLEN_RE = re.compile(rb"(?im)^Content-Length: \d+\r?\n")


def raw(host, req):
    s = socket.create_connection(host, timeout=10)
    s.sendall(req)
    out = b""
    try:
        while b"\r\n\r\n" not in out:
            b = s.recv(65536)
            if not b:
                break
            out += b
    except Exception:  # noqa: BLE001
        pass
    s.close()
    return out


def head_of(resp):
    """状态行 + 头（含顺序），Date 抹掉。"""
    h, _, _ = resp.partition(b"\r\n\r\n")
    return DATE_RE.sub(b"Date: <date>", h)


def req(method, path, tok=None, body=b"{}", basic=False):
    lines = ["%s %s HTTP/1.1" % (method, path), "Host: 127.0.0.1", "Connection: close"]
    if basic:
        import base64
        lines.append("Authorization: Basic " + base64.b64encode(("%s:%s" % (USER, PASS)).encode()).decode())
    if body is not None:
        lines.append("Content-Type: application/json")
        lines.append("Content-Length: %d" % len(body))
    if tok:
        lines.append("token: %s" % tok)
    return ("\r\n".join(lines) + "\r\n\r\n").encode() + (body or b"")


def login(host):
    resp = raw(host, req("POST", "/api/login", body=json.dumps({"username": USER, "password": PASS}).encode()))
    _, _, body = resp.partition(b"\r\n\r\n")
    try:
        return (json.loads(body).get("result") or {}).get("token", "")
    except Exception:  # noqa: BLE001
        return ""


def main():
    to, tn = login(ORIG), login(NEW)
    if not to or not tn:
        print("login failed", bool(to), bool(tn))
        return 2
    # routes.txt 里的路由是前端的（不带 /api 前缀，baseURL 补；已经带 /api 的那几条除外）
    seen_r, routes = set(), []
    for line in open(ROUTES, encoding="utf-8"):
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        pth = line if line.startswith("/api") else "/api" + line
        if pth not in seen_r:
            seen_r.add(pth)
            routes.append(pth)
    routes.sort()
    cases = []
    for r in routes:
        cases.append(("POST+tok " + r, req("POST", r, to), req("POST", r, tn)))
        cases.append(("POST-notok " + r, req("POST", r), req("POST", r)))
    for p in ("/", "/index.html", "/nope", "/app.config.js", "/logo.png", "/assets/index.js"):
        cases.append(("GET " + p, req("GET", p, body=None), req("GET", p, body=None)))
        cases.append(("GET+basic " + p, req("GET", p, body=None, basic=True),
                      req("GET", p, body=None, basic=True)))
    same = diff = 0
    seen = set()
    for name, ra, rb in cases:
        ha, hb = head_of(raw(ORIG, ra)), head_of(raw(NEW, rb))
        if "/api/dashboard/info" in name:
            ha, hb = CLEN_RE.sub(b"Content-Length: <n>\n", ha), CLEN_RE.sub(b"Content-Length: <n>\n", hb)
        # 同一个形状的差异只报一次（68 条路由的 401 头是一样的）
        key = (ha, hb)
        if ha == hb:
            same += 1
            continue
        diff += 1
        if key in seen:
            print("  DIFF %s（同上）" % name)
            continue
        seen.add(key)
        print("  DIFF %s" % name)
        print("    官方: %r" % ha)
        print("    重建: %r" % hb)
    print("合计 %d 条: SAME=%d DIFF=%d" % (len(cases), same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
