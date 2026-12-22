import json, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
def get(path, tok):
    r = u.Request(B + path); r.add_header("token", tok)
    with u.urlopen(r, timeout=300) as x: return x.read()
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
for name, lid, arch in (("ws",47,"linux_amd64"),("kcp",52,"linux_amd64"),("dns",53,"linux_amd64"),("oss",54,"linux_amd64"),("ws2",48,"linux_amd64")):
    open("/tmp/S_"+name, "wb").write(get("/api/download/stageless?arch=%s&id=%d" % (arch, lid), tok))
    print(name, "ok")
