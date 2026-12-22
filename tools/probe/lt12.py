import json, urllib.request as u
def post(base, path, body, tok=None):
    r = u.Request(base + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
def t(base): return post(base, "/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
for name, base in (("orig", "http://127.0.0.1:8083"), ("new", "http://127.0.0.1:18084")):
    tok = t(base)
    print(name, post(base, "/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "tcp", "remark": "cmpX"}, tok))
    items = post(base, "/api/client/list", {"page": 1, "pageSize": 50}, tok)["result"]["items"]
    newest = max(items, key=lambda i: i["Id"])
    print(name, json.dumps(newest, ensure_ascii=False, sort_keys=True))
