import json, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
post("/api/listener/add", {"Mode":"tcp","ListenAddr":"0.0.0.0:9530","ConnectAddr":"1.1.1.1:9530","Vkey":"v","Remark":"editprobe"}, tok)
items = post("/api/listener/list", {"page":1,"pageSize":99}, tok)["result"]["items"]
lid = max(i["Id"] for i in items)
print("edit to busy 9500 (running)", post("/api/listener/edit", {"Id": lid, "Mode":"tcp","ListenAddr":"0.0.0.0:9500","ConnectAddr":"1.1.1.1:9500","Vkey":"v"}, tok))
row = lambda: [ {k:v for k,v in i.items() if k in ("ListenAddr","Status")} for i in post("/api/listener/list", {"page":1,"pageSize":99}, tok)["result"]["items"] if i["Id"]==lid ]
print("row", row())
print("edit to free 9530 again", post("/api/listener/edit", {"Id": lid, "Mode":"tcp","ListenAddr":"0.0.0.0:9531","ConnectAddr":"1.1.1.1:9531","Vkey":"v"}, tok))
print("row", row())
