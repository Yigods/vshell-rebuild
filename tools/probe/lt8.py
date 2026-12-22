import json, urllib.request as u
def post(base, path, body, tok=None):
    r = u.Request(base + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
def t(base): return post(base, "/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
for path in ("/api/client/list", "/api/listener/list"):
    for name, base in (("orig", "http://127.0.0.1:8083"), ("new", "http://127.0.0.1:18084")):
        tok = t(base)
        items = post(base, path, {"page": 1, "pageSize": 50}, tok)["result"]["items"]
        if "client" in path:
            for i in items:
                print(name, i["Id"], i.get("HostName"), i.get("OsName"), i.get("IsConnect"), i.get("NowConn"), i.get("PingCheckTime"), i.get("ProcessName"))
        else:
            for i in items:
                print(name, i["Id"], i["Mode"], repr(i["ListenAddr"]), repr(i["ConnectAddr"]), repr(i["DNSDomain"]), repr(i["PublicDNS"]), i["Status"])
    print("---")
