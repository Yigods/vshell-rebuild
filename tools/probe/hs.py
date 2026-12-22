"""抓 client/add 拨号后服务端发来的字节（握手帧样本）。"""
import json, socket, sys, threading, time, urllib.request as u
B = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:8083"
def post(p, b=None, t=None):
    r = u.Request(B + p, data=json.dumps(b or {}).encode(), headers={"Content-Type": "application/json"})
    if t: r.add_header("token", t)
    with u.urlopen(r, timeout=90) as x:
        return json.loads(x.read())
tok = post("/api/login", {"username": "admin", "password": "qwe123qwe"})["result"]["token"]
srv = socket.socket(); srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1", 0)); srv.listen(4)
port = srv.getsockname()[1]
got = []
def serve():
    c, _ = srv.accept()
    c.settimeout(3)
    t0 = time.time()
    try:
        while time.time() - t0 < 3:
            b = c.recv(65536)
            if not b:
                break
            got.append(b)
    except socket.timeout:
        pass
    c.close()
th = threading.Thread(target=serve, daemon=True); th.start()
def add():
    try:
        print("add:", post("/api/client/add", {"ip": "127.0.0.1", "port": port, "tp": "tcp", "remark": "hs"}, tok))
    except Exception as e:
        print("add err:", e)
at = threading.Thread(target=add, daemon=True); at.start()
th.join(10)
data = b"".join(got)
print("len", len(data))
print("hex", data.hex())
print("segments", [len(g) for g in got])
