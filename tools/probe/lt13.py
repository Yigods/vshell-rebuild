import json, urllib.request as u
def post(base, path, body, tok=None):
    r = u.Request(base + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
def t(base): return post(base, "/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
base = "http://127.0.0.1:8083"; tok = t(base)
for i in range(3):
    post(base, "/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "tcp", "remark": "key%d" % i}, tok)
items = post(base, "/api/client/list", {"page": 1, "pageSize": 50}, tok)["result"]["items"]
print([i["VerifyKey"] for i in items][-3:])
# 同参数重复添加是否会产生新行？
print("count", len(items))
for i in range(3):
    post(base, "/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "tcp", "remark": "dup"}, tok)
items = post(base, "/api/client/list", {"page": 1, "pageSize": 50}, tok)["result"]["items"]
print("count after dup", len(items), [i["Remark"] for i in items][-4:], [i["VerifyKey"] for i in items][-4:])
