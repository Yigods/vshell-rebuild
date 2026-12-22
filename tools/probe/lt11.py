import json, urllib.request as u
def post(base, path, body, tok=None):
    r = u.Request(base + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
def t(base): return post(base, "/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
def norm(base):
    tok = t(base)
    items = post(base, "/api/client/list", {"page": 1, "pageSize": 50}, tok)["result"]["items"]
    out = []
    for it in items:
        it = dict(it); it.pop("Id", None)
        out.append(json.dumps(it, sort_keys=True, ensure_ascii=False))
    return sorted(out)
a, b = norm("http://127.0.0.1:8083"), norm("http://127.0.0.1:18084")
print("相等:", a == b, len(a), len(b))
for x, y in zip(a, b):
    if x != y:
        dx, dy = json.loads(x), json.loads(y)
        print({k: (dx.get(k), dy.get(k)) for k in set(dx) | set(dy) if dx.get(k) != dy.get(k)})
        break
