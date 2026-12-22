import json, subprocess, sys, time, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
def get(path, tok):
    r = u.Request(B + path); r.add_header("token", tok)
    with u.urlopen(r, timeout=300) as x: return x.read()
def restart():
    subprocess.run(["sh", "/w/dev/cmp/run.sh"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    time.sleep(6)
cases = {
    "ws":  {"Mode": "ws", "ListenAddr": "0.0.0.0:9401", "WsConnectAddr": "ws://ws.example.com:9401/ws", "Vkey": "w"*16, "EncryptSalt": "salt"},
    "kcp": {"Mode": "kcp", "ListenAddr": "0.0.0.0:9402", "ConnectAddr": "kcp.example.com:9402", "Vkey": "k"*16, "EncryptSalt": "salt"},
    "dns": {"Mode": "dns", "ListenAddr": "0.0.0.0:9403", "DNSDomain": "d.example.com", "PublicDNS": "8.8.8.8", "Vkey": "d"*16, "EncryptSalt": "salt"},
    "oss": {"Mode": "oss", "OssUrl": "https://oss.example.com", "Vkey": "o"*16, "EncryptSalt": "salt"},
}
for name in sys.argv[1:]:
    restart()
    tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
    print(name, post("/api/listener/add", cases[name], tok))
    items = post("/api/listener/list", {"page":1,"pageSize":50}, tok)["result"]["items"]
    lid = [i["Id"] for i in items if i["Mode"] == name][0]
    for kind, arch in (("stageless", "linux_amd64"), ("stage", "linux_amd64")):
        try:
            open("/tmp/S_%s_%s" % (name, kind), "wb").write(get("/api/download/%s?arch=%s&id=%d" % (kind, arch, lid), tok))
            print("  ", kind, "ok")
        except Exception as e:
            print("  ", kind, "EXC", e)
