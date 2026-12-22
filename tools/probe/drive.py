"""驱动原程序的一组远程接口（客户端必须在线）。"""
import json, sys, urllib.request as u
B = "http://127.0.0.1:8083"
def post(p, b=None, t=None):
    r = u.Request(B + p, data=json.dumps(b or {}).encode(), headers={"Content-Type": "application/json"})
    if t: r.add_header("token", t)
    try:
        with u.urlopen(r, timeout=20) as x:
            return x.read()
    except Exception as e:
        return b"ERR " + str(e).encode()
tok = json.loads(post("/api/login", {"username": "admin", "password": "qwe123qwe"}))["result"]["token"]
cl = json.loads(u.urlopen(u.Request(B + "/api/client/list", data=b'{"page":1,"pageSize":50}',
                                   headers={"Content-Type": "application/json", "token": tok}), timeout=20).read())
items = cl["result"]["items"]
online = [c for c in items if c["IsConnect"]]
print("online", [(c["Id"], c["ProcessName"]) for c in online])
want = sys.argv[1] if len(sys.argv) > 1 else ""
online = [c for c in online if c["ProcessName"] == want] or online
if not online:
    print("没有在线客户端"); sys.exit(1)
cid = online[0]["Id"]
for p, b in (("/api/file/ls", {"id": cid, "path": "/tmp"}),
             ("/api/file/getdisk", {"id": cid}),
             ("/api/file/cat", {"id": cid, "path": "/etc/hostname"}),
             ("/api/file/mkdir", {"id": cid, "path": "/tmp/vs_x"}),
             ("/api/file/touch", {"id": cid, "path": "/tmp/vs_x/a.txt"}),
             ("/api/file/rm", {"id": cid, "path": "/tmp/vs_x/a.txt"}),
             ("/api/file/rmlist", {"id": cid, "paths": ["/tmp/vs_x"]}),
             ("/api/install/install", {"id": cid})):
    print(p, post(p, b, tok)[:160])
