import json, sqlite3, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
cases = [
    ("ws-ok",     {"Mode": "ws", "ListenAddr": "0.0.0.0:9302", "WsConnectAddr": "ws://2.2.2.2:9302/ws", "Vkey": "b"*16, "EncryptSalt": "s1"}),
    ("ws-wss",    {"Mode": "ws", "ListenAddr": "0.0.0.0:9303", "WsConnectAddr": "wss://2.2.2.2:9303/ws", "Vkey": "b"*16}),
    ("ws-nopath", {"Mode": "ws", "ListenAddr": "0.0.0.0:9304", "WsConnectAddr": "ws://2.2.2.2:9304", "Vkey": "b"*16}),
    ("ws-bad",    {"Mode": "ws", "ListenAddr": "0.0.0.0:9305", "WsConnectAddr": "http://2.2.2.2:9305/ws", "Vkey": "b"*16}),
    ("ws-empty",  {"Mode": "ws", "ListenAddr": "0.0.0.0:9306", "Vkey": "b"*16}),
    ("kcp",       {"Mode": "kcp", "ListenAddr": "0.0.0.0:9307", "ConnectAddr": "3.3.3.3:9307", "Vkey": "c"*16}),
    ("dns",       {"Mode": "dns", "ListenAddr": "0.0.0.0:5353", "DNSDomain": "d.example.com", "PublicDNS": "8.8.8.8", "Vkey": "d"*16}),
    ("oss",       {"Mode": "oss", "OssUrl": "https://oss.example.com", "Vkey": "e"*16}),
]
for name, c in cases:
    try:
        print("%-10s %s" % (name, post("/api/listener/add", c, tok)))
    except Exception as e:
        print("%-10s EXC %s" % (name, e))
c = sqlite3.connect("/w/dev/cmp/db/data.db")
c.execute("PRAGMA wal_checkpoint(PASSIVE)")
for row in c.execute("select Id,Mode,ListenAddr,ConnectAddr,Vkey,EncryptSalt,DNSDomain,PublicDNS,MaxDNSsize,OssUrl,Status from listeners order by Id"):
    print(row)
