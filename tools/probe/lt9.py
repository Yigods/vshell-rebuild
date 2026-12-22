import json, urllib.request as u
def post(base, path, body, tok=None):
    r = u.Request(base + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
def t(base): return post(base, "/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
def items(path):
    out = {}
    for name, base in (("orig", "http://127.0.0.1:8083"), ("new", "http://127.0.0.1:18084")):
        tok = t(base)
        r = post(base, path, {"page": 1, "pageSize": 50}, tok)["result"]
        out[name] = r["items"]
        if name == "orig": print("total:", r.get("total"), "count:", len(r["items"]))
    return out
for path in ("/api/client/list", "/api/listener/list"):
    d = items(path)
    a = {json.dumps({k: v for k, v in i.items()}, sort_keys=True) for i in d["orig"]}
    b = {json.dumps({k: v for k, v in i.items()}, sort_keys=True) for i in d["new"]}
    print(path, "only-orig:", len(a - b), "only-new:", len(b - a))
    for x in list(a - b)[:2]:
        print("  O", x[:300])
    for x in list(b - a)[:2]:
        print("  N", x[:300])
    # 忽略 Id 再比
    a2 = {json.dumps({k: v for k, v in i.items() if k != "Id"}, sort_keys=True) for i in d["orig"]}
    b2 = {json.dumps({k: v for k, v in i.items() if k != "Id"}, sort_keys=True) for i in d["new"]}
    print("  ignore-Id only-orig:", len(a2 - b2), "only-new:", len(b2 - a2))
    for x in list(a2 - b2)[:2]:
        print("   O2", x[:300])
    for x in list(b2 - a2)[:2]:
        print("   N2", x[:300])
