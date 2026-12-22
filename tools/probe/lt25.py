import json, subprocess, time, urllib.request as u
B = "http://127.0.0.1:8083"
def post(path, body, tok=None):
    r = u.Request(B + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok: r.add_header("token", tok)
    return json.loads(u.urlopen(r, timeout=120).read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
srv = subprocess.Popen(["python3", "/w/rebuild/srv.py", "9600", "silent"], stdout=subprocess.PIPE, text=True)
time.sleep(1)
t0 = time.time()
print("add", post("/api/client/add", {"ip": "127.0.0.1", "port": 9600, "tp": "tcp", "remark": "proto"}, tok), "%.1fs" % (time.time() - t0))
try:
    out, _ = srv.communicate(timeout=45)
except subprocess.TimeoutExpired:
    srv.kill(); out = "killed"
print(out)
