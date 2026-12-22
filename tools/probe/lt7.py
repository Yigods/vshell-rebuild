import json, subprocess, time, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r, timeout=5).read())
def get(path, tok):
    r = u.Request(B + path); r.add_header("token", tok)
    with u.urlopen(r, timeout=20) as x: return x.read()
subprocess.run(["sh", "/w/dev/cmp/run.sh"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
time.sleep(6)
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
print(post("/api/listener/add", {"Mode": "oss", "OssUrl": "https://oss.example.com",
                                 "Vkey": "o"*16, "EncryptSalt": "salt", "Remark": "ossprobe"}, tok))
items = post("/api/listener/list", {"page": 1, "pageSize": 50}, tok)["result"]["items"]
lid = [i["Id"] for i in items if i["Mode"] == "oss"][0]
for arch in ("linux_amd64",):
    try:
        open("/tmp/S_oss_stageless", "wb").write(get("/api/download/stageless?arch=%s&id=%d" % (arch, lid), tok))
        print("download ok")
    except Exception as e:
        print("download EXC", e)
