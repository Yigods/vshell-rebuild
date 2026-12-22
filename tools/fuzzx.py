#!/usr/bin/env python3
"""fuzzx.py —— fuzz.py 的补充：按「类型变体」打各接口，比错误文案/校验顺序。

对每个接口喂一批 `id` 的各种类型（数组/对象/null/bool/字符串/浮点/负数）以及
缺字段、多余字段，用 fuzz.py 的 dep() 归一化后逐条比官方与重建。
用法（容器内）: sh /w/dev/cmp/run.sh && cd /w/rebuild && python3 tools/fuzzx.py
"""
import json
import sys

sys.path.insert(0, "/w/rebuild/tools")
import fuzz as F  # noqa: E402

ORIG = "http://127.0.0.1:8083"
NEW = "http://127.0.0.1:18084"

EPS = ["/api/client/get", "/api/file/ls", "/api/file/cat", "/api/file/rm", "/api/file/mkdir",
       "/api/terminal/shell", "/api/tunnel/del", "/api/tunnel/edit", "/api/tunnel/editremark",
       "/api/listener/edit", "/api/listener/del", "/api/client/editremark", "/api/install/install",
       "/api/install/remove", "/api/tunnel/stop", "/api/tunnel/start", "/api/listener/start",
       "/api/screenshot/get", "/api/file/getdisk"]
VARIANTS = [{"id": []}, {"id": {}}, {"id": None}, {"id": True}, {"id": "1"}, {"id": 1e18},
            {"id": -1}, {"id": 1, "path": {}}, {"id": 1, "path": None}, {"id": 1, "target": []},
            {"id": 1, "content": 5}, {"id": 1, "path": "/", "extra": {"a": 1}}, {"page": {}},
            {"id": 2, "path": "/"}, {"id": 2}]

# listener/edit 的 id 是从 map 里精确取 `Id`（大小写敏感），单独补一组
LID_CASES = [{"id": 1}, {"Id": 1}, {"ID": 1}, {"Id": "1"}, {"Id": "x"}, {"Id": True},
             {"Id": -1}, {"Id": 1.0}, {}]


def main():
    to = F.login(ORIG)
    tn = F.login(NEW)
    same = diff = 0
    cases = [(ep, v) for ep in EPS for v in VARIANTS] + [("/api/listener/edit", v) for v in LID_CASES]
    for ep, v in cases:
        a = F.dep(F.post(ORIG, ep, v, to))
        b = F.dep(F.post(NEW, ep, v, tn))
        if a == b:
            same += 1
        else:
            diff += 1
            print("DIFF", ep, json.dumps(v, ensure_ascii=False)[:60])
            print("  原:", a[:200])
            print("  新:", b[:200])
    print("合计 SAME=%d DIFF=%d" % (same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
