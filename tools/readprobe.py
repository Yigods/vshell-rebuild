#!/usr/bin/env python3
"""readprobe.py —— 读 /api/... 的实际 handler（用未知方法探测是否路由存在，不产生副作用）。

用法: python3 tools/readprobe.py 8083 18084   （逐路由 × 方法对比状态码/正文形状）
"""
import json, sys, urllib.request as u, urllib.error as ue

def call(base, path, body, tok, method="POST"):
    req = u.Request(base + path, data=json.dumps(body or {}).encode(),
                    headers={"Content-Type": "application/json", "token": tok}, method=method)
    try:
        r = u.urlopen(req, timeout=10)
        return r.status, r.read()[:120].decode("utf8", "replace")
    except ue.HTTPError as e:
        return e.code, e.read()[:120].decode("utf8", "replace")
    except Exception as e:
        return -1, str(e)

def login(base):
    req = u.Request(base + "/api/login", data=json.dumps({"username": "admin", "password": "qwe123qwe"}).encode(),
                    headers={"Content-Type": "application/json"})
    return json.loads(u.urlopen(req, timeout=10).read())["result"]["token"]

def main():
    tok = {b: login(b) for b in ("http://127.0.0.1:8083", "http://127.0.0.1:18084")}
    cands = sys.argv[1:] or []
    for p in cands:
        line = []
        for base in tok:
            s, b = call(base, p, {"id": 1}, tok[base], method="GET")
            line.append("%s %s" % (s, b[:40].replace("\n", " ")))
        print("%-34s | %s" % (p, " | ".join(line)))

if __name__ == "__main__":
    main()
