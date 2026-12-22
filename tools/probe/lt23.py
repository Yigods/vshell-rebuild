import json, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
def cnt(): return len(post("/api/client/list", {"page":1,"pageSize":99}, tok)["result"]["items"])
def rows():
    return [ {k:i[k] for k in ("Id","Addr","Tp","Remark","VerifyKey")} for i in post("/api/client/list", {"page":1,"pageSize":99}, tok)["result"]["items"] ]
print("cnt0", cnt())
print("add dead fresh", post("/api/client/add", {"ip": "10.1.1.1", "port": 1, "tp": "tcp", "remark": "dead1"}, tok))
print("cnt1", cnt())
print("add dead fresh again", post("/api/client/add", {"ip": "10.1.1.1", "port": 1, "tp": "tcp", "remark": "dead2"}, tok))
print("cnt2", cnt(), [r for r in rows() if r["Addr"]=="10.1.1.1:1"])
print("add ok", post("/api/client/add", {"ip": "127.0.0.1", "port": 8083, "tp": "tcp", "remark": "live"}, tok))
print("cnt3", cnt(), [r for r in rows() if r["Addr"]=="127.0.0.1:8083"])
