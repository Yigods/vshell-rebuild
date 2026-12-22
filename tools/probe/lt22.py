import json, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
print("edit 99999 ws bad", post("/api/listener/edit", {"Id": 99999, "Mode": "ws", "WsConnectAddr": "http://x"}, tok))
print("edit 99999 ws good", post("/api/listener/edit", {"Id": 99999, "Mode": "ws", "WsConnectAddr": "ws://x:1/ws"}, tok))
print("add ws bad, no listen addr", post("/api/listener/add", {"Mode": "ws", "WsConnectAddr": "ws://x:1/ws"}, tok))
print("add oss no url", post("/api/listener/add", {"Mode": "oss"}, tok))
