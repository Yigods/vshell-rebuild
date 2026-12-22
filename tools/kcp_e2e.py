#!/usr/bin/env python3
"""kcp_e2e.py —— kcp 传输层的真客户端端到端回归。

用法（容器内，重建版已经在 18084 跑着）:
    python3 tools/kcp_e2e.py             # 默认打 http://127.0.0.1:18084
    python3 tools/kcp_e2e.py -v

做的事：把 4.9.3 官方/重建版的 linux_arm64 客户端载荷从 /api/download/stageless 拉下来跑起来，
让它用 kcp 连回来（listener Mode=kcp），然后走一遍 /api/file/* + /api/terminal/shell，
并验证 >4085 字节的多片响应（ls 大目录）和大文件 cat（几万~几十万字节）——
这两条正是「kcp-go v5.7.12 maxPacketSize=1472」截断 bug 的表现面（见 README 第 80 轮）。

前提：必须在 aarch64 容器里跑（载荷是 linux_arm64 的），且客户端进程与 rebuild 同机。
"""
import json
import os
import random
import subprocess
import sys
import time
import urllib.request as u

BASE = os.environ.get("VS_BASE", "http://127.0.0.1:18084")
USER, PASS = os.environ.get("VS_USER", "admin"), os.environ.get("VS_PASS", "qwe123qwe")
VERBOSE = "-v" in sys.argv
TOK = ""
ok = fail = 0


def call(path, body, timeout=30):
    data = None if body is None else json.dumps(body).encode()
    req = u.Request(BASE + path, data=data, method="POST" if body is not None else "GET")
    req.add_header("Content-Type", "application/json")
    if TOK:
        req.add_header("Token", TOK)
    t = time.time()
    try:
        with u.urlopen(req, timeout=timeout) as r:
            raw = r.read()
    except Exception as e:
        return {"raw": str(e)}, (time.time() - t) * 1000
    try:
        return json.loads(raw), (time.time() - t) * 1000
    except Exception:
        return {"raw": raw[:200].decode("utf-8", "replace")}, (time.time() - t) * 1000


def post(path, body, timeout=30):
    d, ms = call(path, body, timeout)
    return d


def check(name, cond, detail=""):
    global ok, fail
    if cond:
        ok += 1
        if VERBOSE:
            print("  PASS", name, detail)
    else:
        fail += 1
        print("  FAIL", name, detail)


def main():
    global TOK
    d, _ = call("/api/login", {"username": USER, "password": PASS})
    TOK = (d.get("result") or {}).get("token", "")
    if not TOK:
        print("login failed:", d)
        return 2
    salt = "kcp" + os.urandom(3).hex()
    vkey = "kcpvkey" + os.urandom(3).hex()
    port = random.randint(25000, 26999)
    r = post("/api/listener/add", {
        "Remark": "kcpe2e", "ListenAddr": "0.0.0.0:%d" % port,
        "ConnectAddr": "127.0.0.1:%d" % port, "Mode": "kcp", "Vkey": vkey,
        "EncryptSalt": salt, "PingInterval": 30, "DisconnectTimeout": 60})
    check("listener/add", r.get("code") == 0, str(r)[:120])
    items = (post("/api/listener/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
    lids = [x["Id"] for x in items if x.get("Remark") == "kcpe2e"]
    if not lids:
        print("listener not found")
        return 1
    lid = max(lids)
    for op in ("stop", "start"):
        post("/api/listener/" + op, {"id": lid})
        time.sleep(0.3)
    req = u.Request(BASE + "/api/download/stageless?id=%d&arch=linux_arm64" % lid)
    req.add_header("Token", TOK)
    with u.urlopen(req, timeout=60) as r2:
        payload = r2.read()
    pl = "/tmp/vs_kcpe2e_%d.bin" % os.getpid()
    open(pl, "wb").write(payload)
    os.chmod(pl, 0o755)
    subprocess.Popen([pl], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    cid = 0
    t0 = time.time()
    while time.time() - t0 < 30:
        items = (post("/api/client/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
        new = [i for i in items if i.get("Tp") == "kcp" and i.get("IsConnect")]
        if new:
            cid = max(i["Id"] for i in new)
            break
        time.sleep(0.5)
    check("client online (kcp)", cid > 0, "cid=%s" % cid)
    try:
        if cid:
            # 等第一条请求能过（chan 建起来要一两百毫秒）
            ready = False
            for _ in range(30):
                d, _ = call("/api/file/ls", {"id": cid, "path": "/"}, 6)
                if d.get("code") == 0:
                    ready = True
                    break
                time.sleep(0.5)
            check("ls /", ready)
            items2 = (post("/api/client/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
            row = next((i for i in items2 if i["Id"] == cid), {})
            check("kcp client Addr", row.get("Addr") == "127.0.0.1", "Addr=%r" % row.get("Addr"))
            r = post("/api/file/touch", {"id": cid, "path": "/tmp", "target": "kcpe2e.txt"})
            check("touch", r.get("code") == 0, str(r)[:100])
            r = post("/api/file/edit", {"id": cid, "path": "/tmp", "target": "kcpe2e.txt", "content": "hello kcp"})
            check("edit", r.get("code") == 0, str(r)[:100])
            r = post("/api/file/cat", {"id": cid, "path": "/tmp", "target": "kcpe2e.txt"})
            check("cat", r.get("code") == 0 and (r.get("result") or {}).get("content") == "hello kcp", str(r)[:120])
            subprocess.run("rm -rf /tmp/kcpe2edir", shell=True)
            r = post("/api/file/mkdir", {"id": cid, "path": "/tmp", "target": "kcpe2edir"})
            check("mkdir", r.get("code") == 0, str(r)[:100])
            r = post("/api/file/rm", {"id": cid, "path": "/tmp", "target": "kcpe2e.txt"})
            check("rm", r.get("code") == 0, str(r)[:100])
            r = post("/api/terminal/shell", {"id": cid, "command": "whoami"})
            check("terminal/shell", r.get("code") == 0, str(r)[:100])
            # 多片响应（>4085 字节）：ls 一个有很多文件的目录
            os.makedirs("/tmp/kcpe2e_many", exist_ok=True)
            for i in range(200):
                open("/tmp/kcpe2e_many/f%04d.txt" % i, "w").write("x")
            r = post("/api/file/ls", {"id": cid, "path": "/tmp/kcpe2e_many"}, 60)
            n = len((r.get("result") or {}).get("items") or [])
            check("ls 大目录（多片响应）", r.get("code") == 0 and n == 200, "items=%s" % n)
            # 大文件 cat（>1448 字节的单个分片 → 触发 kcp maxPacketSize 截断 bug 的场景）
            big = os.urandom(120 * 1024)
            open("/tmp/kcpe2e_big.bin", "wb").write(big)
            txt = "\n".join("line %05d" % i for i in range(4000))
            open("/tmp/kcpe2e_big.txt", "w").write(txt)
            r = post("/api/file/cat", {"id": cid, "path": "/tmp", "target": "kcpe2e_big.txt"}, 120)
            got = (r.get("result") or {}).get("content") or ""
            check("cat 大文本 (~48KB)", r.get("code") == 0 and len(got) == len(txt), "len=%d/%d" % (len(got), len(txt)))
            r = post("/api/file/cat", {"id": cid, "path": "/tmp", "target": "kcpe2e_big.bin"}, 120)
            check("cat 大二进制 (~120KB)", r.get("code") == 0, str(r)[:80])
    finally:
        subprocess.run("pkill -f ^%s" % pl, shell=True)
        subprocess.run("rm -rf /tmp/kcpe2e_many /tmp/kcpe2e.txt /tmp/kcpe2edir /tmp/kcpe2e_big.bin /tmp/kcpe2e_big.txt %s" % pl, shell=True)
    print("合计: PASS=%d FAIL=%d" % (ok, fail))
    return 0 if fail == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
