#!/usr/bin/env python3
"""routes_diff.py —— 官方注册的每一条路由逐条对拍（不需要客户端在线）。

数据来源：`re2src/routes.txt`（从官方 .rodata 提取的路由字符串，68 条去重后）。
对每条路由 POST `{}`（带 token），比较状态码 + 响应体，对动态内容做归一化：

  * 端口：`0.0.0.0:port`、`127.0.0.1:port`、`ws://host:port`（重建版整体 +8000）；
  * `listener <id>` 里的自增 id；
  * download 目录的绝对路径（两边工作目录不同）；
  * 目录列表只比"是不是列表"，不比里面的文件（各跑各的测试目录）。

用法：
    sh dev/cmp/run.sh && cd rebuild && python3 tools/routes_diff.py
"""
import json
import re
import sys
import urllib.error
import urllib.request as u

ORIG = "http://127.0.0.1:8083"
NEW = "http://127.0.0.1:18084"
USER, PASS = "admin", "qwe123qwe"
ROUTES = "/w/re2src/routes.txt"

PORT_RE = re.compile(r"(?:0\.0\.0\.0|127\.0\.0\.1|\d+\.\d+\.\d+\.\d+):\d+")
WS_RE = re.compile(r"(ws{1,2}://[^\s\"]+):\d+")
LID_RE = re.compile(r"listener \d+")
# cpu/disk 是环境采样值；web_port 两边配置不同（重建版 +8000）
ENV_RE = re.compile(r'"(cpu|disk)":\d+')
WEBPORT_RE = re.compile(r'"web_port":"(\d+)"')
# dashboard 的 tcp 字段（第 39 轮已解：ESTABLISHED 套接字数，常态 2）
KNOWN_RE = re.compile(r'"tcp":(\d+)')
KNOWN = []
DL_RE = re.compile(r"/\S*?/download/")


def norm(b):
    s = b.decode("utf-8", "replace") if isinstance(b, bytes) else b
    s = PORT_RE.sub("<addr>", s)
    s = WS_RE.sub(r"\1:<p>", s)
    s = LID_RE.sub("listener <id>", s)
    s = ENV_RE.sub(r'"\1":<n>', s)
    s = WEBPORT_RE.sub(lambda m: '"web_port":"%d"' % (int(m.group(1)) - (8000 if int(m.group(1)) > 10000 else 0)), s)
    # dashboard 的 tcp 自第 39 轮起是真比对的（= ESTABLISHED 套接字数）：
    # 两边各自采样，只要采样时没有别的连接挂着就都是 2，所以这里只做稳定性保护 ——
    # 万一机器上有长连接（例如 IDE 的 pprof 调试口），值会各自飘，退化成 <known> 再比。
    if '"clientNum"' in s:
        m = KNOWN_RE.search(s)
        if m and m.group(1) not in ("2",):
            KNOWN.append("dashboard.tcp")
            s = KNOWN_RE.sub('"tcp":<known>', s)
    s = DL_RE.sub("download/", s)
    # 目录列表只比结构不比内容：download/<id> 是各跑各的测试目录，
    # 里面残留的测试文件天然不同（真要比内容由 fuzz.py 的 downloadtobrowser 用例覆盖）。
    if s.lstrip().startswith("<pre>"):
        return "<pre listing>"
    return s


def post(path, body, tok, base):
    r = u.Request(base + path, data=json.dumps(body).encode(), method="POST")
    r.add_header("Content-Type", "application/json")
    if tok:
        r.add_header("token", tok)
    try:
        with u.urlopen(r, timeout=15) as f:
            return f.status, f.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()
    except Exception as e:  # noqa: BLE001
        return -1, str(e).encode()


def login(base):
    st, b = post("/api/login", {"username": USER, "password": PASS}, None, base)
    return json.loads(b)["result"]["token"]


def main():
    to, tn = login(ORIG), login(NEW)
    seen, paths = set(), []
    for line in open(ROUTES, encoding="utf-8"):
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        p = line if line.startswith("/api") else "/api" + line
        if p not in seen:
            seen.add(p)
            paths.append(p)
    paths.sort()

    same = diff = 0
    for p in paths:
        sa, ba = post(p, {}, to, ORIG)
        sb, bb = post(p, {}, tn, NEW)
        if sa == sb and norm(ba)[:200] == norm(bb)[:200]:
            same += 1
            continue
        diff += 1
        print("DIFF %-30s 原(%d) %s" % (p, sa, norm(ba)[:90].replace("\n", " ")))
        print("     %-30s 新(%d) %s" % ("", sb, norm(bb)[:90].replace("\n", " ")))
    print("\n合计 %d 条: SAME=%d DIFF=%d" % (len(paths), same, diff))
    if KNOWN:
        print("（已忽略的已知偏差：%s —— 见 README「已知偏差」）" % ", ".join(sorted(set(KNOWN))))
    return 1 if diff else 0


if __name__ == "__main__":
    sys.exit(main())
