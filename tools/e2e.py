#!/usr/bin/env python3
"""远端数据面端到端回归：用 tools/fakeclient 当"客户端"，把 /api/file/*、/api/terminal/*、
/api/screenshot/get、/api/install/* 全部真跑一遍（服务端 → chan 连接 → 请求信封 → 响应）。

compare.py / fuzz.py 只比 HTTP 层；这些接口要看的是"信封内容 + 有没有真的走通 chan"，
所以需要一个自己实现协议的客户端。真客户端在这套沙箱里连接成功率只有 ~20%（见
rebuild/README.md 第 15~16 轮），不适合当回归；fakeclient 是确定性的。

用法（容器内）：
    python3 tools/e2e.py          # 默认打 http://127.0.0.1:18084
    python3 tools/e2e.py -v       # 逐条打印
    python3 tools/e2e.py -base http://127.0.0.1:8083     # 也可以打官方做对照

流程：建监听器 → 起 fakeclient（-reply 固定文本、-dump 落信封）→ 等它上线 →
逐个接口调用并核对返回 + 信封 → 清理监听器与进程。
"""

import argparse
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.request as u

BASE = "http://127.0.0.1:18084"
USER, PASSWD = "admin", "qwe123qwe"
DUMP = "/tmp/e2e_dump"
REPLY = "E2E-REPLY-LINE1\tE2E-REPLY-LINE2"   # 含 \t，顺带覆盖"制表符不能被吃掉"
TAG = "e2e"
# VKEY 每轮随机：服务端是按 md5(VerifyKey) 认行的，固定 vkey 会让第二轮起复用上一轮
# 那行（Id 不增），而下面的断言一律用"启动后新出现的 Id"，写死就会误报"没上线"。
VKEY = "e2e" + os.urandom(6).hex() + "v"
SALT = "e2esalt"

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


def post(path, body=None, tok=None, timeout=60, raw=False):
    data = json.dumps(body or {}).encode() if not isinstance(body, bytes) else body
    r = u.Request(BASE + path, data=data, headers={"Content-Type": "application/json"})
    if tok:
        r.add_header("token", tok)
    try:
        with u.urlopen(r, timeout=timeout) as x:
            payload = x.read()
            return payload if raw else payload.decode("utf-8", "replace")
    except urllib.error.HTTPError as e:
        payload = e.read()
        if raw:
            return payload
        # 带状态码，否则 401/404 的空 body 会被误看成"服务端没回话"
        return "<http %d> %s" % (e.code, payload.decode("utf-8", "replace"))
    except Exception as e:  # noqa: BLE001
        return "<%s>" % type(e).__name__


def jpost(path, body=None, tok=None, timeout=60):
    txt = post(path, body, tok, timeout)
    try:
        return json.loads(txt)
    except Exception:  # noqa: BLE001
        return {"code": -999, "message": txt}


def free_port(lo=21000, hi=26000):
    for p in range(lo, hi):
        s = socket.socket()
        s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        try:
            s.bind(("0.0.0.0", p))
            s.close()
            return p
        except OSError:
            s.close()
    raise SystemExit("找不到空闲端口")


def build_fakeclient():
    # 源码比产物新就重建（否则改了 fakeclient 却一直在跑旧二进制）
    src = os.path.join(os.path.dirname(__file__), "fakeclient", "main.go")
    if os.path.exists("/tmp/fakeclient") and os.path.getmtime("/tmp/fakeclient") >= os.path.getmtime(src):
        return "/tmp/fakeclient"
    print("构建 fakeclient ...")
    subprocess.run(["/usr/local/go/bin/go", "build", "-o", "/tmp/fakeclient", "./tools/fakeclient"],
                   check=True)
    return "/tmp/fakeclient"


def start_s3():
    """起 /tmp/s3.py 桩端点，返回 (进程, 端口)。桩不在就 os._exit 报错。"""
    port = free_port(27000, 28000)
    log = open("/tmp/s3.log", "w")
    p = subprocess.Popen([sys.executable, "/tmp/s3.py", str(port)], stderr=log,
                         stdout=subprocess.DEVNULL)
    for _ in range(50):
        try:
            socket.create_connection(("127.0.0.1", port), timeout=0.5).close()
            return p, port
        except OSError:
            time.sleep(0.1)
    p.kill()
    raise SystemExit("S3 桩起不来")


def stop_s3(p, bucket):
    p.terminate()
    try:
        p.wait(timeout=5)
    except Exception:  # noqa: BLE001
        p.kill()
    subprocess.run(["rm", "-rf", "/tmp/s3store/" + bucket], check=False)


def ws_echo(port, path, msg, timeout=25):
    """最小 WebSocket 客户端：握手 → 发一条文本帧 → 读一条帧。
    终端/屏幕的 ws 桥在服务端是"WS ↔ chan 裸数据流"的双向泵，fakeclient 会把
    收到的裸字节原样回显，所以这里能把回显打通（不依赖"真客户端开着好 chan"）。"""
    s = socket.create_connection(("127.0.0.1", port), timeout=timeout)
    try:
        s.sendall(("GET %s HTTP/1.1\r\nHost: 127.0.0.1\r\nUpgrade: websocket\r\n"
                   "Connection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"
                   "Sec-WebSocket-Version: 13\r\n\r\n" % path).encode())
        buf = b""
        while b"\r\n\r\n" not in buf:
            d = s.recv(4096)
            if not d:
                return b"", "握手 EOF"
            buf += d
        head, rest = buf.split(b"\r\n\r\n", 1)
        status = head.split(b"\r\n")[0]
        if b"101" not in status:
            return b"", "握手 %s" % status.decode("latin-1", "replace")
        data = msg.encode()
        mask = b"\x01\x02\x03\x04"
        masked = bytes(c ^ mask[i % 4] for i, c in enumerate(data))
        s.sendall(bytes([0x81, 0x80 | len(data)]) + mask + masked)

        def readn(n):
            nonlocal rest
            while len(rest) < n:
                d = s.recv(4096)
                if not d:
                    raise EOFError("读帧 EOF")
                rest += d
            out, rest = rest[:n], rest[n:]
            return out

        h = readn(2)
        n = h[1] & 0x7F
        if n == 126:
            n = int.from_bytes(readn(2), "big")
        elif n == 127:
            n = int.from_bytes(readn(8), "big")
        return readn(n), ""
    except Exception as e:  # noqa: BLE001
        return b"", repr(e)
    finally:
        s.close()


def tunnel_id(tok, remark):
    """按 Remark 找刚建的隧道 Id。"""
    items = (jpost("/api/tunnel/list", {"page": 1, "pageSize": 200}, tok).get("result") or {}).get("items") or []
    ids = [i["Id"] for i in items if i.get("Remark") == remark]
    return ids[-1] if ids else 0


def client_id_by_key(tok, key):
    """按 VerifyKey 找在线客户端的 Id，并把它那一行原样带回来。

    带整行是因为 Rate.PyZh_GL 的"满值"窗口很短，必须在**看见它的同一次响应**里取，
    再单独查一次就已经过期了（第 42 轮实测）。
    """
    for _ in range(40):
        r = jpost("/api/client/list", {"page": 1, "pageSize": 200}, tok)
        for it in (r.get("result") or {}).get("items") or []:
            if it.get("VerifyKey") == key and it.get("IsConnect"):
                return it["Id"], it
        time.sleep(1)
    return 0, None


def dump_files():
    if not os.path.isdir(DUMP):
        return []
    return sorted(os.path.join(DUMP, f) for f in os.listdir(DUMP))


def wait_new_dump(before, timeout=25):
    """等一个"新信封"落盘（每次请求 fakeclient 都会写一个文件）。"""
    t0 = time.time()
    while time.time() - t0 < timeout:
        now = dump_files()
        new = [f for f in now if f not in before]
        if new:
            time.sleep(0.05)
            now = dump_files()
            new = [f for f in now if f not in before]
            return new
        time.sleep(0.05)
    return []


def envelope(path):
    try:
        with open(path, "r", errors="replace") as f:
            return json.load(f)
    except Exception:  # noqa: BLE001
        return None


def main():
    global BASE, USER, PASSWD, verbose
    ap = argparse.ArgumentParser()
    ap.add_argument("-base", default=BASE)
    ap.add_argument("-user", default=USER)
    ap.add_argument("-passwd", default=PASSWD)
    ap.add_argument("-v", action="store_true")
    a = ap.parse_args()
    BASE, USER, PASSWD, verbose = a.base, a.user, a.passwd, a.v

    tok = (jpost("/api/login", {"username": USER, "password": PASSWD}).get("result") or {}).get("token")
    if not tok:
        raise SystemExit("登录失败，先启动服务端（sh dev/cmp/run.sh）")
    fc = build_fakeclient()

    port = free_port()
    r = jpost("/api/listener/add", {
        "Remark": TAG, "ListenAddr": "0.0.0.0:%d" % port, "ConnectAddr": "127.0.0.1:%d" % port,
        "Mode": "tcp", "Vkey": VKEY, "EncryptSalt": SALT, "PingInterval": 30, "DisconnectTimeout": 60,
    }, tok)
    if r.get("code") != 0:
        raise SystemExit("建监听器失败: %s" % r)
    lids = [i["Id"] for i in (jpost("/api/listener/list", {"page": 1, "pageSize": 99}, tok)
                              .get("result", {}).get("items") or []) if i.get("Remark") == TAG]
    lid = lids[-1] if lids else 0
    jpost("/api/listener/start", {"id": lid}, tok)

    shutil.rmtree(DUMP, ignore_errors=True)
    os.makedirs(DUMP, exist_ok=True)
    proc = subprocess.Popen(
        [fc, "-addr", "127.0.0.1:%d" % port, "-vkey", VKEY, "-salt", SALT, "-keep", "300s",
         "-ping", "2s", "-ver", "hex:05000000|4.9.3", "-dump", DUMP, "-reply", REPLY, "-tag", TAG,
         "-chans", os.environ.get("E2E_CHANS", "1")],
        stdout=open("/tmp/e2e_fc.log", "w"), stderr=subprocess.STDOUT)
    try:
        # 客户端行是在它发 conf 帧那一刻创建的（Id 自增），所以"启动前最大 Id"之后的
        # 第一条在线行就是它。**必须在看见它的同一次响应里取 Rate.PyZh_GY**：令牌桶的
        # 满值窗口只有几秒，再单独查一次就已经是 0 了（见 internal/stats 注释）。
        id_before = 0
        for i in (jpost("/api/client/list", {"page": 1, "pageSize": 200}, tok)
                  .get("result") or {}).get("items") or []:
            id_before = max(id_before, i["Id"])
        cid, cid_row = 0, None
        for _ in range(80):
            items = (jpost("/api/client/list", {"page": 1, "pageSize": 200}, tok)
                     .get("result") or {}).get("items") or []
            fresh = [i for i in items if i.get("IsConnect") and i["Id"] > id_before]
            if fresh:
                cid_row = max(fresh, key=lambda i: i["Id"])
                cid = cid_row["Id"]
                break
            time.sleep(0.25)
        check("fakeclient 上线", cid > 0, cid)
        if not cid:
            return
        print("== 数据面端到端 (client=%d, listener=%d)" % (cid, lid))

        def rate_of():
            """取该客户端的令牌桶余量 Rate.PyZh_GL。"""
            items = (jpost("/api/client/list", {"page": 1, "pageSize": 500}, tok)
                     .get("result") or {}).get("items") or []
            for i in items:
                if i["Id"] == cid:
                    return (i.get("Rate") or {}).get("PyZh_GL")
            return None

        # 令牌桶（第 42 轮实测）：新客户端满值 (RateLimit?:16384)*1024，被服务过一次
        # 请求之后变 0 且不再回填。官方同一轮实验：初始 16777216 → 一次 /file/ls 后 0。
        rate0 = ((cid_row or {}).get("Rate") or {}).get("PyZh_GL")
        check("Rate.PyZh_GL 新客户端为满值", rate0 == 16777216, rate0)

        def rpc(desc, path, body, want_type=None, want_fields=None, timeout=25):
            """调一个远端接口：断言 code==0、拿到 fakeclient 的回复、核对请求信封。"""
            before = dump_files()
            r = jpost(path, body, tok, timeout)
            check("%s 返回 code=0" % desc, r.get("code") == 0, r.get("message"))
            new = wait_new_dump(before)
            check("%s 发出了请求信封" % desc, bool(new), new)
            env = envelope(new[-1]) if new else None
            check("%s 信封可解析" % desc, bool(env), new[-1] if new else None)
            if env:
                req = env.get("Req") or {}
                check("%s 信封 ConnType= v" % desc, env.get("ConnType") == "v", env.get("ConnType"))
                if want_type:
                    check("%s 类型码=%s" % (desc, want_type), req.get("Type") == want_type, req.get("Type"))
                for k, want in (want_fields or {}).items():
                    check("%s 信封 %s=%r" % (desc, k, want), req.get(k) == want, req.get(k))
            return r, env

        # 1) 文件列表：path 为空 → 发 A 请求（客户端回磁盘列表）但结果用本地固定值；
        #    path 非空 → 发 B 请求，结果由客户端回复解析。
        rpc("ls 空路径", "/api/file/ls", {"id": cid, "path": ""}, "A", {"Z1": ""})
        check("Rate.PyZh_GL 服务过一次后变 0", rate_of() == 0, rate_of())
        r = jpost("/api/file/ls", {"id": cid, "path": ""}, tok)
        check("ls 空路径 结果固定为 /", (r.get("result") or [{}])[0].get("name") == "/", r.get("result"))

        rpc("ls", "/api/file/ls", {"id": cid, "path": "/tmp"}, "B", {"Z1": "/tmp"})
        rpc("cat", "/api/file/cat", {"id": cid, "path": "/tmp", "target": "a.txt"}, "C",
            {"Z1": "/tmp/a.txt"})
        rpc("touch", "/api/file/touch", {"id": cid, "path": "/tmp", "target": "a.txt"}, "D",
            {"Z1": "/tmp/a.txt"})
        rpc("mkdir", "/api/file/mkdir", {"id": cid, "path": "/tmp", "target": "d"}, "J",
            {"Z1": "/tmp/d"})
        rpc("rm", "/api/file/rm", {"id": cid, "path": "/tmp", "target": "a.txt"}, "E",
            {"Z1": "/tmp/a.txt"})
        rpc("edit", "/api/file/edit", {"id": cid, "path": "/tmp", "target": "a.txt", "content": "hi"}, "D",
            {"Z1": "/tmp/a.txt", "Z2": "hi"})
        rpc("modifytime", "/api/file/modifytime", {"id": cid, "path": "/tmp", "target": "a.txt", "time": "0"}, "K")
        rpc("downloadtoserver", "/api/file/downloadtoserver", {"id": cid, "path": "/tmp", "target": "a.txt"})
        # wget：Z1 = 目标 URL 原样，Z2 = 落盘路径（path + URL 的 basename）
        rpc("wget", "/api/file/wget", {"id": cid, "path": "/tmp", "target": "http://x/y/z.txt"}, "L",
            {"Z1": "http://x/y/z.txt", "Z2": "/tmp/z.txt"})
        rpc("terminal/shell", "/api/terminal/shell", {"id": cid, "command": "whoami"}, "M",
            {"Z1": "whoami"})
        # 截图：官方只认 URL query 的 id（WebUI 是 GET ?id=&quality=），quality 进 Z1，
        # 成功时 result 是客户端回的字符串本身（不是 {"image":…}）。
        rs, _ = rpc("screenshot/get", "/api/screenshot/get?id=%d&quality=small" % cid, None, "S",
                    {"Z1": "small"})
        check("screenshot result 是字符串", isinstance(rs.get("result"), str), rs.get("result"))
        # 官方只认扁平的 name（+description 进 Z2）：{"Config":{"Name":...}} 会被校验器拒掉，
        # 见 README 第 46 轮（tools/instprobe.py 打 8083 的实测）。
        rpc("install", "/api/install/install",
            {"id": cid, "name": "plug", "description": "desc-plug"}, "VI",
            {"Z1": "plug", "Z2": "desc-plug"})
        rpc("install/remove", "/api/install/remove", {"id": cid, "name": "plug"}, "VR",
            {"Z1": "plug"})

        # 隧道：tcp 转发。fakeclient 收到隧道参数帧之后会把裸数据**原样回显**
        # （相当于一个 echo 目标），用来确定性地验证
        #   用户连接 → S>C 06/03(参数帧)/03(裸数据) → 客户端 → C>S 04(裸数据) → 用户
        # 这条链路，不依赖"真客户端恰好开出一条好 chan"。
        tport = free_port()
        r = jpost("/api/tunnel/add", {"ClientId": cid, "Mode": "tcp", "Port": tport,
                                      "Target": "127.0.0.1:1", "Remark": TAG}, tok)
        check("tunnel/add 成功", r.get("code") == 0, r.get("message"))
        tid = tunnel_id(tok, TAG)
        check("tunnel 拿到 Id", tid > 0, tid)
        try:
            got = b""
            try:
                sc = socket.create_connection(("127.0.0.1", tport), timeout=20)
                sc.sendall(b"hello-tunnel-42")
                sc.settimeout(20)
                got = sc.recv(64)
                sc.close()
            except Exception as e:  # noqa: BLE001
                check("隧道连接可用", False, repr(e))
            check("隧道回显 hello-tunnel-42", got == b"hello-tunnel-42", got)
        finally:
            jpost("/api/tunnel/stop", {"id": tid}, tok)
            jpost("/api/tunnel/del", {"id": tid}, tok)

        # 终端/屏幕 WebSocket 桥：WS 消息 → chan 裸数据 → 客户端 → 回显 → WS 消息。
        # 这条链原来只能靠真客户端碰运气，现在 fakeclient 把隧道/终端流都当 echo 目标。
        wport = int(u.urlparse(BASE).port or 80)
        for mode in ("terminal", "screen"):
            got, err = ws_echo(wport, "/api/%s/ws?id=%d&token=%s" % (mode, cid, tok),
                               "%s-echo-42" % mode)
            check("%s/ws 回显" % mode, got == ("%s-echo-42" % mode).encode(),
                  got if got else err)

        # OSS：Z1~Z4 = Endpoint/AKID/SK/Bucket，Z5 = path+"/"+target
        rpc("downloadtooss", "/api/file/downloadtooss", {
            "id": cid, "path": "/tmp/dir", "target": "o.txt",
            "Endpoint": "http://ep.example.com", "AccessKeyId": "AKID",
            "AccessKeySecret": "SK", "BucketName": "BKT",
        }, "OSS", {"Z1": "http://ep.example.com", "Z2": "AKID", "Z3": "SK", "Z4": "BKT",
                   "Z5": "/tmp/dir/o.txt"})

        # OSS 真上传：起一个 S3 兼容桩，fakeclient 收到 OSS 信封会真的 PUT 出去，
        # 校验路径一致（bucket + path + "/" + target）与内容确实落地。
        stub, sport = start_s3()
        try:
            # 一次请求会占掉唯一那条 chan，服务端回完应答就关流，客户端要重连 +
            # 400ms 才开新流；紧跟着的这一次多半撞在空窗里，所以重试几次
            # （这就是"chan 供给有缺口"的真实形态，不是报文问题）。
            r = {}
            for _ in range(12):
                r = jpost("/api/file/downloadtooss", {
                    "id": cid, "path": "/tmp/dir", "target": "oss-ok.txt",
                    "Endpoint": "http://127.0.0.1:%d" % sport, "AccessKeyId": "AKID",
                    "AccessKeySecret": "SK", "BucketName": "bkt-42",
                }, tok)
                if r.get("code") == 0:
                    break
                time.sleep(0.8)
            check("downloadtooss 真上传 code=0", r.get("code") == 0, r)
            got_path = "/tmp/s3store/bkt-42/tmp/dir/oss-ok.txt"
            body = ""
            for _ in range(50):
                if os.path.exists(got_path):
                    body = open(got_path).read()
                    break
                time.sleep(0.1)
            check("桩端点收到对象且路径一致", body == "OSS-oss-ok.txt-42", repr(body))
        finally:
            stop_s3(stub, "bkt-42")

        # ---- ws 监听器：先做 HTTP Upgrade，之后照样说裸 core 帧 ----
        #
        # 官方 ws 模式的唯一样子就是"伪装成 WebSocket 的裸连接"：客户端发
        # `GET /ws HTTP/1.1 + Upgrade` 头，服务端回 101，然后两边直接说 core 帧
        # （没有 WS 分帧）。重建版原来**根本不做 Upgrade**，ws 监听器把 HTTP 头
        # 当成 core 帧去解，真客户端永远上不来（第 43 轮修掉）。
        ws_port = free_port()
        jpost("/api/listener/add", {
            "Remark": TAG + "ws", "ListenAddr": "0.0.0.0:%d" % ws_port,
            "ConnectAddr": "ws://127.0.0.1:%d/ws" % ws_port,
            "WsConnectAddr": "ws://127.0.0.1:%d/ws" % ws_port,
            "Mode": "ws", "Vkey": VKEY + "ws", "EncryptSalt": SALT,
            "PingInterval": 30, "DisconnectTimeout": 60,
        }, tok)
        ws_lids = [i["Id"] for i in (jpost("/api/listener/list", {"page": 1, "pageSize": 99}, tok)
                                     .get("result", {}).get("items") or []) if i.get("Remark") == TAG + "ws"]
        ws_lid = ws_lids[-1] if ws_lids else 0
        jpost("/api/listener/start", {"id": ws_lid}, tok)
        ws_items = (jpost("/api/client/list", {"page": 1, "pageSize": 500}, tok)
                    .get("result") or {}).get("items") or [{"Id": 0}]
        ws_id_before = max(i["Id"] for i in ws_items)
        ws_proc = subprocess.Popen(
            [fc, "-addr", "127.0.0.1:%d" % ws_port, "-ws", "-vkey", VKEY + "ws", "-salt", SALT,
             "-keep", "120s", "-ver", "hex:05000000|4.9.3", "-reply", REPLY, "-tag", TAG + "ws"],
            stdout=open("/tmp/e2e_fc_ws.log", "w"), stderr=subprocess.STDOUT)
        ws_cid = 0
        try:
            for _ in range(80):
                items = (jpost("/api/client/list", {"page": 1, "pageSize": 500}, tok)
                         .get("result") or {}).get("items") or []
                fresh = [i for i in items if i.get("IsConnect") and i["Id"] > ws_id_before]
                if fresh:
                    row = max(fresh, key=lambda i: i["Id"])
                    ws_cid = row["Id"]
                    check("ws 监听器：客户端上线", True, ws_cid)
                    # Tp 是客户端自报的（真 ws 客户端报 "ws"；fakeclient 不报 → 空串，
                    # 官方也是空串；服务端不该自作主张填 "tcp"）。
                    check("ws 监听器：Tp 按客户端自报落库（空串）", row.get("Tp", "<缺>") == "",
                          row.get("Tp", "<缺>"))
                    break
                time.sleep(0.25)
            else:
                check("ws 监听器：客户端上线", False, (open("/tmp/e2e_fc_ws.log").read()[-300:]
                                                     if os.path.exists("/tmp/e2e_fc_ws.log") else ""))
            if ws_cid:
                r = jpost("/api/file/ls", {"id": ws_cid, "path": "/tmp"}, tok)
                check("ws 监听器：/file/ls 走通", r.get("code") == 0, r.get("message"))
        finally:
            ws_proc.terminate()
            try:
                ws_proc.wait(timeout=5)
            except Exception:  # noqa: BLE001
                ws_proc.kill()
            jpost("/api/listener/stop", {"id": ws_lid}, tok)
            jpost("/api/listener/del", {"id": ws_lid}, tok)
            if ws_cid:
                jpost("/api/client/dellist", {"id": ws_cid}, tok)

        # 静态面 / 未知路径（第 59 轮）：不存在的路径**先 404**（在 basic 认证之前）
        #   GET  → 404 空 body；POST → 404 + beego 的 404 错误页（2001 字节）。
        # 官方实测：GET /setting/index（前端 hash 路由，不是真实文件）是 404，
        # 而不是 401 弹窗；我们原来认证在前，不存在的路径一律 401。
        def raw(method, path, body=None):
            req = u.Request(BASE + path, data=body, method=method,
                            headers={"Content-Type": "application/json", "token": tok})
            try:
                r = u.urlopen(req, timeout=10)
                return r.status, r.read()
            except urllib.error.HTTPError as e:
                return e.code, e.read()

        st, b = raw("GET", "/nosuchpath")
        check("GET 未知路径 → 404 空 body", st == 404 and b == b"", (st, len(b)))
        st, b = raw("POST", "/nosuchpath", b"{}")
        check("POST 未知路径 → 404 错误页", st == 404 and len(b) == 2001, (st, len(b)))
        st, b = raw("GET", "/api/nosuch")
        check("GET 未知 api → 404 空 body", st == 404 and b == b"", (st, len(b)))

        # 第 73 轮：客户端**收到请求但不回**（FCNOREPLY=1）时官方的行为 ——
        # 服务端没有自己的超时，一直等到客户端连接断掉（-keep），然后按"空响应"处理：
        #   ls → {"items":null,"total":0}（code=0）；改型接口 → body != "1" → 'fail'。
        nr_vkey = "e2enr" + os.urandom(4).hex()
        nr_port = free_port()
        jpost("/api/listener/add", {
            "Remark": TAG + "-nr", "ListenAddr": "0.0.0.0:%d" % nr_port,
            "ConnectAddr": "127.0.0.1:%d" % nr_port, "Mode": "tcp", "Vkey": nr_vkey,
            "EncryptSalt": SALT, "PingInterval": 30, "DisconnectTimeout": 60}, tok)
        _it = (jpost("/api/listener/list", {"page": 1, "pageSize": 900}, tok)
               .get("result") or {}).get("items") or []
        nr_lid = max(i["Id"] for i in _it if i.get("Remark") == TAG + "-nr")
        jpost("/api/listener/start", {"id": nr_lid}, tok)
        nr_env = dict(os.environ)
        nr_env["FCNOREPLY"] = "1"
        nr_host = "e2e-nr-" + os.urandom(3).hex()
        nr_proc = subprocess.Popen(
            [fc, "-addr", "127.0.0.1:%d" % nr_port, "-vkey", nr_vkey, "-salt", SALT,
             "-keep", "16s", "-ping", "2s", "-ver", "hex:05000000|4.9.3", "-dump", DUMP + "-nr",
             "-reply", "1", "-host", nr_host],
            stdout=subprocess.DEVNULL, stderr=subprocess.STDOUT, env=nr_env)
        nr_cid = 0
        try:
            for _ in range(150):
                _it = (jpost("/api/client/list", {"page": 1, "pageSize": 900}, tok)
                       .get("result") or {}).get("items") or []
                hit = [i for i in _it if i.get("HostName") == nr_host]
                if hit:
                    nr_cid = hit[0]["Id"]
                    break
                time.sleep(0.2)
            check("noreply 客户端上线", nr_cid > 0, nr_cid)
            time.sleep(4)  # 等它的 chan 挂上来（没 chan 会立刻 connection error）
            t0 = time.time()
            r = jpost("/api/file/ls", {"id": nr_cid, "path": "/tmp"}, tok, 40)
            el = time.time() - t0
            check("noreply ls 回 success 空表", r.get("code") == 0 and
                  ((r.get("result") or {}).get("items") in (None, [])), r)
            check("noreply ls 等到客户端断开(>=6s)", el >= 6.0, round(el, 2))
        finally:
            nr_proc.terminate()
            jpost("/api/listener/stop", {"id": nr_lid}, tok)
            jpost("/api/listener/del", {"id": nr_lid}, tok)
            jpost("/api/client/dellist", {"id": nr_cid}, tok)
            shutil.rmtree(DUMP + "-nr", ignore_errors=True)

        # 离线客户端：立刻返回 connection error
        r = jpost("/api/file/ls", {"id": 999999, "path": "/tmp"}, tok)
        check("离线 id → connection error", r.get("code") != 0, r.get("message"))
        r = jpost("/api/file/ls", {"path": "/tmp"}, tok)
        check("缺 id → id error", r.get("message") == "id error", r.get("message"))
    finally:
        # 收尾三件事：杀掉 fakeclient、删监听器、**删掉它注册出来的客户端行**
        # （不然紧跟着跑 fuzz/compare 时 client/list 会多出一行，整片 DIFF）。
        cid_cleanup = cid if 'cid' in dir() else 0
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except Exception:  # noqa: BLE001
            proc.kill()
        jpost("/api/listener/stop", {"id": lid}, tok)
        jpost("/api/listener/del", {"id": lid}, tok)
        jpost("/api/client/dellist", {"id": cid_cleanup}, tok)
        shutil.rmtree(DUMP, ignore_errors=True)

    print("\n合计: PASS=%d FAIL=%d" % (ok, fail))
    if failures:
        print("失败项:")
        for d, det in failures:
            print("  - %s -> %r" % (d, det))
    return 0 if fail == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
