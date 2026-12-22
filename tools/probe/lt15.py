import json, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
def add(**kw):
    return post("/api/listener/add", kw, tok)
print("tcp1", add(Mode="tcp", ListenAddr="0.0.0.0:9500", ConnectAddr="1.1.1.1:9500", Vkey="v"))
print("tcp2", add(Mode="tcp", ListenAddr="0.0.0.0:9500", ConnectAddr="1.1.1.1:9500", Vkey="v"))
print("kcp1", add(Mode="kcp", ListenAddr="0.0.0.0:9501", ConnectAddr="1.1.1.1:9501", Vkey="v"))
print("kcp2", add(Mode="kcp", ListenAddr="0.0.0.0:9501", ConnectAddr="1.1.1.1:9501", Vkey="v"))
print("dns1", add(Mode="dns", ListenAddr="0.0.0.0:9502", DNSDomain="a.b", PublicDNS="8.8.8.8", Vkey="v"))
print("dns2", add(Mode="dns", ListenAddr="0.0.0.0:9502", DNSDomain="a.b", PublicDNS="8.8.8.8", Vkey="v"))
print("ws1", add(Mode="ws", ListenAddr="0.0.0.0:9503", WsConnectAddr="ws://x:9503/ws", Vkey="v"))
print("ws2", add(Mode="ws", ListenAddr="0.0.0.0:9503", WsConnectAddr="ws://x:9503/ws", Vkey="v"))
items = post("/api/listener/list", {"page":1,"pageSize":99}, tok)["result"]["items"]
ids = {i["Remark"] or i["Id"]: i["Id"] for i in items}
print("rows", [(i["Id"], i["Mode"], i["ListenAddr"], i["Status"]) for i in items if i["ListenAddr"].startswith("0.0.0.0:95")])
# start/stop 已存在的监听
lid = [i["Id"] for i in items if i["Mode"]=="tcp"][0]
print("stop tcp", post("/api/listener/stop", {"id": lid}, tok))
print("stop again", post("/api/listener/stop", {"id": lid}, tok))
print("start tcp", post("/api/listener/start", {"id": lid}, tok))
print("start again", post("/api/listener/start", {"id": lid}, tok))
print("start bad id", post("/api/listener/start", {"id": 99999}, tok))
print("del missing", post("/api/listener/del", {"id": 99999}, tok))
print("del empty", post("/api/listener/del", {}, tok))
