#!/usr/bin/env python3
"""idshape_diff.py —— 各接口 id 字段的「形状」语义对拍（第 119 轮）。

官方不同控制器的 id 解析口径并不统一（都是 gjson 之类的 getter，但用法不同），
实测结论：

  接口                      键名      接受的值                                  数组
  /api/tunnel/start|stop    id        数字 / 数字字符串 / 浮点 / bool(true→1)  ✗
  /api/tunnel/del           id        同上                                      ✗
  /api/client/dellist       id        数字 / 数字字符串 / bool                  ✓（逐元素）
  /api/listener/start|stop  id        —— 见本脚本实测输出                        ——

比对两部分：① 响应文案（dep 归一化后）；② 副作用是否一致（tunnel/list、
listener/list、client/list 的「Id 集合 + RunStatus/IsConnect」两边要一模一样），
因为这类接口不管认没认出来都回 success，只能看副作用。

用法（容器内）: sh /w/dev/cmp/run.sh && cd /w/rebuild && python3 tools/idshape_diff.py
"""
import json
import sys

sys.path.insert(0, "/w/rebuild/tools")
import fuzz as F  # noqa: E402

ORIG = "http://127.0.0.1:8083"
NEW = "http://127.0.0.1:18084"

SHAPES = [
    ("num", lambda t: {"id": t}),
    ("strnum", lambda t: {"id": str(t)}),
    ("float", lambda t: {"id": float(t)}),
    ("bool", lambda t: {"id": True}),
    ("Id", lambda t: {"Id": t}),
    ("ID", lambda t: {"ID": t}),
    ("ids-arr", lambda t: {"ids": [t]}),
    ("id-arr", lambda t: {"id": [t]}),
    ("id-arr-str", lambda t: {"id": [str(t)]}),
    ("id-arr-bool", lambda t: {"id": [True]}),
    ("id-null", lambda t: {"id": None}),
    ("id-obj", lambda t: {"id": {"a": t}}),
    ("id-plus-ids", lambda t: {"id": t, "ids": [t]}),
    ("empty", lambda t: {}),
]


class Side:
    def __init__(self, base, tag):
        self.base, self.tag = base, tag
        self.tok = F.login(base)
        self.port = 20000 if base == ORIG else 30000

    def post(self, path, body):
        return F.dep(F.post(self.base, path, body, self.tok))

    def json_post(self, path, body):
        return json.loads(F.post(self.base, path, body, self.tok))


def tunnel_add(sd):
    sd.port += 1
    sd.json_post("/api/tunnel/add", {"ClientId": 2, "Mode": "socks5", "Port": sd.port})
    its = (sd.json_post("/api/tunnel/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
    return max(i["Id"] for i in its)


def client_add(sd):
    sd.json_post("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "tcp", "remark": "ids"})
    its = (sd.json_post("/api/client/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
    return max(i["Id"] for i in its)


def listener_add(sd):
    sd.port += 1
    sd.json_post("/api/listener/add", {"Remark": "ids", "ListenAddr": "0.0.0.0:%d" % sd.port,
                                       "ConnectAddr": "127.0.0.1:%d" % sd.port, "Mode": "tcp",
                                       "Vkey": "ids%s%d" % (sd.tag, sd.port), "EncryptSalt": "s",
                                       "PingInterval": 30, "DisconnectTimeout": 60})
    its = (sd.json_post("/api/listener/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
    return max(i["Id"] for i in its)


def tstate(sd, tid):
    """只看 tunnel tid：在不在、RunStatus 是什么。"""
    t = (sd.json_post("/api/tunnel/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
    for i in t:
        if i["Id"] == tid:
            return ("t", i["RunStatus"])
    return ("t", None)


def lstate(sd, lid):
    l = (sd.json_post("/api/listener/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
    for i in l:
        if i["Id"] == lid:
            return ("l", i["Status"])
    return ("l", None)


def cstate(sd, cid):
    c = (sd.json_post("/api/client/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
    return ("c", any(i["Id"] == cid for i in c))


def subst(shape_fn, tid):
    """把 shape 里用于示例的 int 值换成真实 id（保持类型：num→int、strnum→str ...）。"""
    b = shape_fn(tid)
    return b


def main():
    ori, new = Side(ORIG, "o"), Side(NEW, "n")
    same = diff = 0

    def cmp(label, a_txt, b_txt, sa, sb):
        nonlocal same, diff
        if a_txt == b_txt and sa == sb:
            same += 1
        else:
            diff += 1
            print("DIFF %-28s 原: %s %s | 新: %s %s" % (label, a_txt[:52], sa, b_txt[:52], sb))

    for ep, mk in (("/api/tunnel/start", tunnel_add), ("/api/tunnel/stop", tunnel_add),
                   ("/api/tunnel/del", tunnel_add)):
        for name, fn in SHAPES:
            if name == "bool":
                # bool→1：tunnel 1 在不在两边都一样，直接比文案+状态
                a, b = ori.post(ep, fn(0)), new.post(ep, fn(0))
                cmp("tunnel %s %s" % (ep.split("/")[-1], name), a, b,
                    tstate(ori, 1), tstate(new, 1))
                continue
            ta, tb = mk(ori), mk(new)
            if ta != tb:
                print("!! tunnel id 不同步 原=%d 新=%d" % (ta, tb))
            a, b = ori.post(ep, subst(fn, ta)), new.post(ep, subst(fn, tb))
            cmp("tunnel %s %s" % (ep.split("/")[-1], name), a, b, tstate(ori, ta), tstate(new, tb))

    for name, fn in SHAPES:
        if name == "bool":
            a, b = ori.post("/api/client/dellist", fn(0)), new.post("/api/client/dellist", fn(0))
            cmp("client dellist bool", a, b, cstate(ori, 1), cstate(new, 1))
            continue
        ta, tb = client_add(ori), client_add(new)
        a, b = ori.post("/api/client/dellist", subst(fn, ta)), new.post("/api/client/dellist", subst(fn, tb))
        cmp("client dellist %s" % name, a, b, cstate(ori, ta), cstate(new, tb))

    for ep in ("/api/listener/start", "/api/listener/stop", "/api/listener/del"):
        for name, fn in SHAPES:
            if name == "bool":
                a, b = ori.post(ep, fn(0)), new.post(ep, fn(0))
                cmp("listener %s bool" % ep.split("/")[-1], a, b, lstate(ori, 1), lstate(new, 1))
                continue
            ta, tb = listener_add(ori), listener_add(new)
            a, b = ori.post(ep, subst(fn, ta)), new.post(ep, subst(fn, tb))
            cmp("listener %s %s" % (ep.split("/")[-1], name), a, b, lstate(ori, ta), lstate(new, tb))

    print("合计 %d 项: SAME=%d DIFF=%d" % (same + diff, same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
