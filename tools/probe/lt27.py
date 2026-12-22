import json, time, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r, timeout=300).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
for port in (9999, 9998, 1):
    t0 = time.time()
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": port, "tp": "tcp", "remark": "t%d" % port}, tok)
    print(port, "%.1fs" % (time.time() - t0), r["message"])
