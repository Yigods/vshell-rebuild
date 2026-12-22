import json, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
print("add", post("/api/listener/add", {"Mode":"tcp","ListenAddr":"0.0.0.0:9520","ConnectAddr":"1.1.1.1:9520","Vkey":"vvvv","EncryptSalt":"ssss","DisconnectTimeout":44,"PingInterval":11,"Remark":"orig"}, tok))
items = post("/api/listener/list", {"page":1,"pageSize":99}, tok)["result"]["items"]
lid = max(i["Id"] for i in items)
row = lambda: [ {k:v for k,v in i.items() if k in ("Mode","ListenAddr","ConnectAddr","Vkey","EncryptSalt","DisconnectTimeout","PingInterval","Remark","Status")} for i in post("/api/listener/list", {"page":1,"pageSize":99}, tok)["result"]["items"] if i["Id"]==lid ]
print("before", row())
print("edit remark only", post("/api/listener/edit", {"Id": lid, "Remark": "newremark"}, tok))
print("after", row())
print("edit timeout only", post("/api/listener/edit", {"Id": lid, "DisconnectTimeout": 55}, tok))
print("after2", row())
