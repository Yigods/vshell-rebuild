import json, socket, threading, time, urllib.request as u
B = "http://127.0.0.1:8083"
def post(p, b=None, t=None):
    r = u.Request(B + p, data=json.dumps(b or {}).encode(), headers={"Content-Type": "application/json"})
    if t: r.add_header("token", t)
    return json.loads(u.urlopen(r, timeout=120).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
s = socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("127.0.0.1", 0)); s.listen(4)
port = s.getsockname()[1]
def serve():
    for _ in range(3):
        try:
            c, _ = s.accept(); c.sendall(b"\x01"); time.sleep(1); c.close()
        except OSError:
            return
threading.Thread(target=serve, daemon=True).start()
print("client/add", post("/api/client/add", {"ip": "127.0.0.1", "port": port, "tp": "tcp", "remark": "tprobe"}, tok))
items = post("/api/client/list", {"page": 1, "pageSize": 99}, tok)["result"]["items"]
row = [i for i in items if i["Remark"] == "tprobe"][0]
print("client row", {k: row[k] for k in ("Id", "IsConnect", "Status")})
for cid in (row["Id"], 999999):
    print("tunnel/add cid=%s" % cid, post("/api/tunnel/add", {"ClientId": cid, "Mode": "socks5", "Port": 18901, "Remark": "tprobe"}, tok))
print("tunnel/list", json.dumps(post("/api/tunnel/list", {"page": 1, "pageSize": 5}, tok)["result"], ensure_ascii=False)[:300])
