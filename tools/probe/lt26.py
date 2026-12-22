import json, time, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r, timeout=120).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
print("add listener", post("/api/listener/add", {"Mode":"tcp","ListenAddr":"0.0.0.0:9700","ConnectAddr":"127.0.0.1:9700","Vkey":"vvvvvvvvvvvvvvvv","EncryptSalt":"salt","Remark":"probe27"}, tok))
time.sleep(1)
t0 = time.time()
print("add client", post("/api/client/add", {"ip": "127.0.0.1", "port": 9700, "tp": "tcp", "remark": "viareal"}, tok), "%.1fs" % (time.time() - t0))
items = post("/api/client/list", {"page":1,"pageSize":99}, tok)["result"]["items"]
print("count", len(items), [ (i["Id"], i["Addr"], i["Remark"], i["IsConnect"]) for i in items ][-3:])
