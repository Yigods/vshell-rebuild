import json, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
items = post("/api/listener/list", {"page":1,"pageSize":99}, tok)["result"]["items"]
lid = max(i["Id"] for i in items)
print(post("/api/listener/edit", {"Id": lid, "Mode":"tcp"}, tok))
print([ {k:i[k] for k in ("MaxDNSsize","Status","Mode","ListenAddr")} for i in post("/api/listener/list", {"page":1,"pageSize":99}, tok)["result"]["items"] if i["Id"]==lid ])
