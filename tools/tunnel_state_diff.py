#!/usr/bin/env python3
"""tunnel_state_diff.py —— 隧道运行态：绑定地址/RunStatus/dashboard 计数/启停日志（第 129 轮，PLAN 1.4）。

第 129 轮用官方 8083 逐项量出来的（之前 rebuild 有一堆对不上）：

  1. **绑定地址**：隧道监听绑的是 `ServerIp + ":" + port`（ServerIp 空才绑所有网卡）。
     `ServerIp="1.2.3.4"`（本机没有的 IP）→ add 仍回 add success，但 net.Listen 失败
     → RunStatus=false；`127.0.0.1` 只在本机回环上能连。
  2. **add**：插库 → 立刻起任务（日志 `tunnel task <remark> start mode：<mode> port <port>`；
     绑失败再打 `clientId <cid> taskId <id> start error <err>`），**接口照样成功**。
  3. **start**：先做一次端口探测（`net.Listen(":port")` 再关）：
       探测失败 → 打 `taskId <id> start error port <port> open failed`，回 start success，
       DB 写 (Status=1,RunStatus=1)；探测通过 → 起任务（打 tunnel task 行，失败打
       clientId 行），DB 写 (1,0)，回 start success。
     也就是 **start 永远只可能回 "start success" / "start error"（id 不存在）**，
     端口问题不会让 start 失败。
  4. **stop**：只有真在跑才成功：关端口 + 打 `stop server id <id>` + DB (0,1) + stop success；
     没在跑（已经停了 / 从没绑起来）→ `stop error`（不打日志、不动库）。
  5. **del**：只有在跑才打 `stop server id <id>`，停着的静默删；都回 delete success。
  6. **edit**：关旧端口（在跑就打 stop server id）→ 整行覆盖 → 重新起任务（打 tunnel task，
     失败打 clientId 行），所以 edit 之后 RunStatus 由绑定成败决定。
  7. **dashboard tcpC/udpCount/socks5Count** 是**库行数**（SELECT count WHERE Mode=?）：
     add +1、edit 改 Mode 会挪、del -1、stop 不减；小写精确匹配（无效模式 `TCP` 留下的
     行不算）；http 模式不计进 httpProxyCount（恒 0）。
  8. **accept 期日志**：
       tcp/http 且客户端不在线 → `get connection from client id <cid>  error the client <cid> is not connect`
       socks5 协商读失败（客户端连上就关）→ `negotiation err EOF`
       udp 新来源 → `New udp connection,client <cid>,remote address <ip:port>`
  9. `health*`：官方 list 只有 10 个键（无 Health/健康检查字段），add/edit 里传
     HealthCheck*/HttpHealthUrl/HealthRemoveArr/NoStore 都被忽略（库里仍是 0/空）。

工具对两侧各跑同一串操作，比：接口响应原文、tunnel/list 关键字段、dashboard 计数值、
以及日志区段（只取上面这些相关行；时间戳/ANSI/端口/id 归一）。

用法（容器内，run.sh 起好环境后）：
    cd /w/rebuild && python3 tools/tunnel_state_diff.py
"""
import http.client
import json
import os
import re
import socket
import sys
import time

ORIG = os.environ.get("VS_ORIG", "http://127.0.0.1:8083")
NEW = os.environ.get("VS_NEW", "http://127.0.0.1:18084")
LOG_ORIG = os.environ.get("VS_LOG_ORIG", "/tmp/orig.log")
LOG_NEW = os.environ.get("VS_LOG_NEW", "/tmp/rv.log")
USER, PASS = "admin", "qwe123qwe"

ok = fail = 0
DASH_KEYS = ("tcpC", "udpCount", "socks5Count", "httpProxyCount", "tcpCount",
             "p2pCount", "udp", "ip", "icmp", "inletFlowCount", "exportFlowCount")


def cmp(tag, a, b):
    global ok, fail
    if a == b:
        ok += 1
    else:
        fail += 1
        print("  DIFF %s\n       orig=%r\n       new =%r" % (tag, a, b))


def free_port():
    s = socket.socket()
    s.bind(("0.0.0.0", 0))
    p = s.getsockname()[1]
    s.close()
    return p


class Side:
    def __init__(self, base, logpath, name):
        h = base.split("://", 1)[1]
        self.host, self.port = h.split(":")
        self.port = int(self.port)
        self.log = logpath
        self.name = name
        self.tok = ""
        self.cid = 0
        self.ports = []  # 归一用

    def api(self, path, obj=None):
        c = http.client.HTTPConnection(self.host, self.port, timeout=30)
        bd = json.dumps(obj or {}).encode()
        c.request("POST", path, body=bd,
                  headers={"token": self.tok, "Content-Type": "application/json"})
        r = c.getresponse()
        body = r.read()
        c.close()
        try:
            return json.loads(body or b"{}"), body
        except Exception:  # noqa: BLE001
            return {"_raw": body.decode("latin1")}, body

    def login(self):
        self.tok = self.api("/api/login", {"username": USER, "password": PASS})[0]["result"]["token"]
        items = self.api("/api/client/list", {"page": 1, "pageSize": 5})[0]["result"]["items"]
        self.cid = max([x["Id"] for x in items if not x.get("IsConnect")] or [items[0]["Id"]])

    def marker(self):
        try:
            return os.path.getsize(self.log)
        except OSError:
            return 0

    def log_since(self, off, id_port_map=None):
        try:
            with open(self.log, "rb") as f:
                f.seek(off)
                data = f.read().decode("utf-8", "replace")
        except OSError:
            return []
        data = re.sub(r"\x1b\[[0-9;]*m", "", data)
        out = []
        for ln in data.splitlines():
            m = re.match(r"^\d{4}/\d\d/\d\d \d\d:\d\d:\d\d\.\d+ (\[\w\])  ?(.*)$", ln)
            if not m:
                continue
            lv, msg = m.group(1), m.group(2)
            if not re.search(r"tunnel task|start error|stop server|get connection|"
                             r"negotiation|New udp", msg):
                continue
            for p in self.ports:
                msg = msg.replace(str(p), "<P>")
            msg = re.sub(r"remote address 127\.0\.0\.1:\d+", "remote address 127.0.0.1:<RP>", msg)
            out.append((lv, msg))
        return out

    def tamp(self, remark):
        r, _ = self.api("/api/tunnel/list", {"page": 1, "pageSize": 200})
        items = (r.get("result") or {}).get("items") or []
        rows = [x for x in items if x.get("Remark") == remark]
        return rows

    def rowinfo(self, remark):
        rows = self.tamp(remark)
        if not rows:
            return None
        r = max(rows, key=lambda x: x["Id"])
        return (r["Id"], r["Mode"], r["Port"], r["RunStatus"], r["IsConnect"], r["Target"])

    def dash(self):
        r, _ = self.api("/api/dashboard/info", {})
        d = r["result"]
        return tuple(d.get(k) for k in DASH_KEYS)

    def del_remark(self, remark):
        for r in self.tamp(remark):
            self.api("/api/tunnel/del", {"id": r["Id"]})


def norm_ports(v, side):
    """把该侧自己挑的端口号归一成 <P>（两侧端口必然不同）。"""
    ports = sorted({str(p) for p in side.ports}, key=len, reverse=True)

    def one(x):
        if isinstance(x, str):
            for p in ports:
                x = x.replace(p, "<P>")
            return x
        if isinstance(x, bool):
            return x
        if isinstance(x, int) and str(x) in ports:
            return "<P>"
        if isinstance(x, (list, tuple)):
            return type(x)(one(y) for y in x)
        if isinstance(x, dict):
            return {k: one(y) for k, y in x.items()}
        return x
    return one(v)


def connect(port, host="127.0.0.1", send=None, wait=0.12):
    try:
        s = socket.create_connection((host, port), timeout=2)
        if send:
            s.sendall(send)
        time.sleep(wait)
        s.close()
        return True
    except Exception:  # noqa: BLE001
        return False


def main():
    so = Side(ORIG, LOG_ORIG, "orig")
    sn = Side(NEW, LOG_NEW, "new")
    so.login()
    sn.login()
    for s in (so, sn):
        for rem in ("tk-", "td-"):
            for r in (s.tamp(rem) if False else []):
                pass

    def step(tag, fn, norm_extra=None):
        """两侧各执行 fn(side)，比 fn 的返回值 + 期间打的日志。"""
        mo, mn = so.marker(), sn.marker()
        res = []
        for s in (so, sn):
            res.append(fn(s))
        time.sleep(0.45)
        lo = so.log_since(mo)
        ln = sn.log_since(mn)
        if norm_extra:
            lo = [norm_extra(x) for x in lo]
            ln = [norm_extra(x) for x in ln]
        cmp(tag + " api", norm_ports(res[0], so), norm_ports(res[1], sn))
        cmp(tag + " log", lo, ln)

    def cleanup(s):
        s.del_remark("tk-a")
        s.del_remark("tk-b")
        s.del_remark("td-x")

    for s in (so, sn):
        cleanup(s)

    # ---------- 场景 A：tcp 隧道全生命周期 ----------
    pa = {}

    def s_add(s):
        p = free_port()
        pa[s.name] = p
        s.ports.append(p)
        r, raw = s.api("/api/tunnel/add", {"Remark": "tk-a", "Mode": "tcp", "ClientId": s.cid,
                                           "Port": p, "Target": "127.0.0.1:80"})
        return raw.decode(), s.rowinfo("tk-a"), s.dash()
    step("A add tcp", s_add)

    step("A stop", lambda s: (s.api("/api/tunnel/stop", {"id": s.rowinfo("tk-a")[0]})[1].decode(),
                              s.rowinfo("tk-a"), s.dash()))
    step("A stop again", lambda s: (s.api("/api/tunnel/stop", {"id": s.rowinfo("tk-a")[0]})[1].decode(),
                                     s.rowinfo("tk-a"), s.dash()))
    step("A start", lambda s: (s.api("/api/tunnel/start", {"id": s.rowinfo("tk-a")[0]})[1].decode(),
                               s.rowinfo("tk-a"), s.dash()))
    # 重新按 id 操作前先缓存 id（两侧必须一样，否则后面全乱）
    ido, idn = so.rowinfo("tk-a")[0], sn.rowinfo("tk-a")[0]
    cmp("A tunnel id 对齐", ido, idn)
    step("A start running", lambda s: (s.api("/api/tunnel/start", {"id": s.rowinfo("tk-a")[0]})[1].decode(),
                                       s.rowinfo("tk-a"), s.dash()))
    step("A accept offline tcp", lambda s: (connect(pa[s.name]), s.rowinfo("tk-a"), s.dash()))

    # edit：同端口（在跑）→ 关旧+重起
    ida = {"orig": ido, "new": idn}

    def s_edit_same(s):
        r, raw = s.api("/api/tunnel/edit", {"Id": ida[s.name], "Mode": "tcp",
                                            "ClientId": s.cid, "Port": pa[s.name],
                                            "Target": "127.0.0.1:81"})
        rows = [x for x in ((s.api("/api/tunnel/list", {"page": 1, "pageSize": 200})[0].get("result") or {}).get("items") or []) if x["Id"] == ida[s.name]]
        return raw.decode(), rows and {k: rows[0][k] for k in sorted(rows[0])}, s.dash()
    step("A edit running same port", s_edit_same)

    # stop → edit 新端口（停着）→ 应该重新起来并监听
    step("A stop2", lambda s: s.api("/api/tunnel/stop", {"id": ida[s.name]})[1].decode())

    def s_edit_stopped(s):
        p2 = free_port()
        pa[s.name + "2"] = p2
        s.ports.append(p2)
        r, raw = s.api("/api/tunnel/edit", {"Id": ida[s.name], "Mode": "tcp",
                                            "ClientId": s.cid, "Port": p2,
                                            "Target": "127.0.0.1:82"})
        rows = [x for x in ((s.api("/api/tunnel/list", {"page": 1, "pageSize": 200})[0].get("result") or {}).get("items") or []) if x["Id"] == ida[s.name]]
        return raw.decode(), rows and {k: rows[0][k] for k in sorted(rows[0])}, s.dash(), connect(p2)
    step("A edit stopped new port", s_edit_stopped)

    step("A del running", lambda s: (s.api("/api/tunnel/del", {"id": ida[s.name]})[1].decode(),
                                     s.rowinfo("tk-a"), s.dash()))

    # ---------- 场景 B：绑定地址（ServerIp） ----------
    def b_add(ip):
        def fn(s):
            p = free_port()
            pa[s.name + ip] = p
            s.ports.append(p)
            r, raw = s.api("/api/tunnel/add", {"Remark": "tk-b", "Mode": "tcp", "ClientId": s.cid,
                                               "Port": p, "ServerIp": ip,
                                               "Target": "127.0.0.1:80"})
            return (raw.decode(), s.rowinfo("tk-b"), s.dash(),
                    connect(p, "127.0.0.1"))
        return fn

    step("B add ServerIp=127.0.0.1", b_add("127.0.0.1"))
    step("B stop", lambda s: s.api("/api/tunnel/stop", {"id": s.rowinfo("tk-b")[0]})[1].decode())
    step("B del", lambda s: s.api("/api/tunnel/del", {"id": s.rowinfo("tk-b")[0]})[1].decode())

    def b_add_bad(s):
        p = free_port()
        pa[s.name + "bad"] = p
        s.ports.append(p)
        r, raw = s.api("/api/tunnel/add", {"Remark": "tk-b", "Mode": "tcp", "ClientId": s.cid,
                                           "Port": p, "ServerIp": "1.2.3.4",
                                           "Target": "127.0.0.1:80"})
        return raw.decode(), s.rowinfo("tk-b"), s.dash()
    step("B add ServerIp=1.2.3.4", b_add_bad)
    step("B stop failed-bind", lambda s: (s.api("/api/tunnel/stop", {"id": s.rowinfo("tk-b")[0]})[1].decode(),
                                          s.rowinfo("tk-b")))
    step("B start invalid ip", lambda s: (s.api("/api/tunnel/start", {"id": s.rowinfo("tk-b")[0]})[1].decode(),
                                          s.rowinfo("tk-b"), s.dash()))
    step("B stop invalid ip", lambda s: s.api("/api/tunnel/stop", {"id": s.rowinfo("tk-b")[0]})[1].decode())
    step("B del invalid", lambda s: (s.api("/api/tunnel/del", {"id": s.rowinfo("tk-b")[0]})[1].decode(),
                                     s.rowinfo("tk-b"), s.dash()))

    # ---------- 场景 C：模式差异（socks5 / http / udp）+ accept 日志 ----------
    def c_cycle(mode, remark, data=None, wait=0.15):
        def add(s):
            p = free_port()
            pa[s.name + remark] = p
            s.ports.append(p)
            r, raw = s.api("/api/tunnel/add", {"Remark": remark, "Mode": mode, "ClientId": s.cid,
                                               "Port": p, "Target": "127.0.0.1:80"})
            return raw.decode(), s.rowinfo(remark), s.dash()
        step("C %s add" % mode, add)

        def acc(s):
            p = pa[s.name + remark]
            if mode == "udp":
                u = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
                u.sendto(data or b"hello", ("127.0.0.1", p))
                time.sleep(wait)
                u.close()
                return "udp"
            return connect(p, send=data, wait=wait)
        step("C %s accept" % mode, acc)
        step("C %s start running" % mode,
             lambda s: (s.api("/api/tunnel/start", {"id": s.rowinfo(remark)[0]})[1].decode(),
                        s.rowinfo(remark), s.dash()))
        step("C %s stop" % mode,
             lambda s: (s.api("/api/tunnel/stop", {"id": s.rowinfo(remark)[0]})[1].decode(),
                        s.rowinfo(remark), s.dash()))
        step("C %s del" % mode,
             lambda s: (s.api("/api/tunnel/del", {"id": s.rowinfo(remark)[0]})[1].decode(),
                        s.rowinfo(remark), s.dash()))

    c_cycle("socks5", "tk-s5", wait=0.15)
    c_cycle("socks5", "tk-s5b", data=b"\x05\x01\x00", wait=0.15)  # 正常的 socks5 问候 → 客户端不在线
    c_cycle("http", "tk-ht", data=b"GET / HTTP/1.1\r\nHost: x\r\n\r\n")
    c_cycle("udp", "tk-ud", data=b"hello-udp")

    # http 连上就关（协商读 EOF）
    def c_http_eof(s):
        p = free_port()
        pa[s.name + "heof"] = p
        s.ports.append(p)
        s.api("/api/tunnel/add", {"Remark": "tk-eof", "Mode": "http", "ClientId": s.cid,
                                  "Port": p, "Target": "127.0.0.1:80"})
        return connect(p, wait=0.15), s.rowinfo("tk-eof")
    step("C http connect-close", c_http_eof)
    step("C http eof del", lambda s: (s.api("/api/tunnel/del", {"id": s.rowinfo("tk-eof")[0]})[1].decode(),
                                      s.rowinfo("tk-eof"), s.dash()))

    # ---------- 场景 D：dashboard 计数 = 库行数（edit 挪 / del 减 / 无效模式不算 / http 不算） ----------
    def d_add(mode, remark, tag):
        def fn(s):
            p = free_port()
            s.ports.append(p)
            r, raw = s.api("/api/tunnel/add", {"Remark": remark, "Mode": mode, "ClientId": s.cid,
                                               "Port": p, "Target": "127.0.0.1:80"})
            return raw.decode(), s.dash()
        step("D add %s" % tag, fn)

    d_add("tcp", "td-x", "tcp")
    d_add("udp", "td-y", "udp")
    d_add("socks5", "td-z", "socks5")
    d_add("http", "td-h", "http")
    d_add("TCP", "td-bad", "invalid TCP")

    def d_edit(s):
        np = free_port()
        s.ports.append(np)
        r, raw = s.api("/api/tunnel/edit", {"Id": s.rowinfo("td-x")[0], "Remark": "td-x",
                                            "Mode": "socks5",
                                            "ClientId": s.cid, "Port": np,
                                            "Target": "127.0.0.1:80"})
        return raw.decode(), s.dash()
    step("D edit tcp->socks5", d_edit)
    for rem, tag in (("td-x", "x"), ("td-y", "y"), ("td-z", "z"), ("td-h", "h"), ("td-bad", "bad")):
        step("D del %s" % tag, lambda s, rem=rem: (
            s.api("/api/tunnel/del", {"id": s.rowinfo(rem)[0]})[1].decode(), s.dash()))
        if tag == "bad":
            # 无效模式的行没有 Remark 对齐问题，直接按 remark 删即可（上面 rowinfo 能查到）
            pass

    # ---------- 场景 E：health* 字段（list 只 10 键，add/edit 传健康检查参数被忽略） ----------
    def e_add(s):
        p = free_port()
        pa[s.name + "h"] = p
        s.ports.append(p)
        r, raw = s.api("/api/tunnel/add", {
            "Remark": "tk-h", "Mode": "tcp", "ClientId": s.cid, "Port": p, "Target": "127.0.0.1:80",
            "NoStore": True, "HealthCheckType": "http", "HealthCheckTarget": "tgt",
            "HealthCheckTimeout": 3, "HealthMaxFail": 2, "HealthCheckInterval": 5,
            "HttpHealthUrl": "http://x/", "HealthRemoveArr": ["a", "b"]})
        rows = s.tamp("tk-h")
        keys = sorted(rows[0].keys()) if rows else []
        # 过滤掉 Id 后逐字段比（值里只有 RunStatus 等运行态，两侧应一致）
        return raw.decode(), rows[0] if rows else None, keys
    step("E add with health fields", e_add)
    step("E del health row", lambda s: s.api("/api/tunnel/del", {"id": s.rowinfo("tk-h")[0]})[1].decode())

    for s in (so, sn):
        cleanup(s)

    # 收尾：dashboard 计数应回到 0（相对基准）
    cmp("dashboard 收尾一致", so.dash(), sn.dash())
    print("合计 %d 项: SAME=%d DIFF=%d" % (ok + fail, ok, fail))
    return 1 if fail else 0


if __name__ == "__main__":
    sys.exit(main())
