#!/usr/bin/env python3
"""compose_check.py —— 验证 compose 里 TLS 反代（默认 https://127.0.0.1:18443）：
跳过自签证书校验登录、dashboard、既有客户端在线，并走反代做一个 terminal WebSocket 回显。
用法：python3 tools/compose_check.py --base https://127.0.0.1:38443 [--redirect http://127.0.0.1:38080]
"""
import argparse, base64, json, os, socket, ssl, sys, time, urllib.request as u

ap = argparse.ArgumentParser()
ap.add_argument("--base", default="https://127.0.0.1:18443")
ap.add_argument("--redirect", default="")
ap.add_argument("--online", action="store_true", help="要求已有在线客户端（否则跳过客户端/WS 用例）")
ap.add_argument("--user", default="admin")
ap.add_argument("--pass", dest="pw", default="qwe123qwe")
a = ap.parse_args()
BASE = a.base.rstrip("/")
ctx = ssl._create_unverified_context()
ok = fail = 0

def chk(name, cond, det=None):
    global ok, fail
    if cond:
        ok += 1; print("  PASS", name)
    else:
        fail += 1; print("  FAIL", name, "->", repr(det)[:200])

def call(path, body=None, tok=""):
    h = {"Content-Type": "application/json"}
    if tok: h["token"] = tok
    r = u.Request(BASE + path, data=None if body is None else json.dumps(body).encode(), headers=h)
    try:
        with u.urlopen(r, timeout=15, context=ctx) as x:
            return json.loads(x.read() or b"{}")
    except Exception as e:  # noqa: BLE001
        return {"code": -1, "raw": repr(e)}

r = call("/api/login", {"username": a.user, "password": a.pw})
tok = (r.get("result") or {}).get("token") or ""
chk("TLS proxy login", bool(tok), r)
if tok:
    r = call("/api/dashboard/info", {}, tok)
    chk("TLS proxy dashboard/info", r.get("code") == 0, r)
    cl = (call("/api/client/list", {"page": 1, "pageSize": 50}, tok).get("result") or {}).get("items") or []
    on = [x for x in cl if x.get("IsConnect")]
    if a.online:
        chk("TLS proxy client/list online", bool(on), cl[:1])
    elif on:
        chk("TLS proxy client/list online", True, None)
    cid = on[0]["Id"] if on else 0
    if cid:
        host = BASE.split("//", 1)[1].split(":", 1)[0]
        port = int(BASE.rsplit(":", 1)[1])
        shown = False
        for _ in range(5):
            try:
                raw = socket.create_connection((host, port), timeout=6)
                s = ctx.wrap_socket(raw, server_hostname=host)
                key = base64.b64encode(os.urandom(16)).decode()
                s.sendall(("GET /api/terminal/ws?id=%d&token=%s HTTP/1.1\r\nHost: %s\r\n"
                           "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\n"
                           "Sec-WebSocket-Version: 13\r\nSec-WebSocket-Protocol: chat\r\ntoken: %s\r\n\r\n"
                           % (cid, tok, host, key, tok)).encode())
                buf = b""
                while b"\r\n\r\n" not in buf:
                    d = s.recv(4096)
                    if not d: break
                    buf += d
                head, _, rest = buf.partition(b"\r\n\r\n")
                if b" 101 " not in head:
                    s.close(); continue
                msg = b"echo compose-tls-ok\n"
                mask = os.urandom(4)
                s.sendall(bytes([0x81, 0x80 | len(msg)]) + mask + bytes(c ^ mask[i % 4] for i, c in enumerate(msg)))
                got = rest
                s.settimeout(2.5)
                t0 = time.time()
                while time.time() - t0 < 4 and b"compose-tls-ok" not in got:
                    try:
                        d = s.recv(4096)
                    except Exception:  # noqa: BLE001
                        break
                    if not d: break
                    got += d
                s.close()
                if b"compose-tls-ok" in got:
                    shown = True; break
            except Exception:  # noqa: BLE001
                pass
            time.sleep(0.8)
        chk("TLS proxy WebSocket terminal 回显", shown)

if a.redirect:
    class NoRedirect(u.HTTPRedirectHandler):
        def redirect_request(self, *args, **kw): return None
    op = u.build_opener(NoRedirect)
    try:
        op.open(a.redirect + "/api/login", timeout=10)
        chk("HTTP 跳转 HTTPS", False, "no redirect")
    except u.HTTPError as e:
        chk("HTTP 跳转 HTTPS", e.code in (301, 302, 307, 308) and str(e.headers.get("Location", "")).startswith("https://"), (e.code, e.headers.get("Location")))
    except Exception as e:  # noqa: BLE001
        chk("HTTP 跳转 HTTPS", False, repr(e))

print("合计: PASS=%d FAIL=%d" % (ok, fail))
sys.exit(0 if fail == 0 else 1)
