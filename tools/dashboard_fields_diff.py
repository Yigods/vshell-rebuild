#!/usr/bin/env python3
"""dashboard_fields_diff.py —— /api/dashboard/info 字段清单 + 环境值归一（第 129 轮，PLAN 1.3）。

背景：官方只有 `/api/dashboard/info`（`/api/health*` 之类根本没注册，随便打几个探针
确认一下 404 形状一致就行）。dashboard 的 40 个字段里有一半是宿主/进程采样：
  - cpu / disk / load / io_recv / io_send / swap_mem / virtual_mem：宿主实时值，
    两侧采样时刻不同（cpu 非阻塞采样第一次恒 0）→ 只比类型与量纲（数值）；
  - web_port：两侧监听端口不同（8083 / 18084）→ 归一成 "<PORT>"；
其余字段（计数、授权、配置、tcp 连接数、tunnel 模式计数…）逐字节比。

为了把"计数类"字段也测到，工具会在两侧做同一组状态变更（client/add、listener/add
+start、tunnel/add+start、setting 改日志级别）后再比一轮，跑完清理。

用法（容器内，run.sh 起好环境后）：
    cd /w/rebuild && python3 tools/dashboard_fields_diff.py
"""
import http.client
import json
import os
import sys
import urllib.parse as up

ORIG = os.environ.get("VS_ORIG", "http://127.0.0.1:8083")
NEW = os.environ.get("VS_NEW", "http://127.0.0.1:18084")
USER, PASS = "admin", "qwe123qwe"

ENV_NUM = {"cpu", "disk", "load", "io_recv", "io_send", "swap_mem", "virtual_mem",
           "cpu_usage", "mem_usage"}

ok = fail = 0


def cmp(tag, a, b):
    global ok, fail
    if a == b:
        ok += 1
    else:
        fail += 1
        print("  DIFF %s\n       orig=%r\n       new =%r" % (tag, a, b))


class C:
    def __init__(self, base):
        h = base.split("://", 1)[1]
        self.host, self.port = h.split(":")

    def raw(self, method, path, headers=None, body=None):
        c = http.client.HTTPConnection(self.host, int(self.port), timeout=30)
        c.request(method, path, body=body, headers=headers or {})
        r = c.getresponse()
        data = r.read()
        hs = [(k.lower(), v) for k, v in r.getheaders() if k.lower() not in ("date", "content-length")]
        hs.sort()
        c.close()
        return r.status, hs, data

    def post(self, path, obj, tok):
        bd = json.dumps(obj or {}).encode()
        return self.raw("POST", path, {"token": tok, "Content-Type": "application/json",
                                       "Content-Length": str(len(bd))}, bd)

    def api(self, path, obj, tok):
        st, hs, b = self.post(path, obj, tok)
        try:
            return json.loads(b or b"{}")
        except Exception:  # noqa: BLE001
            return {}

    def login(self):
        st, hs, b = self.raw("POST", "/api/login",
                             {"Content-Type": "application/json"},
                             json.dumps({"username": USER, "password": PASS}).encode())
        return json.loads(b)["result"]["token"]


def jtype(v):
    if v is None:
        return "null"
    if isinstance(v, bool):
        return "bool"
    if isinstance(v, (int, float)):
        return "number"
    if isinstance(v, str):
        return "string"
    if isinstance(v, list):
        return "array"
    if isinstance(v, dict):
        return "object"
    return type(v).__name__


def norm_result(res, env_numbers=True):
    out = {}
    for k, v in res.items():
        if k == "web_port":
            out[k] = "<PORT>"
        elif env_numbers and k in ENV_NUM:
            out[k] = "number" if isinstance(v, (int, float)) and not isinstance(v, bool) else jtype(v)
        elif k == "load":
            # `{"load1":x,...}` 是 JSON 字符串，值随宿主变；只比键和类型
            try:
                d = json.loads(v)
                out[k] = sorted(d.keys()) + [jtype(x) for x in d.values()]
            except Exception:  # noqa: BLE001
                out[k] = v
        else:
            out[k] = v
    return out


def get_dash(c, tok, mode="GET"):
    if mode == "GET":
        st, hs, b = c.raw("GET", "/api/dashboard/info", {"token": tok})
    else:
        st, hs, b = c.post("/api/dashboard/info", {}, tok)
    try:
        doc = json.loads(b)
    except Exception:  # noqa: BLE001
        return st, hs, b
    return st, hs, doc


def cmp_dash(tag, co, to, cn, tn, **kw):
    ao = get_dash(co, to)
    an = get_dash(cn, tn)
    cmp(tag + " status", ao[0], an[0])
    cmp(tag + " headers", ao[1], an[1])
    if not isinstance(ao[2], dict) or not isinstance(an[2], dict):
        cmp(tag + " body", ao[2], an[2])
        return
    # 信封
    for k in ("code", "message", "type"):
        cmp("%s env.%s" % (tag, k), ao[2].get(k), an[2].get(k))
    ro, rn = ao[2].get("result") or {}, an[2].get("result") or {}
    cmp(tag + " keys", sorted(ro.keys()), sorted(rn.keys()))
    cmp(tag + " types", {k: jtype(v) for k, v in sorted(ro.items())},
        {k: jtype(v) for k, v in sorted(rn.items())})
    no, nn = norm_result(ro), norm_result(rn)
    for k in sorted(set(no) | set(nn)):
        if k in ENV_NUM or k == "load" or k == "web_port":
            continue
        cmp("%s value.%s" % (tag, k), no.get(k), nn.get(k))


def main():
    co, cn = C(ORIG), C(NEW)
    to, tn = co.login(), cn.login()

    cmp_dash("baseline", co, to, cn, tn)

    # 不带 token / 方法变体
    for method in ("GET", "POST", "PUT", "DELETE"):
        for path in ("/api/dashboard/info",):
            a = co.raw(method, path, {}, b"{}" if method == "POST" else None)
            b = cn.raw(method, path, {}, b"{}" if method == "POST" else None)
            cmp("%s %s no-token" % (method, path), a, b)
    # 不存在的"健康检查"探针（官方没注册，404 形状两边要一致）
    for path in ("/api/health", "/api/healthz", "/api/ping", "/api/status", "/api/info",
                 "/api/dashboard/health", "/api/dashboard/index", "/api/version"):
        for method in ("GET", "POST"):
            a = co.raw(method, path, {"token": to}, b"{}" if method == "POST" else None)
            b = cn.raw(method, path, {"token": tn}, b"{}" if method == "POST" else None)
            cmp("%s %s" % (method, path), a, b)

    # 状态变更后再比（计数类字段）：client/add、listener/add+start、tunnel/add+start
    def cleanup(c, tok):
        for it in (c.api("/api/tunnel/list", {"page": 1, "pageSize": 200}, tok).get("result") or {}).get("items") or []:
            if str(it.get("Remark", "")).startswith("dash-"):
                c.api("/api/tunnel/stop", {"id": it["Id"]}, tok)
                c.api("/api/tunnel/del", {"id": it["Id"]}, tok)
        for it in (c.api("/api/listener/list", {"page": 1, "pageSize": 200}, tok).get("result") or {}).get("items") or []:
            if str(it.get("Remark", "")).startswith("dash-"):
                c.api("/api/listener/stop", {"id": it["Id"]}, tok)
                c.api("/api/listener/del", {"id": it["Id"]}, tok)
        for it in (c.api("/api/client/list", {"page": 1, "pageSize": 200}, tok).get("result") or {}).get("items") or []:
            if str(it.get("Remark", "")).startswith("dash-"):
                c.api("/api/client/dellist", {"id": [it["Id"]]}, tok)

    cleanup(co, to)
    cleanup(cn, tn)
    try:
        # client/add（离线客户端 → clientCount +1，clientOnlineCount 不变）
        co.api("/api/client/add", {"Remark": "dash-c1", "HostName": "dh"}, to)
        cn.api("/api/client/add", {"Remark": "dash-c1", "HostName": "dh"}, to if False else tn)
        cmp_dash("after client/add", co, to, cn, tn)

        # listener/add + start（listenerCount += 1，listenerOnlineCount += 1）
        # 注意两边在同一个 netns 里，监听端口必须各挑各的（不能用同一个端口，否则
        # 后 add 的那边会 "addr open failed" 影响计数）
        import socket

        def fp():
            s = socket.socket(); s.bind(("0.0.0.0", 0)); port = s.getsockname()[1]; s.close()
            return port

        for c, tok in ((co, to), (cn, tn)):
            lp = fp()
            c.api("/api/listener/add", {
                "Remark": "dash-l1", "ListenAddr": "0.0.0.0:%d" % lp,
                "ConnectAddr": "10.9.9.9:%d" % lp, "Mode": "tcp",
                "Vkey": "dashvkey12345678", "EncryptSalt": "dashsalt",
                "PingInterval": 30, "DisconnectTimeout": 60}, tok)
        cmp_dash("after listener/add", co, to, cn, tn)

        # tunnel/add（RunStatus 真，stats 计数按模式累加）
        for c, tok in ((co, to), (cn, tn)):
            cl = (c.api("/api/client/list", {"page": 1, "pageSize": 50}, tok).get("result") or {}).get("items") or []
            cid = max([x["Id"] for x in cl if x.get("IsConnect")] or [1])
            for mode in ("socks5", "tcp", "udp"):
                c.api("/api/tunnel/add", {"Remark": "dash-" + mode, "Mode": mode, "ClientId": cid,
                                          "Port": 0, "LocalPort": 0, "Addr": "127.0.0.1:0"}, tok)
        cmp_dash("after tunnel/add", co, to, cn, tn)
    finally:
        cleanup(co, to)
        cleanup(cn, tn)

    # setting 改日志级别 → logLevel 字段跟着变
    for c, tok in ((co, to), (cn, tn)):
        c.api("/api/setting/edit", {"logLevel": "3"}, tok)
    cmp_dash("after setting", co, to, cn, tn)
    for c, tok in ((co, to), (cn, tn)):
        c.api("/api/setting/edit", {"logLevel": "7"}, tok)

    # POST 方式取 dashboard（结果应与 GET 完全一致，环境字段归一掉）
    ao = get_dash(co, to, "POST")
    an = get_dash(cn, tn, "POST")
    cmp("POST status", ao[0], an[0])
    if isinstance(ao[2], dict) and isinstance(an[2], dict):
        cmp("POST keys", sorted((ao[2].get("result") or {}).keys()),
            sorted((an[2].get("result") or {}).keys()))

    print("合计 %d 项: SAME=%d DIFF=%d" % (ok + fail, ok, fail))
    return 1 if fail else 0


if __name__ == "__main__":
    sys.exit(main())
