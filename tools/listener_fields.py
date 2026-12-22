#!/usr/bin/env python3
"""listener_fields.py —— /api/listener/add|edit 的字段口径对拍（第 122 轮）。

跟第 119~121 轮的结论一致：官方 listener 的字段解析也是「精确键 + 原始文本」：
  - 小写键（`remark` / `mode` / `vkey` …）**不认**；
  - 字符串字段：数字/布尔/数组/对象都按原文转字符串（`5`→"5"、`true`→"true"、
    `["a"]`→`["a"]`、`{"k": 1}`→`{"k": 1}`）；
  - 整数字段（PingInterval / DisconnectTimeout / MaxDNSsize）：`"5"`→5、1.5→1、true→1；
  - 值非法导致的 start error 文案里也要带出原文（`listener <id> start error addr 5 open failed`）。

对每个 (键, 形状) 组合：两边各 add 一条（端口错开），比响应 + `listener/list`
最后一行的非端口字段；再对已存在的两条记录各做一次 edit 比结果。

用法（容器内）: sh /w/dev/cmp/run.sh && cd /w/rebuild && python3 tools/listener_fields.py
"""
import json
import sys

sys.path.insert(0, "/w/rebuild/tools")
import fuzz as F  # noqa: E402

ORIG = "http://127.0.0.1:8083"
NEW = "http://127.0.0.1:18084"

KEYS = ["Remark", "remark", "Mode", "mode", "ListenAddr", "ConnectAddr", "Vkey", "EncryptSalt",
        "PingInterval", "DisconnectTimeout", "DNSDomain", "PublicDNS", "MaxDNSsize", "OssUrl",
        "WsConnectAddr"]
SHAPES = ["num", "strnum", "float", "bool", "arr", "obj", "null", "absent"]
VALS = {"num": 5, "strnum": "5", "float": 1.5, "bool": True, "arr": ["a"], "obj": {"k": 1},
        "null": None}

SKIP = ("Id", "ListenAddr", "ConnectAddr", "Vkey")


class Side:
    def __init__(self, base, tag):
        self.base, self.tag = base, tag
        self.tok = F.login(base)
        # 避开 Linux 临时端口段 32768-60999：之前重建侧用 33000，偶发被内核分给
        # 本地 TCP 客户端源端口，导致 add 绑端口失败（baseline 第 133 轮回归复现）。
        self.port = 23000 if base == ORIG else 25000

    def post(self, path, body):
        return F.dep(F.post(self.base, path, body, self.tok))

    def jpost(self, path, body):
        return json.loads(F.post(self.base, path, body, self.tok))

    def all(self):
        # 注意 pageSize 上限是 100（pageSize:500 只会回 100 条），要翻页取全。
        out, page = [], 1
        while True:
            res = self.jpost("/api/listener/list", {"page": page, "pageSize": 100}).get("result") or {}
            its = res.get("items") or []
            out += its
            if not its or len(out) >= (res.get("total") or 0):
                return out
            page += 1

    def last(self):
        its = self.all()
        if not its:
            return None
        m = max(i["Id"] for i in its)
        r = next(i for i in its if i["Id"] == m)
        return {k: v for k, v in r.items() if k not in SKIP}

    def base_body(self):
        self.port += 1
        return {"Remark": "r", "ListenAddr": "0.0.0.0:%d" % self.port,
                "ConnectAddr": "127.0.0.1:%d" % self.port, "Mode": "tcp",
                "Vkey": "vk%d" % self.port, "EncryptSalt": "s",
                "PingInterval": 30, "DisconnectTimeout": 60}


def main():
    ori, new = Side(ORIG, "o"), Side(NEW, "n")
    same = diff = 0

    def cmp(label, a, b, ra, rb):
        nonlocal same, diff
        if a == b and ra == rb:
            same += 1
        else:
            diff += 1
            print("DIFF %-34s\n  原: %s %s\n  新: %s %s" %
                  (label, a[:90], json.dumps(ra, ensure_ascii=False)[:200],
                   b[:90], json.dumps(rb, ensure_ascii=False)[:200]))

    for key in KEYS:
        for shape in SHAPES:
            bo, bn = ori.base_body(), new.base_body()
            for b in (bo, bn):
                if shape == "absent":
                    b.pop(key, None)
                else:
                    b[key] = VALS[shape]
            a, b = ori.post("/api/listener/add", bo), new.post("/api/listener/add", bn)
            cmp("add %s=%s" % (key, shape), a, b, ori.last(), new.last())

    # edit：对同一条（上一步最后 add 出来的）记录做同样的字段替换
    for key in KEYS:
        for shape in SHAPES[:5]:
            bo = either = None
            ed_o = {"Id": 0, "ClientId": 2, "Mode": "tcp", "ListenAddr": "0.0.0.0:1",
                    "ConnectAddr": "127.0.0.1:1", "Vkey": "vv", "EncryptSalt": "s"}
            ed_n = dict(ed_o)
            # 用各自最后一条 listener 的 Id
            io = ori.all()
            inr = new.all()
            ed_o["Id"] = max(i["Id"] for i in io)
            ed_n["Id"] = max(i["Id"] for i in inr)
            for d in (ed_o, ed_n):
                if shape == "absent":
                    d.pop(key, None)
                else:
                    d[key] = VALS[shape]
            a, b = ori.post("/api/listener/edit", ed_o), new.post("/api/listener/edit", ed_n)
            cmp("edit %s=%s" % (key, shape), a, b, ori.last(), new.last())

    print("合计 %d 项: SAME=%d DIFF=%d" % (same + diff, same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
