"""抓官方各接口的原始 JSON，按出现顺序列出键，用来判定"结构体顺序"还是"字典序"。"""
import json, sys, urllib.request as u
B = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:8083"

def post(p, b=None, t=None):
    r = u.Request(B + p, data=json.dumps(b or {}).encode(), headers={"Content-Type": "application/json"})
    if t: r.add_header("token", t)
    with u.urlopen(r, timeout=60) as x:
        return x.read()

tok = json.loads(post("/api/login", {"username": "admin", "password": "qwe123qwe"}))["result"]["token"]

def keys(js):
    return list(js.keys()) if isinstance(js, dict) else type(js).__name__

for path, body in (("/api/client/list", {"page": 1, "pageSize": 2}),
                   ("/api/listener/list", {"page": 1, "pageSize": 2}),
                   ("/api/tunnel/list", {"page": 1, "pageSize": 2}),
                   ("/api/runner/list", {}),
                   ("/api/dashboard/info", {}),
                   ("/api/setting/get", {}),
                   ("/api/getUserInfo", {}),
                   ("/api/login", {"username": "admin", "password": "qwe123qwe"})):
    raw = post(path, body, tok)
    obj = json.loads(raw, object_pairs_hook=lambda p: dict(p))
    res = obj.get("result")
    print("==", path)
    print("  信封:", keys(obj))
    if isinstance(res, dict):
        print("  result:", keys(res))
        it = res.get("items") if isinstance(res.get("items"), list) else None
        if it:
            print("  item[0]:", keys(it[0]))
            if isinstance(it[0].get("Flow"), dict):
                print("  Flow:", keys(it[0]["Flow"]))
            if isinstance(it[0].get("Rate"), dict):
                print("  Rate:", keys(it[0]["Rate"]))
    elif isinstance(res, list) and res:
        print("  item[0]:", keys(res[0]))
