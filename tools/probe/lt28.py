import json, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r, timeout=60).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
items = post("/api/listener/list", {"page":1,"pageSize":99}, tok)["result"]["items"]
print("before ids", sorted(i["Id"] for i in items))
print("busy 9111", post("/api/listener/add", {"Mode":"tcp","ListenAddr":"0.0.0.0:9111","ConnectAddr":"1.1.1.1:9111","Vkey":"v","Remark":"busy"}, tok))
print("free 9800", post("/api/listener/add", {"Mode":"tcp","ListenAddr":"0.0.0.0:9800","ConnectAddr":"1.1.1.1:9800","Vkey":"v","Remark":"free"}, tok))
items = post("/api/listener/list", {"page":1,"pageSize":99}, tok)["result"]["items"]
print("after ids", sorted(i["Id"] for i in items))
