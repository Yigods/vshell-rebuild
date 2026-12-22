"""探测官方路由：POST 带 token，404 会返回一坨 beego HTML（2001B），
真实路由返回 JSON（或二进制）。"""
import json, sys, urllib.error, urllib.request as u
B = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:8083"
def post(p, b=None, t=None):
    r = u.Request(B + p, data=json.dumps(b or {}).encode(), headers={"Content-Type": "application/json"})
    if t: r.add_header("token", t)
    try:
        with u.urlopen(r, timeout=60) as x:
            return x.status, x.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()
tok = json.loads(post("/api/login", {"username": "admin", "password": "qwe123qwe"})[1])["result"]["token"]
cands = sys.argv[2:] or ["/dashboard/index", "/dashboard/info", "/getUserInfo", "/logout", "/user/info",
                         "/client/info", "/client/getenv", "/client/getnetstat", "/client/getprocess",
                         "/client/getscreenshot", "/client/shell", "/screenshot/get", "/screenshot/list",
                         "/screen/go", "/login/proc", "/file/getdownloadper", "/file/downloadtooss",
                         "/file/downloadtoserver", "/file/modifytime", "/file/rmlist", "/install/remove",
                         "/terminal/ws", "/screen/ws", "/tunnel/dellist", "/listener/dellist", "/about/info"]
for p in cands:
    st, body = post("/api" + p, {}, tok)
    html = body.startswith(b"<!DOCTYPE html>")
    print("%-28s %s %-9s %s" % (p, st, "HTML(404)" if html else "JSON", b"" if html else body[:100]))
