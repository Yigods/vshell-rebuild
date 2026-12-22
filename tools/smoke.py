#!/usr/bin/env python3
"""smoke.py —— 交付验收：只打重建版自己的接口，不需要官方二进制。

用法（容器或本机）:
    python3 tools/smoke.py                    # 默认 http://127.0.0.1:18084
    python3 tools/smoke.py http://1.2.3.4:8083 admin 密码

检查项：登录鉴权、仪表盘、监听器增删改查+启停、客户端、隧道、插件、
六类载荷下载（体积与魔数）、静态资源与 404 语义、错误文案。
"""
import base64
import hashlib
import json
import os
import socket
import sys
import threading
import time
import urllib.error
import urllib.request as u

from cryptography.hazmat.primitives.ciphers.aead import AESGCM

BASE = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:18084"
USER = sys.argv[2] if len(sys.argv) > 2 else "admin"
PASSWD = sys.argv[3] if len(sys.argv) > 3 else "qwe123qwe"

ok = fail = skip = 0
failures = []


def post(path, body=None, tok=None):
    r = u.Request(BASE + path, data=json.dumps(body or {}).encode(),
                  headers={"Content-Type": "application/json"})
    if tok:
        r.add_header("token", tok)
    try:
        with u.urlopen(r, timeout=180) as x:
            return json.loads(x.read() or b"{}")
    except urllib.error.HTTPError as e:
        return {"code": e.code, "message": "<http %d>" % e.code}


def get(path, tok=None, raw=False):
    r = u.Request(BASE + path)
    if tok:
        r.add_header("token", tok)
    try:
        with u.urlopen(r, timeout=300) as x:
            return (x.status, x.read())
    except urllib.error.HTTPError as e:
        return e.code, e.read()


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def check(name, cond, detail=""):
    global ok, fail
    if cond:
        ok += 1
        print("  PASS %s" % name)
        return True
    fail += 1
    failures.append(name)
    print("  FAIL %s  %s" % (name, detail))
    return False


def main():
    print("== 鉴权")
    r = post("/api/login", {"username": USER, "password": PASSWD})
    check("登录成功", r.get("code") == 0 and r.get("result", {}).get("token"), r)
    tok = r.get("result", {}).get("token")
    if not tok:
        return summary()
    def all_clients():
        """client/list 每页最多 100 条（原程序的上限），这里翻页取全量。"""
        out, page = [], 1
        while True:
            res = post("/api/client/list", {"page": page, "pageSize": 100}, tok)["result"]
            it = res.get("items") or []
            out += it
            if not it or len(out) >= (res.get("total") or 0):
                return out
            page += 1

    before_ids = {i["Id"] for i in all_clients()}
    # 官方鉴权契约（第 12 轮实测）：
    #   三处都没 token → HTTP 401 + 空 body；有 token 但无效 → 200 {"code":401,"result":null}
    #   token 取法：请求头 → 查询串 → 表单（前端把 token 拼在下载链接和 ws URL 上）
    st, body = get("/api/client/list")
    check("缺少 token → HTTP 401 空 body", st == 401 and body == b"", (st, body[:40]))
    check("无效 token → code 401 信封",
          post("/api/client/list", {"page": 1, "pageSize": 10}, "bad-token") ==
          {"code": 401, "result": None})
    check("token 放查询串可用",
          post("/api/client/list?token=" + tok, {"page": 1, "pageSize": 10}).get("code") == 0)
    check("错误密码被拒绝",
          post("/api/login", {"username": USER, "password": "wrong"}).get("code") == -1)

    print("== 仪表盘 / 设置 / 插件")
    d = post("/api/dashboard/info", {}, tok).get("result") or {}
    for k in ("version", "clientCount", "listenerCount", "licTime", "vip", "cpu", "load"):
        check("dashboard.%s" % k, k in d, sorted(d)[:8])
    check("dashboard 版本号是 4.9.3", d.get("version") == "4.9.3", d.get("version"))
    check("setting/get 可用", post("/api/setting/get", {}, tok).get("code") == 0)
    check("runner/list 是数组", isinstance(post("/api/runner/list", {}, tok).get("result"), list))

    print("== 监听器")
    body = {"Mode": "tcp", "ListenAddr": "0.0.0.0:18801", "ConnectAddr": "10.20.30.40:18801",
            "Vkey": "smoke-vkey-000001", "EncryptSalt": "smoke-salt", "Remark": "smoke",
            "DisconnectTimeout": 30, "PingInterval": 10}
    r = post("/api/listener/add", body, tok)
    check("add", r.get("code") == 0, r)
    items = post("/api/listener/list", {"page": 1, "pageSize": 99}, tok)["result"]["items"]
    lid = [i["Id"] for i in items if i["Remark"] == "smoke"][0]
    row = [i for i in items if i["Id"] == lid][0]
    check("add 后 Status=true", row["Status"] is True, row)
    check("add 固定 MaxDNSsize=512", row["MaxDNSsize"] == 512, row["MaxDNSsize"])
    check("edit 整行覆盖",
          post("/api/listener/edit", {"Id": lid, "Mode": "tcp", "ListenAddr": "0.0.0.0:18802",
                                      "ConnectAddr": "10.20.30.40:18802", "Remark": "smoke2"}, tok).get("code") == 0)
    check("stop", post("/api/listener/stop", {"id": lid}, tok).get("code") == 0)
    check("重复 stop 报 already stop",
          post("/api/listener/stop", {"id": lid}, tok).get("message") == "already stop")
    check("start", post("/api/listener/start", {"id": lid}, tok).get("code") == 0)

    # 端口伪装（第 83 轮，官方行为）：tcp 监听器对 HTTP 探针（GET / POST）回假 nginx 页，
    # 非 HTTP 的垃圾直接关连接；ws 监听器的非 Upgrade 请求也回同一份页。
    def _probe_port(port, data, wait=0.4):
        s = socket.create_connection(("127.0.0.1", port), timeout=3)
        s.sendall(data)
        time.sleep(wait)
        s.settimeout(1.0)
        out = b""
        while True:
            try:
                chunk = s.recv(4096)
            except OSError:
                break
            if not chunk:
                break
            out += chunk
        s.close()
        return out

    page = _probe_port(18802, b"GET / HTTP/1.1\r\nHost: x\r\n\r\n")
    check("tcp 监听器 HTTP 探针回假 nginx 页",
          len(page) == 717 and page.startswith(b"HTTP/1.1 200 OK\r\nContent-Type: text/html; charset=utf-8\r\nContent-Length: 637\r\n\r\n") and b"Welcome to nginx!" in page,
          (len(page), page[:60]))
    check("tcp 监听器非 HTTP 垃圾直接关连接", _probe_port(18802, b"aaaaaaaa") == b"")
    check("ws 地址校验",
          post("/api/listener/add", {"Mode": "ws", "ListenAddr": "0.0.0.0:18803",
                                     "WsConnectAddr": "http://x/y"}, tok).get("message") == "not websocket url")
    check("绑定冲突有明确文案",
          post("/api/listener/add", dict(body, Remark="smoke-dup", ListenAddr="0.0.0.0:18802"),
               tok).get("message", "").startswith("listener "))

    print("== 客户端 / 隧道")
    check("client/add 拨号失败有 net 文案",
          "connection refused" in str(post("/api/client/add", {"ip": "127.0.0.1", "port": 1,
                                                              "tp": "tcp", "remark": "smoke"}, tok).get("message")))
    # 第 86 轮：proxy 字段（官方实测：先当 URL 解析；socks5:// → SOCKS5；
    # 其它 scheme → HTTP CONNECT；**只对 tp=tcp 生效**，ws/kcp 忽略它）
    def _fake_proxy(reply=None, mode="http"):
        """起个假代理，返回 (port, got)：got 里是收到的报文。"""
        ps = socket.socket()
        ps.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        ps.bind(("127.0.0.1", 0))
        ps.listen(8)
        got = []

        def acc():
            while True:
                try:
                    c, _ = ps.accept()
                except OSError:
                    return
                try:
                    c.settimeout(0.5)
                    d = c.recv(400)
                    got.append(d)
                    if mode == "http":
                        c.sendall(reply)
                        time.sleep(0.05)
                        try:
                            got.append(c.recv(64))
                        except Exception:
                            pass
                    elif d[:2] == b"\x05\x02":
                        c.sendall(b"\x05\x02\x00\x02")
                        time.sleep(0.05)
                        got.append(c.recv(64))
                except Exception:
                    pass
                c.close()

        threading.Thread(target=acc, daemon=True).start()
        return ps.getsockname()[1], got

    t0 = time.time()
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "tcp", "salt": "s",
                                 "vkey": "vk1", "proxy": "1.2.3.4:5"}, tok)
    dt = time.time() - t0
    check("client/add proxy 当 URL 解析（parse 文案）",
          "first path segment in URL cannot contain colon" in str(r.get("message")), r.get("message"))
    check("client/add 失败 3 次尝试首次失败停 500ms（≈0.5s）", 0.35 <= dt <= 1.2, round(dt, 2))
    check("client/add tp=ws 忽略 proxy（还是 url.Parse(ip:port) 文案）",
          "first path segment in URL cannot contain colon" in str(post(
              "/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "ws", "salt": "s",
                                  "vkey": "vk1", "proxy": "1.2.3.4:5"}, tok).get("message")))
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "tcp", "salt": "s",
                                 "vkey": "vk1", "proxy": "socks5://127.0.0.1:1"}, tok)
    check("client/add socks5 代理拨号错误文案",
          "socks connect tcp" in str(r.get("message")) and "connection refused" in str(r.get("message")),
          r.get("message"))
    pport, got = _fake_proxy(b"HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n")
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "tcp", "salt": "s",
                                 "vkey": "vk1", "proxy": "http://127.0.0.1:%d" % pport}, tok)
    check("client/add HTTP 代理 407 文案", r.get("message") == "Proxy error 407 Proxy Authentication Required",
          r.get("message"))
    check("client/add HTTP 代理 CONNECT 报文一致",
          got[:1] == [b"CONNECT 127.0.0.1:1 HTTP/1.1\r\nHost: 127.0.0.1:1\r\n"
                      b"User-Agent: Go-http-client/1.1\r\nAuthorization: Basic Og==\r\n\r\n"], got[:1])
    pport, got = _fake_proxy(b"HTTP/1.1 500 Oops\r\nContent-Length: 0\r\n\r\n")
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "tcp", "salt": "s",
                                 "vkey": "vk1", "proxy": "http://u:p@127.0.0.1:%d" % pport}, tok)
    check("client/add HTTP 代理 500 文案（带 userinfo 发 Basic dTpw）",
          r.get("message") == "Proxy error 500 Oops" and b"Authorization: Basic dTpw" in got[0], got[:1])
    pport, got = _fake_proxy(b"HTTP/1.1 200 Connection established\r\n\r\n")
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "tcp", "salt": "s",
                                 "vkey": "vk1", "proxy": "http://127.0.0.1:%d" % pport}, tok)
    check("client/add HTTP 代理 200 后走隧道握手（EOF）", r.get("message") == "EOF", r.get("message"))
    check("client/add HTTP 代理 200 后发了握手帧", len(got) > 1 and len(got[1]) > 0, got[:2])
    pport, got = _fake_proxy(mode="socks5")
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "tcp", "salt": "s",
                                 "vkey": "vk1", "proxy": "socks5://u:p@127.0.0.1:%d" % pport}, tok)
    check("client/add socks5 带用户名密码认证", got[:2] == [b"\x05\x02\x00\x02", b"\x01\x01u\x01p"], got[:2])

    items = post("/api/client/list", {"page": 1, "pageSize": 99}, tok)["result"]["items"]
    check("client/list 的 items 是数组", isinstance(items, list))
    check("client/add 缺 tp 返回 500",
          post("/api/client/add", {"ip": "127.0.0.1", "port": 1}, tok).get("code") == 500)

    # 造一个"能拨通、会回字节"的临时服务，让 client/add 走成功分支
    smoke_salt = "smokesalt"
    smoke_key = hashlib.md5(smoke_salt.encode()).hexdigest().encode()

    def _frame(pt):
        # 第 100 轮：拨号侧（listen 客户端 → 服务端）非对称方向位是 0x80，见 dial_diff.py
        nonce = bytearray(os.urandom(12))
        nonce[0] = (nonce[0] & 0x7F) | 0x80
        ct = AESGCM(smoke_key).encrypt(bytes(nonce), pt, None)
        body = bytes(nonce) + ct
        return len(body).to_bytes(4, "little") + body

    # 假对端：做完整套「服务端主动拨号」的反向流程（第 85 轮官方时序）：
    #   收会话密钥 → 版本帧 → 收第二次会话密钥 → 报客户端密钥 md5hex(vkey) → 收 sucs
    #   → 发 "conf" → 收 01 → 发 conf+len+JSON → 收 01+16 位 VerifyKey（客户端就采纳它）
    #   → 发 "chan"（这条 chan 挂着，服务端 add 才会返回）
    # 每个 peer 有自己的 vkey 和采纳状态；服务端后续的反向拨号连接它会用采纳后的
    # VerifyKey 的 md5 当连接密钥。
    PEER_SOCKS = []
    PEER_ST = {}            # 端口 → 假对端状态（第 111 轮：pause 开关，用来断掉重拨）
    PEER_REQS = []          # ws 请求行（第 87 轮）
    PEER_MAGIC = []         # 收到的 ebpf 5 字节魔数（第 87 轮）
    WSGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

    def make_peer(vkey, ws=False):
        srv = socket.socket()
        srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        srv.bind(("127.0.0.1", 0))
        srv.listen(20)
        pport = srv.getsockname()[1]
        st = {"key": vkey, "reg": False, "n": 0, "pause": False}
        PEER_ST[pport] = st

        def handle(c):
            try:
                c.settimeout(0.25)
                if ws:
                    # 第 87 轮：ws 端点先做一次 WebSocket 握手（101 之后直接是 core 帧）
                    c.settimeout(2.0)
                    req = b""
                    while b"\r\n\r\n" not in req:
                        d = c.recv(4096)
                        if not d:
                            return
                        req += d
                    PEER_REQS.append(req.split(b"\r\n")[0].decode())
                    hdrs = {}
                    for line in req.decode(errors="replace").split("\r\n")[1:]:
                        if ":" in line:
                            k, v = line.split(":", 1)
                            hdrs[k.strip().lower()] = v.strip()
                    acc = base64.b64encode(hashlib.sha1(
                        (hdrs.get("sec-websocket-key", "") + WSGUID).encode()).digest()).decode()
                    c.sendall(("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n"
                               "Connection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n" % acc).encode())
                    c.settimeout(0.25)
                ver = b"\x05\x00\x00\x004.9.3"
                stage = 0
                buf = b""
                first = True
                t0 = time.time()
                while time.time() - t0 < 60:
                    if stage == 0:
                        # 拨号方先发会话密钥，版本帧要一直重发到它回话
                        try:
                            c.sendall(_frame(ver) + _frame(ver))
                        except OSError:
                            break
                    try:
                        chunk = c.recv(65536)
                    except socket.timeout:
                        if stage >= 5:
                            continue
                        continue
                    if not chunk:
                        break
                    if first:
                        first = False
                        if chunk[:5] == b"f2\x87\x88\x99":
                            # 第 87 轮：ebpf=true 的「标记连接」——tcp 连上写这 5 个字节就关
                            PEER_MAGIC.append(1)
                            return
                    buf += chunk
                    while len(buf) >= 4:
                        n = int.from_bytes(buf[:4], "little")
                        if len(buf) < 4 + n:
                            break
                        body = buf[4:4 + n]
                        buf = buf[4 + n:]
                        try:
                            pt = AESGCM(smoke_key).decrypt(body[:12], body[12:], None)
                        except Exception:
                            continue
                        if stage == 0 and len(pt) == 32:      # 会话密钥
                            stage = 1
                            c.sendall(_frame(hashlib.md5(st["key"].encode()).hexdigest().encode()))
                            continue
                        if stage == 1 and pt == b"vkey":      # 第 85 轮：vkey 不符官方回 "vkey"
                            return
                        if stage == 1 and pt == b"sucs":
                            # 第 86 轮：照真客户端的样子——**第一条拨号连接**做 conf 登记
                            # （拿到下发的 VerifyKey 后服务端把这连接关掉），之后的
                            # 连接各发一个角色："main" 一次，然后 "chan" 挂着。
                            # 之前是拿完 key 就在同一条连接上发 "chan"，而服务端登记完
                            # 就会关掉那条 conf 连接（VSCONFCLOSE），所以 chan 永远挂不上，
                            # add 每次都要等 WaitChan 6s 超时。
                            if not st["reg"]:
                                stage = 2
                                c.sendall(_frame(b"conf"))
                            else:
                                st["n"] += 1
                                stage = 5
                                c.sendall(_frame(b"main" if st["n"] == 1 else b"chan"))
                            continue
                        if stage == 2 and pt == b"\x01":
                            js = json.dumps({"HostName": "smokehost", "UserName": "root", "OsName": "linux",
                                             "LocalIP": "127.0.0.1", "ProcessName": "smoke", "Tp": "tcp"}).encode()
                            c.sendall(_frame(b"conf" + len(js).to_bytes(4, "little") + js))
                            stage = 3
                            continue
                        if stage == 3 and pt == b"\x01":
                            stage = 4
                            continue
                        if stage == 4:
                            if len(pt) == 16:
                                st["key"] = pt.decode(errors="replace")   # 采纳下发的 VerifyKey
                                st["reg"] = True
                            stage = 5     # conf 连接到此为止（服务端会关它）
                            continue
            except Exception:
                pass
            finally:
                c.close()

        def serve():
            end = time.time() + 180
            while time.time() < end:
                try:
                    c, _ = srv.accept()
                except OSError:
                    return
                if st.get("pause"):
                    # 第 111 轮：暂停接受（拨上来就掐掉），用来观察"掉线后等下一拍才摘"
                    try:
                        c.close()
                    except Exception:
                        pass
                    continue
                PEER_SOCKS.append(c)
                threading.Thread(target=handle, args=(c,), daemon=True).start()

        threading.Thread(target=serve, daemon=True).start()
        return pport

    cport = make_peer("smoke-vkey")
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": cport, "tp": "tcp", "remark": "smoke",
                                 "salt": smoke_salt, "vkey": "smoke-vkey"}, tok)
    check("client/add 反向 conf 握手成功", r.get("code") == 0, r)
    # 第 85 轮：host 非空覆盖 ip:port 当拨号目标（官方实测）
    cport2 = make_peer("smoke-vkey2")
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": 1, "host": "127.0.0.1:%d" % cport2,
                                 "tp": "tcp", "salt": smoke_salt, "vkey": "smoke-vkey2"}, tok)
    check("client/add host 覆盖 ip:port", r.get("code") == 0, r)
    # 第 85 轮：vkey 和客户端报的密钥对不上 → 官方回一帧 "vkey" 并失败
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": cport2, "tp": "tcp",
                                 "salt": smoke_salt, "vkey": "wrong-vkey"}, tok)
    check("client/add vkey 不符回错误", r.get("code") != 0, r)
    # 第 84 轮对齐的失败路径：tp=ws 把 ip:port 丢进 url.Parse；其它未知 tp → 500
    check("client/add tp=ws → url.Parse 文案",
          "first path segment in URL cannot contain colon" in
          str(post("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "ws", "remark": "smoke"}, tok).get("message")))
    st = post("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "wss", "remark": "smoke"}, tok)
    check("client/add 未知 tp → 500", st.get("code") == 500, st)
    items = all_clients()
    newest = max(items, key=lambda x: x["Id"]) if items else {}
    cid = str(newest.get("Id", ""))
    check("client/add 后能在列表里查到", cid != "", items[:1])
    check("client/add 回的 VerifyKey 是 16 位随机串", len(newest.get("VerifyKey", "")) == 16, newest.get("VerifyKey"))
    # 第 87 轮：tp=ws 的 add 要过 WebSocket 握手（101 之后直接说 core 帧）
    wport = make_peer("ws-vkey", ws=True)
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "ws", "salt": smoke_salt,
                                 "vkey": "ws-vkey", "host": "ws://127.0.0.1:%d/ws" % wport}, tok)
    check("client/add tp=ws 过 WebSocket 握手成功", r.get("code") == 0, r)
    check("client/add tp=ws 的 Upgrade 请求行", PEER_REQS[:1] == ["GET /ws HTTP/1.1"], PEER_REQS[:2])
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "ws", "salt": smoke_salt,
                                 "vkey": "ws-vkey", "host": "ws://127.0.0.1:1/ws"}, tok)
    check("client/add tp=ws 拒连文案",
          r.get("message") == "dial tcp 127.0.0.1:1: connect: connection refused", r.get("message"))
    # 第 87 轮：ebpf=true —— tcp 先拨一条写 5 字节 66 32 87 88 99 的标记连接；
    # ws 先拨一条路径 + "/WhO9" 的；然后都睡 500ms 再正常拨。
    eport = make_peer("ebpf-vkey")
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": eport, "tp": "tcp", "salt": smoke_salt,
                                 "vkey": "ebpf-vkey", "ebpf": True}, tok)
    check("client/add ebpf=true 先发 5 字节标记", r.get("code") == 0 and len(PEER_MAGIC) > 0,
          (r, len(PEER_MAGIC)))
    wport2 = make_peer("ws-ebpf-vkey", ws=True)
    PEER_REQS.clear()
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "ws", "salt": smoke_salt,
                                 "vkey": "ws-ebpf-vkey", "ebpf": True,
                                 "host": "ws://127.0.0.1:%d/ws" % wport2}, tok)
    check("client/add ws+ebpf 先走 /ws/WhO9 再走 /ws",
          r.get("code") == 0 and PEER_REQS[:2] == ["GET /ws/WhO9 HTTP/1.1", "GET /ws HTTP/1.1"],
          (r, PEER_REQS[:3]))
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "ws", "salt": smoke_salt,
                                 "vkey": "ws-ebpf-vkey", "ebpf": True}, tok)
    check("client/add ws+ebpf 解析失败文案带 /WhO9",
          'parse "127.0.0.1:1/WhO9"' in str(r.get("message")), r.get("message"))
    r = post("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "ws", "salt": smoke_salt,
                                 "vkey": "ws-ebpf-vkey", "ebpf": True,
                                 "host": "ws://127.0.0.1:1/ws"}, tok)
    check("client/add ws+ebpf 拨号失败 → 500 空 body", r.get("code") == 500, r)

    check("client/add 后客户端在线（反向拨到 chan）", newest.get("IsConnect") is True,
          (newest.get("Id"), newest.get("Tp"), newest.get("IsConnect"), len(items)))
    # 第 86 轮：在线态是**现算**的（`IsConnect` / dashboard 的 clientOnlineCount 都是
    # 看有没有活会话）——把反向连接的 socket 全掐掉，`/client/list` 立刻变 False。
    # 第 111 轮：先把假对端的重拨掐掉（pause），否则 1s 内又拨上线、看不见 False。
    for _ps in PEER_ST.values():
        _ps["pause"] = True
    for _s in list(PEER_SOCKS):
        # 光 close() 不一定能让对端线程里阻塞的 recv 醒来（fd 关了但 syscall 还挂在
        # 原来那个 file description 上），先 shutdown 一下对端才一定会看到 EOF。
        try:
            _s.shutdown(socket.SHUT_RDWR)
        except Exception:
            pass
        try:
            _s.close()
        except Exception:
            pass
    # 第 111 轮（官方实测）：在线表由 10s 刻度（BruEKiL.Ping）维护——连接断了要等
    # 下一拍才摘（tcp 场景实测 kill 后 0~10s 内某个固定相位变 False；kcp 静默客户端
    # 是 3 拍 ≈30s）。所以这里等最多 11s，而不是原来的 4s。
    off = False
    for _ in range(110):
        row = next((x for x in all_clients() if x["Id"] == int(cid)), None)
        if row and row.get("IsConnect") is False:
            off = True
            break
        time.sleep(0.1)
    check("client/list IsConnect 掉线后等到 10s 刻度（≤10s）才变 False", off, row)
    for _ps in PEER_ST.values():
        _ps["pause"] = False            # 放开，让反向拨号循环把它重新拨上线
    back = False
    for _ in range(60):
        row = next((x for x in all_clients() if x["Id"] == int(cid)), None)
        if row and row.get("IsConnect") is True:
            back = True
            break
        time.sleep(0.2)
    check("反向拨号循环把客户端重新拨上线", back, row)

    tport = free_port()
    check("tunnel/add 未找到客户端",
          post("/api/tunnel/add", {"ClientId": 999999, "Mode": "socks5", "Port": tport}, tok).get("message")
          == "未找到客户端")
    check("tunnel/add 端口越界文案",
          post("/api/tunnel/add", {"ClientId": int(cid or 1), "Mode": "socks5", "Port": 70000}, tok).get("message")
          .startswith("The port cannot be opened"))
    r = post("/api/tunnel/add", {"ClientId": int(cid or 1), "Mode": "socks5", "Port": tport, "Remark": "smoke"}, tok)
    check("tunnel/add", r.get("code") == 0, r)
    tl = post("/api/tunnel/list", {"page": 1, "pageSize": 99}, tok)["result"]["items"] or []
    check("tunnel/add 后 RunStatus=true", any(t["RunStatus"] for t in tl), tl[:1])

    print("== 载荷下载（体积 + 魔数）")
    cases = [
        ("stage", "linux_amd64", b"\x7fELF", 9000, 12000),
        ("stage", "windows_amd64.exe", b"MZ", 3000, 5000),
        ("stageless", "linux_arm64", b"\x7fELF", 7000000, 8000000),
        ("shellcode", "windows_i386.c", b"#include", 5000, 8000),
        ("dll", "windows_amd64.dll", b"MZ", 7000000, 8000000),
    ]
    for kind, arch, magic, lo, hi in cases:
        st, body = get("/api/download/%s?arch=%s&id=%d" % (kind, arch, lid), tok)
        check("%s %s (%d B)" % (kind, arch, len(body)),
              st == 200 and body.startswith(magic) and lo <= len(body) <= hi, body[:40])
    st, body = get("/api/download/listen?host=1.2.3.4&port=80&tp=tcp&vkey=v&salt=s&arch=linux_arm64", tok)
    check("listen linux_arm64 (%d B)" % len(body), st == 200 and body.startswith(b"\x7fELF") and len(body) > 7000000)
    st, body = get("/api/download/dll?arch=loader", tok)
    check("dll?arch=loader 是 dllLoader.go", b"syscall.MustLoadDLL" in body, body[:40])
    post("/api/listener/add", {"Mode": "kcp", "ListenAddr": "0.0.0.0:18804",
                               "ConnectAddr": "10.20.30.40:18804", "Vkey": "smoke-vkey-000002",
                               "Remark": "smoke-kcp"}, tok)
    kitems = post("/api/listener/list", {"page": 1, "pageSize": 99}, tok)["result"]["items"]
    kid = [i["Id"] for i in kitems if i["Remark"] == "smoke-kcp"][0]
    check("stage 拒绝 kcp",
          json.loads(get("/api/download/stage?arch=linux_amd64&id=%d" % kid, tok)[1])["message"]
          == "Stage support TCP/WS only")
    check("缺失 id 回 id is null",
          json.loads(get("/api/download/stage?arch=linux_amd64", tok)[1])["message"] == "id is null")
    check("不存在的模板回 file does not exist",
          "file does not exist" in json.loads(
              get("/api/download/stage?arch=windows_amd64&id=%d" % lid, tok)[1])["message"])

    print("== 静态资源")
    st, body = get("/assets/vr0UQxwYG.js")
    check("前端 chunk 可取", st == 200 and len(body) > 100000)
    st, body = get("/index.html")
    check("/index.html 或 basic 认证 401", st in (200, 401), st)
    st, _ = get("/download/index")
    check("SPA 页面路径 404（hash 路由）", st in (404, 401), st)
    st, body = get("/api/download/nosuchkind")
    check("未注册 API 404 空 body", st == 404 and body == b"", (st, body[:20]))
    st, _ = get("/")
    check("/ 重定向或 401", st in (302, 401), st)

    print("== 清理")
    post("/api/listener/del", {"id": lid}, tok)
    # smoke-kcp / smoke-dup 这些也是自己造的，收尾一起删，否则紧跟着跑
    # routes_diff（比 listener/list 的 total）会多一行。
    for i in post("/api/listener/list", {"page": 1, "pageSize": 99}, tok)["result"]["items"] or []:
        if (i.get("Remark") or "").startswith("smoke") and i.get("Id"):
            post("/api/listener/del", {"id": i["Id"]}, tok)
    for t in tl:
        if t.get("Remark") == "smoke":
            post("/api/tunnel/del", {"id": t["Id"]}, tok)
    # add 是不读 remark 的（第 85 轮），所以按"跑之前没有的 Id"来收尾
    items = all_clients()
    ids = [i["Id"] for i in items if i["Id"] not in before_ids or i.get("Remark") == "smoke"]
    if ids:
        post("/api/client/dellist", {"id": ids}, tok)
    check("清理后监听器已删",
          all(i["Id"] != lid for i in (post("/api/listener/list", {"page": 1, "pageSize": 99}, tok)["result"]["items"] or [])))
    return summary()


def summary():
    print("\n合计: PASS=%d FAIL=%d" % (ok, fail))
    if fail:
        print("失败项: " + ", ".join(failures))
    return 1 if fail else 0


if __name__ == "__main__":
    sys.exit(main())
