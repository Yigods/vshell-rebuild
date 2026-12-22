import json, urllib.request as u
def post(base, path, body, tok=None):
    r = u.Request(base + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
def t(base): return post(base, "/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
for name, base in (("orig", "http://127.0.0.1:8083"), ("new", "http://127.0.0.1:18084")):
    tok = t(base)
    r = post(base, "/api/listener/list", {"page": 1, "pageSize": 50}, tok)["result"]["items"]
    for i in r: print(name, i["Id"], i["Mode"], "listen=", i["ListenAddr"], "conn=", i["ConnectAddr"], "vkey=", i["Vkey"])
