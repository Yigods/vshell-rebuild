import json, time, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r, timeout=120).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
for port, label in ((8083, "web server"), (9500, "own listener")):
    t0 = time.time()
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": port, "tp": "tcp", "remark": "t%d" % port}, tok)
    print(label, "%.1fs" % (time.time() - t0), r)
items = post("/api/client/list", {"page":1,"pageSize":99}, tok)["result"]["items"]
print("count", len(items), [(i["Addr"], i["Remark"]) for i in items][-3:])
