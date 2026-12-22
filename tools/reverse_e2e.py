#!/usr/bin/env python3
"""reverse_e2e.py —— 官方 listen 模式真客户端 + 服务端主动连接（/api/client/add）端到端。

用法（容器内，重建版已在 18084 跑着；默认 BASE=http://127.0.0.1:18084）:
    python3 tools/reverse_e2e.py
    VS_BASE=http://127.0.0.1:18084 python3 tools/reverse_e2e.py -v

覆盖 4 条真实链路（全部下载 4.9.3 官方 linux_arm64 listen 载荷并真跑）：
  tcp        /api/client/add tp=tcp 直接拨通、在线、file/ls、terminal/shell、dellist
  tcp_ebpf   /api/client/add ebpf=true：先拨 5 字节标记连接再真拨（官方 listen 客户端接受）
  ws         tp=ws + host=ws://127.0.0.1:PORT/ws 的 WebSocket 反向拨号
  kcp        tp=kcp 的 KCP 反向拨号（salsa20/FEC）

说明：ebpf=1 的 listen 载荷本身在容器里起不来（eBPF map create: operation not
permitted / MEMLOCK），所以 tcp_ebpf 用普通 listen 载荷 + 服务端 ebpf=true 来验证
服务端「先拨标记连接、500ms 后真拨」这条真实路径；ebpf 载荷二进制与配置槽由
download_q_diff/payloads 逐字节对拍。

判据：每个用例 add success、库里恰好新增 1 行且字段/在线态正确、file/ls 有结果、
terminal/shell 成功、dellist 清理成功；合计 FAIL=0 退出 0。
"""
import json
import os
import socket
import subprocess
import sys
import time
import urllib.request as u

BASE = os.environ.get("VS_BASE", "http://127.0.0.1:18084")
USER, PASS = os.environ.get("VS_USER", "admin"), os.environ.get("VS_PASS", "qwe123qwe")
ARCH = "linux_arm64"
VERBOSE = "-v" in sys.argv
TOK = ""
ok = fail = 0


def call(path, body=None, timeout=40, raw=False):
    data = None if body is None else json.dumps(body).encode()
    req = u.Request(BASE + path, data=data, method="POST" if body is not None else "GET")
    req.add_header("Content-Type", "application/json")
    if TOK:
        req.add_header("Token", TOK)
    with u.urlopen(req, timeout=timeout) as r:
        b = r.read()
    return b if raw else json.loads(b or b"{}")


def post(path, body, timeout=40):
    return call(path, body, timeout)


def check(name, cond, detail=""):
    global ok, fail
    if cond:
        ok += 1
        if VERBOSE:
            print("  PASS", name, detail)
    else:
        fail += 1
        print("  FAIL", name, detail)


def client_items():
    r = post("/api/client/list", {"page": 1, "pageSize": 500})
    return (r.get("result") or {}).get("items") or []


def free_port(tp):
    for _ in range(80):
        p = 21100 + os.urandom(1)[0] % 1800
        kind = socket.SOCK_DGRAM if tp == "kcp" else socket.SOCK_STREAM
        s = socket.socket(socket.AF_INET, kind)
        try:
            s.bind(("0.0.0.0", p))
            s.close()
            return p
        except OSError:
            s.close()
    raise RuntimeError("no free port")


def run_case(case, tp, ebpf_flag=False, use_host=False):
    print("== 用例 %s (tp=%s ebpf=%s)" % (case, tp, ebpf_flag))
    port = free_port(tp)
    vkey = "rv" + os.urandom(4).hex()
    salt = "rs" + os.urandom(3).hex()
    q = ("host=127.0.0.1&port=%d&tp=%s&vkey=%s&salt=%s&arch=%s"
         % (port, tp, vkey, salt, ARCH))
    if ebpf_flag:
        # 载荷用普通 listen 变体（ebpf 载荷在容器内无法初始化 eBPF map）；
        # 标记连接由服务端 client/add 的 ebpf=true 发起。
        q += "&ebpf=0"
    try:
        blob = call("/api/download/listen?" + q, raw=True, timeout=120)
    except Exception as e:
        blob = b""
        check("%s 下载 listen 载荷" % case, False, str(e))
    else:
        check("%s 下载 listen 载荷" % case, len(blob) > 1_000_000, "bytes=%d" % len(blob))
    if not blob:
        return
    pl = "/tmp/rv_reverse_%s_%d.bin" % (case, os.getpid())
    open(pl, "wb").write(blob)
    os.chmod(pl, 0o755)
    proc = subprocess.Popen([pl], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    cid = 0
    try:
        time.sleep(1.8)
        alive = proc.poll() is None
        check("%s listen 客户端常驻" % case, alive, "rc=%s" % proc.poll())
        before = max([i["Id"] for i in client_items()] or [0])
        body = {"ip": "127.0.0.1", "port": port, "tp": tp,
                "vkey": vkey, "salt": salt, "ebpf": bool(ebpf_flag)}
        if use_host:
            body["host"] = "ws://127.0.0.1:%d/ws" % port
        t0 = time.time()
        try:
            r = post("/api/client/add", body, timeout=60)
        except Exception as e:
            r = {"code": -1, "message": str(e)}
        el = time.time() - t0
        check("%s add success" % case,
              r.get("code") == 0 and r.get("message") == "add success", "%s %.1fs" % (r, el))
        if r.get("code") != 0:
            return
        items = client_items()
        new = [i for i in items if i["Id"] > before]
        check("%s 落库恰好新增 1 行" % case, len(new) == 1, "new=%s" % [i["Id"] for i in new])
        if not new:
            return
        row = new[0]
        cid = row["Id"]
        check("%s 在线/字段" % case,
              row.get("IsConnect") is True and row.get("Tp") == tp
              and row.get("HostName") == socket.gethostname()
              and len(row.get("VerifyKey") or "") == 16
              and row.get("Remark") == "" and row.get("Addr") == "127.0.0.1",
              "Id=%s Tp=%s Host=%s Addr=%s Remark=%r VK=%d" % (
                  row.get("Id"), row.get("Tp"), row.get("HostName"), row.get("Addr"),
                  row.get("Remark"), len(row.get("VerifyKey") or "")))
        lr = post("/api/file/ls", {"id": cid, "path": "/"}, timeout=20)
        n = len((lr.get("result") or {}).get("items") or [])
        check("%s file/ls" % case, lr.get("code") == 0 and n > 0, "code=%s n=%s" % (lr.get("code"), n))
        sr = post("/api/terminal/shell", {"id": cid, "command": "echo REVERSE_OK"}, timeout=20)
        check("%s terminal/shell" % case, sr.get("code") == 0, str(sr)[:120])
    finally:
        if cid:
            try:
                dr = post("/api/client/dellist", {"id": [cid]}, timeout=30)
                check("%s dellist" % case, dr.get("code") == 0, str(dr)[:100])
                time.sleep(0.4)
                gone = all(i["Id"] != cid for i in client_items())
                check("%s dellist 后行已删除" % case, gone, "")
            except Exception as e:
                check("%s dellist" % case, False, str(e))
        if proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=3)
            except Exception:
                proc.kill()
        try:
            os.unlink(pl)
        except OSError:
            # 客户端收到 dellist 的 EXIT 后会自删载荷文件（官方行为）
            pass


def main():
    global TOK
    try:
        d = call("/api/login", {"username": USER, "password": PASS}, timeout=15)
    except Exception as e:
        print("login failed:", e)
        return 2
    TOK = (d.get("result") or {}).get("token", "")
    if not TOK:
        print("login failed:", d)
        return 2
    # 先清掉上次异常退出可能留下的残留 listen 客户端进程
    subprocess.run("pkill -f '/tmp/rv_reverse_' >/dev/null 2>&1 || true", shell=True)
    run_case("tcp", "tcp")
    run_case("tcp_ebpf", "tcp", ebpf_flag=True)
    run_case("ws", "ws", use_host=True)
    run_case("kcp", "kcp")
    print("合计: PASS=%d FAIL=%d" % (ok, fail))
    return 0 if fail == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
