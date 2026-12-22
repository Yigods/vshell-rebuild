import json, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
items = post("/api/listener/list", {"page":1,"pageSize":99}, tok)["result"]["items"]
# 找一个已停的 tcp 监听，改成已占用端口后再 start
lid = [i["Id"] for i in items if i["Mode"] == "tcp" and not i["Status"]][0]
print("edit to busy port", post("/api/listener/edit", {"Id": lid, "Mode": "tcp", "ListenAddr": "0.0.0.0:9500", "ConnectAddr": "1.1.1.1:9500"}, tok))
print("start busy", post("/api/listener/start", {"id": lid}, tok))
print("stop it", post("/api/listener/stop", {"id": lid}, tok))
print("edit bad mode?", post("/api/listener/edit", {"Id": lid, "Mode": "what"}, tok))
print("list row", [ (i["Mode"], i["ListenAddr"], i["Status"]) for i in post("/api/listener/list", {"page":1,"pageSize":99}, tok)["result"]["items"] if i["Id"]==lid])
