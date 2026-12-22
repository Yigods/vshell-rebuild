import json, urllib.request as u
def post(base, path, body, tok=None):
    r = u.Request(base + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
def t(base): return post(base, "/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
for name, base in (("orig", "http://127.0.0.1:8083"), ("new", "http://127.0.0.1:18084")):
    tok = t(base)
    before = len(post(base, "/api/client/list", {"page":1,"pageSize":99}, tok)["result"]["items"])
    for i in range(3):
        post(base, "/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "tcp", "remark": "dup%d" % i}, tok)
    items = post(base, "/api/client/list", {"page":1,"pageSize":99}, tok)["result"]["items"]
    print(name, "before", before, "after", len(items),
          [(i["Remark"], i["Tp"]) for i in items if i["ProcessName"] == ""][:6])
