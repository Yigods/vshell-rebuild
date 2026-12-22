import json, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
for mode, port in (("doh", 9510), ("dot", 9511)):
    print(mode, post("/api/listener/add", {"Mode": mode, "ListenAddr": "0.0.0.0:%d" % port,
                                           "DNSDomain": "a.b", "PublicDNS": "https://x/dns-query", "Vkey": "v"}, tok))
