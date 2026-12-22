import json, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
cases = [
    {"Mode": "ws", "ListenAddr": "0.0.0.0:9301", "ConnectAddr": "ws://1.1.1.1:9301/ws", "Remark": "wsA", "Vkey": "a"*16},
    {"Mode": "ws", "ListenAddr": "0.0.0.0:9302", "WsConnectAddr": "ws://2.2.2.2:9302/ws", "Remark": "wsB", "Vkey": "b"*16},
    {"Mode": "kcp", "ListenAddr": "0.0.0.0:9303", "ConnectAddr": "3.3.3.3:9303", "Remark": "kcpA", "Vkey": "c"*16},
    {"Mode": "dns", "ListenAddr": "0.0.0.0:53", "DNSDomain": "d.example.com", "PublicDNS": "8.8.8.8", "Remark": "dnsA", "Vkey": "d"*16},
    {"Mode": "oss", "OssUrl": "https://oss.example.com", "Remark": "ossA", "Vkey": "e"*16},
]
for c in cases:
    print(c.get("Remark"), post("/api/listener/add", c, tok))
items = post("/api/listener/list", {"page":1,"pageSize":50}, tok)["result"]["items"]
for i in items:
    if i["Remark"] in ("wsA","wsB","kcpA","dnsA","ossA"):
        print({k: v for k, v in i.items() if k in ("Id","Mode","ListenAddr","ConnectAddr","DNSDomain","PublicDNS","OssUrl","Vkey","Status")})
