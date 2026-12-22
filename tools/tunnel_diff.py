#!/usr/bin/env python3
"""tunnel_diff.py —— 隧道 add/edit/list 的字段语义对拍（第 119 轮）。

覆盖官方这几条不太直观的行为（都是实测 + gjson 口径）：

  1. 字段名**大小写敏感**（精确键）：`{"clientId":2}` → ClientId 0（未找到客户端）、
     `{"mode":"socks5"}` → Mode ""、edit 的 `{"id":1}` → not found；
  2. 任何 JSON 值都当"原始文本"用：`"ClientId":"2"`、`"Port":"9602"`、`"Port":3.7`→3、
     `"Port":true`→1、`"Mode":5`→"5"、`"Target":["a", "b"]` → 原文 `["a", "b"]`
     （**保留空白**，第 119 轮发现 gjson 取原文本而不是 json.Marshal）；
  3. add 的校验顺序：端口 → 客户端 → 模式；模式集合只有 tcp/udp/socks5/http，
     别的（含空串/大写）→ "the mode is not correct"；**空 mode 不会默认 socks5**；
  4. edit 的顺序：Id 存在 → 请求里的 ClientId 在库里存在（缺 → 0 →
     "modified error,the client is not exist"）→ Port!=0 时试绑端口；
     之后整行覆盖（没传的字段清成零值）、Status=1、RunStatus=0（编辑后停掉）；
  5. **Target 只存内存、不落库**：add/edit 后 tunnels.TargetAddr 列恒为空串，而
     /tunnel/list 的 Target 能回出来（重启进程后内存丢了 → list 的 Target 变空）。

用法（容器内）: sh /w/dev/cmp/run.sh && cd /w/rebuild && python3 tools/tunnel_diff.py
"""
import json
import socket
import sqlite3
import sys

sys.path.insert(0, "/w/rebuild/tools")
import fuzz as F  # noqa: E402

ORIG = "http://127.0.0.1:8083"
NEW = "http://127.0.0.1:18084"
OCC_ADD = OCC_EDIT = 0
ORIG_DB = "/w/dev/cmp/db/data.db"
NEW_DB = "/tmp/rv.db"

# (接口, body) —— 依次跑，后面的 edit 依赖前面 add 出来的 Id
CASES = [
    ("add", {"ClientId": 2, "Mode": "socks5", "Port": 12000, "Remark": "a1",
             "Target": ["a", "b"]}),
    ("add", {"ClientId": "2", "Mode": "socks5", "Port": "12001",
             "LocalPath": "/lp", "StripPre": "sp", "ServerIp": "1.1.1.1"}),
    ("add", {"ClientId": 2, "Mode": "tcp", "Port": 12005, "Target": "1.2.3.4:80"}),
    ("add", {"ClientId": 2, "Mode": "http", "Port": 12007.5}),
    ("add", {"ClientId": 2, "Mode": "udp", "Port": "12008"}),
    ("add", {"clientId": 2, "Mode": "socks5", "Port": 12009}),
    ("add", {"ClientId": 2, "mode": "socks5", "Port": 12011}),
    ("add", {"ClientId": 2, "Port": 12012}),
    ("add", {"ClientId": 2, "Mode": 5, "Port": 12013}),
    ("add", {"ClientId": 2, "Mode": ["socks5"], "Port": 12014}),
    ("add", {"ClientId": 2, "Mode": "SOCKS5", "Port": 12015}),
    ("add", {"ClientId": 2, "Mode": "socks5", "Port": 12016, "Target": [1, True, None]}),
    ("add", {"ClientId": 2, "Mode": "socks5", "Port": 12017, "Username": 5,
             "Password": True, "Remark": {}}),
    ("add", {"ClientId": 0, "Mode": "bad", "Port": 12018}),
    ("add", {"ClientId": 2, "Mode": "bad", "Port": OCC_ADD}),
    ("edit", {"Id": 1, "ClientId": 2, "Mode": "bad"}),
    ("edit", {"Id": 1, "ClientId": 2, "Port": -1}),
    ("edit", {"Id": 1, "ClientId": 999}),
    ("edit", {"Id": 1, "ClientId": 0}),
    ("edit", {"Id": 1}),
    ("edit", {"Id": 999, "ClientId": 999}),
    ("edit", {"Id": 999, "ClientId": 2, "Port": 8083}),
    ("edit", {"id": 1, "ClientId": 2}),
    ("edit", {"Id": 1, "clientId": 2}),
    ("edit", {"Id": 1, "ClientId": 2, "Target": ["z", " w"], "Remark": "r2"}),
    ("edit", {"Id": 2, "ClientId": 2, "Port": 12020}),
    ("edit", {"Id": 3, "ClientId": 2, "Target": 5, "LocalPath": "/x", "StripPre": "/p",
              "ServerIp": "2.2.2.2"}),
    ("edit", {"Id": 4, "ClientId": "2", "Username": "u", "Password": "p"}),
    ("edit", {"Id": 1, "ClientId": 2, "Port": OCC_EDIT}),
]


# 两侧共用一个"被占端口"（同一 netns，绑一个临时 socket 就占上了）；用 8083 不行
# —— 官方 web 在 8083，重建版在 18084，端口整体 +8000 的换算会把占用关系弄反。
def _occupy():
    s = socket.socket()
    s.bind(("0.0.0.0", 0))
    s.listen(1)
    return s, s.getsockname()[1]


def conv(b):
    """重建版端口整体 +8000（同 dev/cmp/run.sh），端口类字段一起挪。"""
    out = dict(b)
    p = out.get("Port")
    if p in (OCC_ADD, OCC_EDIT):
        return out
    if isinstance(p, bool):
        pass
    elif isinstance(p, (int, float)) and p > 0:
        out["Port"] = p + 8000
    elif isinstance(p, str) and p.isdigit():
        out["Port"] = str(int(p) + 8000)
    return out


def rows(db):
    c = sqlite3.connect("file:%s?mode=ro" % db, uri=True)
    try:
        cols = "Id,Port,Mode,ClientId,Username,Password,Remark,TargetAddr,LocalPath,StripPre,ServerIp"
        return [tuple(r) for r in c.execute("select %s from tunnels order by Id" % cols)]
    finally:
        c.close()


def main():
    global OCC_ADD, OCC_EDIT
    _s1, OCC_ADD = _occupy()
    _s2, OCC_EDIT = _occupy()
    to = F.login(ORIG)
    tn = F.login(NEW)
    same = diff = 0
    for ep, body in CASES:
        a = F.dep(F.post(ORIG, "/api/tunnel/" + ep, body, to))
        b = F.dep(F.post(NEW, "/api/tunnel/" + ep, conv(body), tn))
        if a == b:
            same += 1
        else:
            diff += 1
            print("DIFF %s %s\n  原: %s\n  新: %s" % (ep, json.dumps(body, ensure_ascii=False), a, b))

    # list 逐条比（Id/Port 因两侧端口不同而排除，其余字段全比）
    la = (json.loads(F.post(ORIG, "/api/tunnel/list", {"page": 1, "pageSize": 100}, to))
          .get("result") or {}).get("items") or []
    lb = (json.loads(F.post(NEW, "/api/tunnel/list", {"page": 1, "pageSize": 100}, tn))
          .get("result") or {}).get("items") or []
    if len(la) != len(lb):
        diff += 1
        print("DIFF list 条数: 原=%d 新=%d" % (len(la), len(lb)))
    for x, y in zip(la, lb):
        xx = {k: v for k, v in x.items() if k not in ("Id", "Port")}
        yy = {k: v for k, v in y.items() if k not in ("Id", "Port")}
        if xx == yy:
            same += 1
        else:
            diff += 1
            print("DIFF list Id=%s\n  原: %s\n  新: %s" %
                  (x.get("Id"), json.dumps(xx, ensure_ascii=False), json.dumps(yy, ensure_ascii=False)))

    # 库里 TargetAddr 两边都应恒为空串（Target 只在内存里）
    ra, rb = rows(ORIG_DB), rows(NEW_DB)
    za = [r[0] for r in ra if r[7] != ""]
    zb = [r[0] for r in rb if r[7] != ""]
    if za == zb == []:
        same += 1
    else:
        diff += 1
        print("DIFF DB TargetAddr 非空: 原=%s 新=%s" % (za, zb))

    print("合计 %d 项: SAME=%d DIFF=%d" % (same + diff, same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
