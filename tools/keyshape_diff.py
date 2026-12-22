#!/usr/bin/env python3
"""keyshape_diff.py —— body 字段「键名大小写 + 值形状」口径对拍（第 120 轮）。

官方这些接口不是结构体解码（大小写不敏感、不认字符串数字），而是 gjson 式的
**精确键 + 原始文本**取值。实测结论（本脚本逐条钉住）：

  接口                    键         值                        备注
  /api/client/get         id         num / "2" / 2.0 / true     `Id`/`ID` 不认（→未找到客户端）
  /api/client/editremark  id,remark  id 同上；remark 原始文本   `5`→"5"、`{}`→"{}"、`null`→""
  /api/listener/editremark id,remark 同上
  /api/tunnel/editremark  id,remark  同上
  /api/runner/runplugin   id,pluginName,procArg  精确键
  /api/client/delprocess  id         num / "2" / true         **会真的把客户端从库里删掉**
  /api/terminal/shell     id         num / "2" / true         存在→connection error
  /api/install/install    id,name,description  精确键
  /api/file/ls            id,path    精确键

每步同时比：① 响应文案（dep 归一化）；② 副作用（实体还在不在 / remark 变成什么）。
用法（容器内）: sh /w/dev/cmp/run.sh && cd /w/rebuild && python3 tools/keyshape_diff.py
"""
import json
import sys

sys.path.insert(0, "/w/rebuild/tools")
import fuzz as F  # noqa: E402

ORIG = "http://127.0.0.1:8083"
NEW = "http://127.0.0.1:18084"

KEYS = ["id", "Id", "ID"]
SHAPES = [
    ("num", lambda t: t),
    ("strnum", lambda t: str(t)),
    ("float", lambda t: float(t)),
    ("bool", lambda t: True),
    ("arr", lambda t: [t]),
    ("null", lambda t: None),
]


class Side:
    def __init__(self, base, tag):
        self.base, self.tag = base, tag
        self.tok = F.login(base)
        self.port = 22000 if base == ORIG else 32000

    def post(self, path, body):
        return F.dep(F.post(self.base, path, body, self.tok))

    def jpost(self, path, body):
        return json.loads(F.post(self.base, path, body, self.tok))

    def add_client(self):
        self.jpost("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "tcp", "remark": "ks"})
        its = (self.jpost("/api/client/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
        return max(i["Id"] for i in its)

    def add_listener(self):
        self.port += 1
        self.jpost("/api/listener/add", {"Remark": "ks", "ListenAddr": "0.0.0.0:%d" % self.port,
                                         "ConnectAddr": "127.0.0.1:%d" % self.port, "Mode": "tcp",
                                         "Vkey": "ks%s%d" % (self.tag, self.port), "EncryptSalt": "s",
                                         "PingInterval": 30, "DisconnectTimeout": 60})
        its = (self.jpost("/api/listener/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
        return max(i["Id"] for i in its)

    def add_tunnel(self):
        self.port += 1
        self.jpost("/api/tunnel/add", {"ClientId": 2, "Mode": "socks5", "Port": self.port})
        its = (self.jpost("/api/tunnel/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
        return max(i["Id"] for i in its)

    def client(self, cid):
        j = self.jpost("/api/client/list", {"page": 1, "pageSize": 500}).get("result") or {}
        for i in j.get("items") or []:
            if i["Id"] == cid:
                return i
        return None

    def listener(self, lid):
        j = self.jpost("/api/listener/list", {"page": 1, "pageSize": 500}).get("result") or {}
        for i in j.get("items") or []:
            if i["Id"] == lid:
                return i
        return None

    def tunnel(self, tid):
        j = self.jpost("/api/tunnel/list", {"page": 1, "pageSize": 500}).get("result") or {}
        for i in j.get("items") or []:
            if i["Id"] == tid:
                return i
        return None


def main():
    ori, new = Side(ORIG, "o"), Side(NEW, "n")
    same = diff = 0

    def cmp(label, a, b, sa, sb):
        nonlocal same, diff
        if a == b and sa == sb:
            same += 1
        else:
            diff += 1
            print("DIFF %-34s 原: %-40s %s | 新: %-40s %s" %
                  (label, a[:40], sa, b[:40], sb))

    for key in KEYS:
        for sname, fn in SHAPES:
            # client/get
            ca, cb = ori.add_client(), new.add_client()
            a = ori.post("/api/client/get", {key: fn(ca)})
            b = new.post("/api/client/get", {key: fn(cb)})
            cmp("client/get %s=%s" % (key, sname), a, b,
                ori.client(ca) is not None, new.client(cb) is not None)

            # client/editremark（remark 换成对象看原始文本口径）
            a = ori.post("/api/client/editremark", {key: fn(ca), "remark": {"k": 1}})
            b = new.post("/api/client/editremark", {key: fn(cb), "remark": {"k": 1}})
            ra = (ori.client(ca) or {}).get("Remark")
            rb = (new.client(cb) or {}).get("Remark")
            cmp("client/editremark %s=%s" % (key, sname), a, b, ra, rb)

            # client/delprocess（真删库）
            a = ori.post("/api/client/delprocess", {key: fn(ca)})
            b = new.post("/api/client/delprocess", {key: fn(cb)})
            cmp("client/delprocess %s=%s" % (key, sname), a, b,
                ori.client(ca) is not None, new.client(cb) is not None)

            # listener/editremark
            la, lb = ori.add_listener(), new.add_listener()
            a = ori.post("/api/listener/editremark", {key: fn(la), "remark": 5})
            b = new.post("/api/listener/editremark", {key: fn(lb), "remark": 5})
            cmp("listener/editremark %s=%s" % (key, sname), a, b,
                (ori.listener(la) or {}).get("Remark"), (new.listener(lb) or {}).get("Remark"))

            # tunnel/editremark
            ta, tb = ori.add_tunnel(), new.add_tunnel()
            a = ori.post("/api/tunnel/editremark", {key: fn(ta), "remark": ["x"]})
            b = new.post("/api/tunnel/editremark", {key: fn(tb), "remark": ["x"]})
            cmp("tunnel/editremark %s=%s" % (key, sname), a, b,
                (ori.tunnel(ta) or {}).get("Remark"), (new.tunnel(tb) or {}).get("Remark"))

            # runner/runplugin（id 是否被解析出来 → 未找到客户端 / read plugins 文案）
            ca2, cb2 = ori.add_client(), new.add_client()
            a = ori.post("/api/runner/runplugin", {key: fn(ca2), "pluginName": "nope"})
            b = new.post("/api/runner/runplugin", {key: fn(cb2), "pluginName": "nope"})
            cmp("runner/runplugin %s=%s" % (key, sname), a, b, 0, 0)

    # /api/client/add 的字段口径（精确小写键 + 原始文本；port 直接拼地址）
    add_cases = [
        {"ip": "127.0.0.1", "port": 1, "tp": "tcp"},
        {"IP": "127.0.0.1", "port": 1, "tp": "tcp"},
        {"ip": "127.0.0.1", "port": 1, "Tp": "tcp"},
        {"ip": 5, "port": 1, "tp": "tcp"},
        {"ip": {"a": 1}, "port": 1, "tp": "tcp"},
        {"ip": "127.0.0.1", "port": "1", "tp": "tcp"},
        {"ip": "127.0.0.1", "port": 1.9, "tp": "tcp"},
        {"ip": "127.0.0.1", "port": True, "tp": "tcp"},
        {"ip": "127.0.0.1", "port": None, "tp": "tcp"},
        {"ip": "127.0.0.1", "tp": "tcp"},
        {"ip": "127.0.0.1", "port": 1, "tp": "tcp", "proxy": 5},
        {"ip": "127.0.0.1", "port": 1, "tp": "tcp", "host": ["h"]},
        {"ip": "127.0.0.1", "port": 1, "tp": "ws"},
    ]
    for body in add_cases:
        a = ori.post("/api/client/add", body)
        b = new.post("/api/client/add", body)
        cmp("client/add %s" % json.dumps(body, ensure_ascii=False)[:30], a, b, 0, 0)

    # /api/login 的键名口径（token 是 JWT、带时间戳，只比 code/message）
    for body in ({"username": "admin", "password": "qwe123qwe"},
                 {"Username": "admin", "Password": "qwe123qwe"},
                 {"username": "admin", "password": "wrong"},
                 {"username": 5, "password": True}):
        a, b = ori.post("/api/login", body), new.post("/api/login", body)
        ja, jb = json.loads(a), json.loads(b)
        cmp("login %s" % json.dumps(body, ensure_ascii=False)[:30],
            json.dumps([ja.get("code"), ja.get("message")]),
            json.dumps([jb.get("code"), jb.get("message")]), 0, 0)

    # 分页（第 122 轮）：page/pageSize 精确键 + Int 口径；page<=0 当 1；pageSize<=0 当 0；
    # **没有上限**（pageSize=100000 要回全部）；{"Page":1} 这种大小写不认。
    page_bodies = [
        {"page": 1, "pageSize": 10}, {"page": 0, "pageSize": 10}, {"page": -1, "pageSize": 10},
        {"page": 1, "pageSize": 0}, {"page": 1, "pageSize": -5}, {"page": 2, "pageSize": 10},
        {"page": 999, "pageSize": 10}, {"page": 1}, {"pageSize": 10},
        {"page": "2", "pageSize": "10"}, {"Page": 1, "PageSize": 10},
        {"page": 1, "pageSize": 100000}, {"page": 1, "pageSize": 1},
    ]
    for ep in ("/api/client/list", "/api/listener/list", "/api/tunnel/list"):
        for body in page_bodies:
            ra = ori.jpost(ep, body).get("result") or {}
            rb = new.jpost(ep, body).get("result") or {}
            ia = sorted(i["Id"] for i in (ra.get("items") or []))
            ib = sorted(i["Id"] for i in (rb.get("items") or []))
            cmp("paging %-8s %-34s" % (ep.split("/")[2], json.dumps(body)),
                json.dumps(ia)[:40], json.dumps(ib)[:40], ra.get("total"), rb.get("total"))

    # /api/setting/edit（第 123 轮）：只认三个已知键；值走原始文本；空串/null 不覆盖
    set_cases = [{"dingding_access_token": 5}, {"dingding_access_token": None},
                 {"dingding_access_token": ""}, {"dingding_access_token": " "},
                 {"wx_key": [1, 2]}, {"dingding_key_word": True}, {},
                 {"dingding_access_token": {"a": 1}}, {"wx_key": "null"},
                 {"unknown": {"z": 1}}]
    for body in set_cases:
        a, b = ori.post("/api/setting/edit", body), new.post("/api/setting/edit", body)
        ga = json.dumps(ori.jpost("/api/setting/get", {}).get("result"), sort_keys=True)
        gb = json.dumps(new.jpost("/api/setting/get", {}).get("result"), sort_keys=True)
        cmp("setting/edit %-30s" % json.dumps(body, ensure_ascii=False)[:30], a, b, ga, gb)

    # client/list 的过滤参数（第 124 轮）：只有 `status` 生效（Int 口径：true/1/"1"/1.0
    # 算真 → items 恒空，total/clientCount 照旧；字符串 "true" 不算）；mode/onlyOnline/
    # connectState/remark 官方压根不认。
    def cl(body):
        r = (ori.jpost("/api/client/list", body).get("result") or {})
        r2 = (new.jpost("/api/client/list", body).get("result") or {})
        return ((r.get("total"), r.get("clientCount"), r.get("clientOnlineCount"),
                 sorted(i["Id"] for i in (r.get("items") or []))),
                (r2.get("total"), r2.get("clientCount"), r2.get("clientOnlineCount"),
                 sorted(i["Id"] for i in (r2.get("items") or []))))

    for v in [True, False, 1, 0, 2, -1, "true", "false", "1", "0", "t", "T", "yes",
              1.0, 0.0, [1], {"a": 1}, None]:
        body = {"page": 1, "pageSize": 10, "status": v}
        a, b = cl(body)
        cmp("client/list status=%r" % (v,), json.dumps(a)[:44], json.dumps(b)[:44], 0, 0)
    # listener/list 的 status 走 gjson 的 Bool 口径（"true"/"t"/"T" 也算真），且非空
    # sort 也 500；tunnel/list 两个参数都不认（第 125 轮实测）。
    def lq(ep, body):
        def one(sd):
            try:
                r = sd.jpost(ep, body).get("result") or {}
                return (r.get("total"), sorted(i["Id"] for i in (r.get("items") or [])))
            except Exception:  # sort 非空 → HTTP 500（非 JSON）
                return sd.post(ep, body)[:24]
        return one(ori), one(new)
    for ep in ("/api/listener/list", "/api/tunnel/list"):
        for v in [True, False, 1, 0, 2, -1, "true", "false", "1", "0", "t", "T", "yes",
                  1.0, 0.0, [1], {"a": 1}, None]:
            body = {"page": 1, "pageSize": 10, "status": v}
            a, b = lq(ep, body)
            cmp("%s status=%r" % (ep.split("/")[2], v), json.dumps(a)[:44], json.dumps(b)[:44], 0, 0)
        for body in ({"page": 1, "pageSize": 10, "sort": "id"}, {"page": 1, "pageSize": 10, "sort": ""},
                     {"page": 1, "pageSize": 10, "sort": None}):
            a, b = lq(ep, body)
            cmp("%s %s" % (ep.split("/")[2], json.dumps(body)), json.dumps(a)[:44], json.dumps(b)[:44], 0, 0)
    for extra in ({"mode": "tcp"}, {"onlyOnline": True}, {"connectState": 1},
                  {"remark": "cmp"}, {"search": "root"}, {"search": "zzz"}):
        for st in (True, False):
            body = {"page": 1, "pageSize": 10, "status": st}
            body.update(extra)
            a, b = cl(body)
            cmp("client/list %s" % json.dumps(extra), json.dumps(a)[:44], json.dumps(b)[:44], 0, 0)

    print("合计 %d 项: SAME=%d DIFF=%d" % (same + diff, same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
