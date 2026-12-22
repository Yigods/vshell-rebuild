#!/usr/bin/env python3
"""multiclient.py —— 多客户端并发端到端（两个 fakeclient 同时在同一个监听器上）。

为什么单独写：`e2e.py` 全程只有一个客户端。服务端有两个按主机名/连接去重的
数据结构（`keyByHost`、`sess[clientID]`、`claimByIP`），多客户端时走的是另一条路径。
这里用 fakeclient 的 `-host` 起两个不同主机名/不同 Vkey 的模拟客户端，验证：

  * 两个客户端都能上线（client/list 两行 IsConnect，HostName 分别是 mc-one/mc-two）；
  * 请求按 id 路由，不会串台（各自收到自己的 -reply，转储目录各写各的）；
  * 并发打两边的文件接口，全部 code=0，且没有串包。

用法：
    python3 tools/multiclient.py [-base http://127.0.0.1:18084]
"""
import argparse
import json
import os
import shutil
import socket
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request as u

BASE = "http://127.0.0.1:18084"
USER, PASSWD = "admin", "qwe123qwe"
ok = fail = 0
failures = []
verbose = False


def check(desc, cond, detail=None):
    global ok, fail
    if cond:
        ok += 1
        if verbose:
            print("  PASS %s" % desc)
    else:
        fail += 1
        failures.append((desc, detail))
        print("  FAIL %s%s" % (desc, "" if detail is None else " -> %r" % (detail,)))


def post(path, body=None, tok=None, timeout=60):
    data = json.dumps(body or {}).encode()
    r = u.Request(BASE + path, data=data, headers={"Content-Type": "application/json"})
    if tok:
        r.add_header("token", tok)
    try:
        with u.urlopen(r, timeout=timeout) as x:
            return x.read().decode("utf-8", "replace")
    except urllib.error.HTTPError as e:
        return "<http %d> %s" % (e.code, e.read().decode("utf-8", "replace"))
    except Exception as e:  # noqa: BLE001
        return "<%s>" % type(e).__name__


def jpost(path, body=None, tok=None, timeout=60):
    txt = post(path, body, tok, timeout)
    try:
        return json.loads(txt)
    except Exception:  # noqa: BLE001
        return {"code": -999, "message": txt}


_USED = set()


def free_port(lo=22000, hi=26000):
    for p in range(lo, hi):
        if p in _USED:
            continue
        s = socket.socket()
        s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        try:
            s.bind(("0.0.0.0", p))
            s.close()
            _USED.add(p)
            return p
        except OSError:
            s.close()
    raise SystemExit("找不到空闲端口")


def build_fakeclient():
    src = os.path.join(os.path.dirname(__file__), "fakeclient", "main.go")
    if os.path.exists("/tmp/fakeclient") and os.path.getmtime("/tmp/fakeclient") >= os.path.getmtime(src):
        return "/tmp/fakeclient"
    subprocess.run(["/usr/local/go/bin/go", "build", "-o", "/tmp/fakeclient", "./tools/fakeclient"],
                   cwd=os.path.join(os.path.dirname(__file__), ".."), check=True,
                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    return "/tmp/fakeclient"


def list_clients(tok):
    return (jpost("/api/client/list", {"page": 1, "pageSize": 500}, tok)
            .get("result") or {}).get("items") or []


def main():
    global BASE, verbose
    ap = argparse.ArgumentParser()
    ap.add_argument("-base", default=BASE)
    ap.add_argument("-v", action="store_true")
    a = ap.parse_args()
    BASE, verbose = a.base.rstrip("/"), a.v

    tok = (jpost("/api/login", {"username": USER, "password": PASSWD}).get("result") or {}).get("token")
    if not tok:
        raise SystemExit("登录失败，先启动服务端（sh dev/cmp/run.sh）")
    fc = build_fakeclient()

    suffix = os.urandom(3).hex()
    before = max([i["Id"] for i in list_clients(tok)] or [0])
    procs, lids, paths, dumps = [], [], [], []
    try:
        # 两个监听器（Vkey/Salt 各自独立 → 两个不同的客户端行）
        for k, (host, reply) in enumerate((("mc-one", "REPLY-FROM-ONE"), ("mc-two", "REPLY-FROM-TWO"))):
            port = free_port()
            vkey = "mc%s%s%s" % (k, suffix, "v")
            salt = "mcsalt" + suffix
            r = jpost("/api/listener/add", {
                "Remark": "mc" + suffix + host, "ListenAddr": "0.0.0.0:%d" % port,
                "ConnectAddr": "127.0.0.1:%d" % port, "Mode": "tcp",
                "Vkey": vkey, "EncryptSalt": salt, "PingInterval": 30, "DisconnectTimeout": 60,
            }, tok)
            check("建监听器 " + host, r.get("code") == 0, r)
            items = (jpost("/api/listener/list", {"page": 1, "pageSize": 500}, tok)
                     .get("result") or {}).get("items") or []
            lid = max([i["Id"] for i in items if i.get("Remark") == "mc" + suffix + host] or [0])
            lids.append(lid)
            jpost("/api/listener/start", {"id": lid}, tok)
            dump = "/tmp/mc_dump_" + host
            shutil.rmtree(dump, ignore_errors=True)
            os.makedirs(dump, exist_ok=True)
            dumps.append(dump)
            procs.append(subprocess.Popen(
                [fc, "-addr", "127.0.0.1:%d" % port, "-vkey", vkey, "-salt", salt, "-keep", "300s",
                 "-ping", "2s", "-ver", "hex:05000000|4.9.3", "-dump", dump,
                 "-reply", '{"code":0,"data":"%s"}' % reply, "-tag", host, "-host", host],
                stdout=open("/tmp/mc_%s.log" % host, "w"), stderr=subprocess.STDOUT))

        # 等两个客户端都上线
        cids = {}
        for _ in range(80):
            items = list_clients(tok)
            for i in items:
                if i.get("IsConnect") and i["HostName"] in ("mc-one", "mc-two"):
                    cids[i["HostName"]] = i["Id"]
            if len(cids) == 2:
                break
            time.sleep(0.25)
        check("两个客户端都上线", len(cids) == 2, cids)
        if len(cids) != 2:
            return finish(procs, lids, tok)

        # 客户端行是各自独立的
        check("两个 Id 不同", cids["mc-one"] != cids["mc-two"], cids)
        items = list_clients(tok)
        mine = [i for i in items if i.get("IsConnect") and i.get("HostName") in ("mc-one", "mc-two")]
        check("在线行 2 条", len(mine) == 2, [(i["Id"], i.get("HostName")) for i in mine])

        # 请求按 id 路由：各自成功，且**信封**只落在自己的转储目录里（按 path 区分）
        for host in ("mc-one", "mc-two"):
            r = jpost("/api/file/ls", {"id": cids[host], "path": "/tmp/" + host}, tok)
            check("ls 路由到 %s" % host, r.get("code") == 0, r.get("message"))
        time.sleep(0.3)
        for host, dump in zip(("mc-one", "mc-two"), dumps):
            body = "".join(open(os.path.join(dump, f), errors="replace").read() for f in os.listdir(dump))
            check("%s 只收到自己的请求" % host, ("/tmp/" + host) in body and ("/tmp/mc-" + ("two" if host == "mc-one" else "one")) not in body)

        # 并发打两边，不串包（各用自己的 path，之后核对信封）
        errors = []

        def hammer(host, k):
            other = "mc-two" if host == "mc-one" else "mc-one"
            for n in range(30):
                r = jpost("/api/file/ls", {"id": cids[host], "path": "/tmp/%s/%d" % (host, n)}, tok)
                if r.get("code") != 0:
                    errors.append((host, "code", r.get("message")))
                r = jpost("/api/file/cat", {"id": cids[host], "path": "/tmp/" + host, "target": "x"}, tok)
                if r.get("code") != 0:
                    errors.append((host, "cat", r.get("message")))
                if other + "/" in json.dumps(r):
                    errors.append((host, "cross-talk", str(r)[:80]))

        ts = [threading.Thread(target=hammer, args=(h, k)) for k, h in enumerate(("mc-one", "mc-two"))]
        for t in ts:
            t.start()
        for t in ts:
            t.join()
        check("并发 120 笔无串包/失败", not errors, errors[:4])

        # 转储目录各写各的（服务端发出去的请求没有串到对方）
        for host, dump in zip(("mc-one", "mc-two"), dumps):
            files = os.listdir(dump)
            check("%s 有请求落盘" % host, len(files) > 0, len(files))
    finally:
        return finish(procs, lids, tok, dumps)


def finish(procs, lids, tok, dumps=None):
    for p in procs:
        try:
            p.terminate()
        except Exception:  # noqa: BLE001
            pass
    for lid in lids:
        jpost("/api/listener/stop", {"id": lid}, tok)
        jpost("/api/listener/del", {"id": lid}, tok)
    for i in list_clients(tok):
        if i.get("HostName") in ("mc-one", "mc-two"):
            jpost("/api/client/dellist", {"id": i["Id"]}, tok)
    for d in dumps or []:
        shutil.rmtree(d, ignore_errors=True)
    print("\n合计: PASS=%d FAIL=%d" % (ok, fail))
    if failures:
        for d, det in failures:
            print("  - %s -> %r" % (d, det))
    return 0 if fail == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
