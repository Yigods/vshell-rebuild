#!/usr/bin/env python3
"""query_shape_diff.py —— 浏览器直链接口（query 口径）的键形状矩阵对拍（第 129 轮，PLAN 1.1）。

覆盖：/api/screenshot/get、/api/file/downloadtobrowser[/]、/api/file/getdownloadper。

这些接口不走 JSON body，而是直接读 URL query（或表单），键名大小写、值类型、重复键、
空值、编码方式都是"口径"。本轮用官方 8083 vs 重建 18084 逐字节对拍，查到并修掉了
downloadtobrowser 的三处真差异（都是 4.9.3 的反直觉行为，已写进 remote/file.go）：

  1. target 会先去掉所有 ".."，再做 **HTML 转义**（& < > ' " → &amp; &lt; &gt; &#39; &#34;），
     拿转义后的名字拼路径和 Content-Disposition 的 filename（`target=e&.txt` 找的是
     `e&amp;.txt`）。
  2. Content-Disposition 名字里只要有 url.PathEscape 会改的字符，就同时写
     `filename=NAME; filename*=utf-8''<esc>`（否则只写 `filename=NAME`）。
  3. 目录列表是**老版 Go net/http 的 dirList**：`<pre>\n` 开头、目录名带 `/`、
     href 用 url.URL{Path:name}.String()、文字做 HTML 转义、结尾 `</pre>\n`（带换行）。
     不带尾斜杠的路由对目录回 301（Location 保留原始查询串，Content-Type 仍是
     octet-stream），文件则直接 200 吐；找不到一律 Go 的 404 page not found（19 字节）。

判据：状态码 + 除 Date 外的全部响应头 + 正文逐字节相同。测试数据（download/9901 等）
由本脚本在两侧各自建一份一模一样的夹具，跑完删掉。

用法（容器内，run.sh 起好环境后）：
    cd /w/rebuild && python3 tools/query_shape_diff.py
"""
import http.client
import json
import os
import re
import shutil
import sys
import urllib.parse

ORIG = os.environ.get("VS_ORIG", "http://127.0.0.1:8083")
NEW = os.environ.get("VS_NEW", "http://127.0.0.1:18084")
USER, PASS = "admin", "qwe123qwe"
DL_ORIG = os.environ.get("VS_DL_ORIG", "/w/dev/cmp/download")
DL_NEW = os.environ.get("VS_DL_NEW", "/w/rebuild/download")

ok = fail = 0
MTIME = 1700000000

# 夹具：9901 各种怪名字（含 HTML 特殊字符、空格、unicode、目录、空文件、可 Range 的文件）
FILES = {
    "a.txt": b"hello\n",
    "empty.bin": b"",
    "big.bin": bytes(range(256)) * 20,
    " sp ": b"x",
    "[ 1 , 2 ]": b"",
    "[]": b"",
    "sp ace.txt": b"x",
    "plus+.txt": b"12",
    "q?.txt": b"4",
    "h#.txt": b"5",
    "pct%.txt": b"6",
    "semi;.txt": b"10",
    "eq=.txt": b"11",
    "tilde~.txt": b"13",
    "star*.txt": b"14",
    "at@.txt": b"15",
    "dollar$.txt": b"16",
    "paren(.txt": b"17",
    "brack[.txt": b"18",
    "back\\.txt": b"19",
    "colon:.txt": b"20",
    "中文.txt": b"",
    # HTML 转义后才能命中的文件（官方就是拿转义后的名字去 open）
    "e&amp;.txt": b"E",
    "quo&#39;.txt": b"Q",
    "dq&#34;.txt": b"D",
    "z&lt;&amp;&gt;.txt": b"9",
    "d&lt;/i.txt": b"I",
    "sub/inner.txt": b"",
    "amp&.txt": b"1",
    "lt<.txt": b"2",
    "gt>.txt": b"3",
    "quo'.txt": b"7",
    "dq\".txt": b"8",
}


def mkfix(root):
    d = os.path.join(root, "9901")
    shutil.rmtree(d, ignore_errors=True)
    for name, data in FILES.items():
        p = os.path.join(d, name)
        os.makedirs(os.path.dirname(p), exist_ok=True)
        with open(p, "wb") as f:
            f.write(data)
    os.makedirs(os.path.join(d, "d&lt;"), exist_ok=True)
    for dp, dns, fns in os.walk(d, topdown=False):
        for n in fns:
            os.utime(os.path.join(dp, n), (MTIME, MTIME))
        os.utime(dp, (MTIME, MTIME))
    # download/0 下的探针文件：用来验证"id 解析成 0"（无 id / id=abc 等）时确实打开的是 0 号目录。
    # 历史测试在两侧 download/0 留有不同文件（q / x 等），把原目录挪到 0.qsd_bak 备份、
    # 换成两侧完全一致的干净夹具，这样目录列表 HTML 可以逐字节断言而不是只比条目数。
    d0 = os.path.join(root, "0")
    bak0 = os.path.join(root, "0.qsd_bak")
    shutil.rmtree(bak0, ignore_errors=True)
    if os.path.isdir(d0):
        os.rename(d0, bak0)
    os.makedirs(d0)
    with open(os.path.join(d0, "zzq.txt"), "wb") as f:
        f.write(b"ZERO")
    os.utime(os.path.join(d0, "zzq.txt"), (MTIME, MTIME))
    os.utime(d0, (MTIME, MTIME))
    # 9902：id 目录不存在；9903：空目录
    shutil.rmtree(os.path.join(root, "9902"), ignore_errors=True)
    e = os.path.join(root, "9903")
    shutil.rmtree(e, ignore_errors=True)
    os.makedirs(e)
    os.utime(e, (MTIME, MTIME))


def rmfix(root):
    for i in ("9901", "9902", "9903"):
        shutil.rmtree(os.path.join(root, i), ignore_errors=True)
    d0 = os.path.join(root, "0")
    bak0 = os.path.join(root, "0.qsd_bak")
    shutil.rmtree(d0, ignore_errors=True)
    if os.path.isdir(bak0):
        os.rename(bak0, d0)


class C:
    def __init__(self, base):
        h = base.split("://", 1)[1]
        self.host, self.port = h.split(":")

    def req(self, method, path, headers=None, body=None):
        c = http.client.HTTPConnection(self.host, int(self.port), timeout=30)
        c.request(method, path, body=body, headers=headers or {})
        r = c.getresponse()
        data = r.read()
        hs = [(k.lower(), v) for k, v in r.getheaders() if k.lower() != "date"]
        hs.sort()
        c.close()
        return r.status, hs, data

    def post(self, path, obj, tok):
        bd = obj if isinstance(obj, bytes) else json.dumps(obj).encode()
        return self.req("POST", path, {"token": tok, "Content-Type": "application/json",
                                       "Content-Length": str(len(bd))}, body=bd)

    def login(self):
        bd = json.dumps({"username": USER, "password": PASS}).encode()
        st, hs, b = self.req("POST", "/api/login", {"Content-Type": "application/json",
                                                    "Content-Length": str(len(bd))}, body=bd)
        return json.loads(b)["result"]["token"]


def norm(resp):
    """环境归一：只有两处非确定性 —— Range 多段响应的 boundary 是随机的；
    getdownloadper 的错误文案带绝对下载根目录。目录夹具已由 mkfix 做成两侧一致，
    目录列表 HTML 不再做条目数归一，直接逐字节断言（PLAN 1.9）。"""
    st, hs, body = resp
    body = re.sub(rb"--[0-9a-f]{60}", b"--BOUNDARY", body)
    hs = [(k, re.sub(r"multipart/byteranges; boundary=[0-9a-f]{60}",
                     "multipart/byteranges; boundary=BOUNDARY", v)) for k, v in hs]
    for root in (DL_ORIG, DL_NEW):
        body = body.replace(root.encode(), b"<DL>")
    return st, hs, body


def cmp(tag, a, b, extra=""):
    global ok, fail
    a2, b2 = norm(a), norm(b)
    if a2 == b2:
        ok += 1
    else:
        fail += 1
        print("  DIFF %s%s\n       orig=%r\n       new =%r" % (tag, extra, a2, b2))


def main():
    mkfix(DL_ORIG)
    mkfix(DL_NEW)
    try:
        return run()
    finally:
        rmfix(DL_ORIG)
        rmfix(DL_NEW)
        print("合计 %d 项: SAME=%d DIFF=%d" % (ok + fail, ok, fail))


def run():
    co, cn = C(ORIG), C(NEW)
    to, tn = co.login(), cn.login()
    # ---------- 1) downloadtobrowser（带/不带尾斜杠） ----------
    ROUTES = ["/api/file/downloadtobrowser", "/api/file/downloadtobrowser/"]
    QS = [
        "", "?", "?x=1",
        "?id=9901", "?id=9903", "?id=9902",
        "?id=abc", "?id=-1", "?id=1.5", "?id=0x63a9", "?id=+9901", "?id=%209901",
        "?ID=9901", "?Id=9901", "?id=9901&id=9902", "?id=9902&id=9901",
        "?target=missing.txt", "?target=a.txt",
        # target 的各种值（9901 夹具）
        "?id=9901&target=a.txt",
        "?id=9901&target=empty.bin",
        "?id=9901&target=big.bin",
        "?id=9901&target=sub",
        "?id=9901&target=sub/",
        "?id=9901&target=sub/inner.txt",
        "?id=9901&target=missing.txt",
        "?id=9901&target=a.txt/",
        "?id=9901&target=./a.txt",
        "?id=9901&target=",
        "?id=9901&target=..",
        "?id=9901&target=..%2Fa.txt",
        "?id=9901&target=%2E%2E%2Fa.txt",
        "?id=9901&target=%2Fa.txt",
        "?id=9901&target=sub%2F..%2Fa.txt",
        "?id=9901&target=sub%2F..%2F..%2Fa.txt",
        "?id=9901&Target=a.txt",
        "?id=9901&TARGET=a.txt",
        "?id=9901&taget=a.txt",
        "?id=9901&target=a.txt&target=sub",
        "?id=9901&target=sub&target=a.txt",
        # 空格 / plus / 编码
        "?id=9901&target=+sp+",
        "?id=9901&target=%20sp%20",
        "?id=9901&target=sp+ace.txt",
        "?id=9901&target=sp%20ace.txt",
        "?id=9901&target=plus+.txt",
        "?id=9901&target=plus%2B.txt",
        "?id=9901&target=q%3F.txt",
        "?id=9901&target=q?.txt",
        "?id=9901&target=h%23.txt",
        "?id=9901&target=pct%25.txt",
        "?id=9901&target=pct%.txt",
        "?id=9901&target=semi%3B.txt",
        "?id=9901&target=eq%3D.txt",
        "?id=9901&target=tilde~.txt",
        "?id=9901&target=star%2A.txt",
        "?id=9901&target=at%40.txt",
        "?id=9901&target=dollar$.txt",
        "?id=9901&target=dollar%24.txt",
        "?id=9901&target=paren%28.txt",
        "?id=9901&target=brack%5B.txt",
        "?id=9901&target=back%5C.txt",
        "?id=9901&target=colon%3A.txt",
        "?id=9901&target=%E4%B8%AD%E6%96%87.txt",
        "?id=9901&target=%5B%201%20,%202%20%5D",
        "?id=9901&target=%5B%5D",
        # HTML 转义口径
        "?id=9901&target=amp%26.txt",
        "?id=9901&target=lt%3C.txt",
        "?id=9901&target=gt%3E.txt",
        "?id=9901&target=quo%27.txt",
        "?id=9901&target=dq%22.txt",
        "?id=9901&target=e%26.txt",
        "?id=9901&target=e%26amp%3B.txt",
        "?id=9901&target=z%3C%26%3E.txt",
        "?id=9901&target=z%26lt%3B%26amp%3B%26gt%3B.txt",
        "?id=9901&target=d%3C",
        "?id=9901&target=d%3C/",
        "?id=9901&target=d%3C/i.txt",
        "?id=9903&target=",
        "?id=9903&target=missing",
        "?id=9902&target=a.txt",
        "?id=9902&target=",
        # id 解析成 0 的探针（download/0/zzq.txt 两侧都有）
        "?target=zzq.txt",
        "?id=0&target=zzq.txt",
        "?id=abc&target=zzq.txt",
        "?id=-1&target=zzq.txt",
        "?id=1.5&target=zzq.txt",
        "?id=0x0&target=zzq.txt",
        "?id=+0&target=zzq.txt",
        "?id=%200&target=zzq.txt",
        "?id=00&target=zzq.txt",
        "?id=0&id=9901&target=zzq.txt",
        "?id=9901&id=0&target=zzq.txt",
        "?ID=0&target=zzq.txt",
        "?target=zzq.txt&id=9901",
    ]
    def id_of(qs):
        """和 Go 的 r.URL.Query().Get("id") + strconv.Atoi 一样：+ 是空格，
        %XX 解码，解码后必须是纯数字（带空格/小数点/0x 都当 0）。"""
        m = re.search(r"[?&]id=([^&]*)", qs)
        if not m:
            return 0
        v = urllib.parse.unquote_plus(m.group(1))
        if re.fullmatch(r"-?[0-9]+", v):
            return int(v)
        return 0

    for route in ROUTES:
        for qs in QS:
            p = route + qs
            a = co.req("GET", p, {"token": to})
            b = cn.req("GET", p, {"token": tn})
            cmp("dlb %s" % p, a, b)

    # Range / 条件请求 / HEAD
    HDRS = [
        ("Range", "bytes=1-3"),
        ("Range", "bytes=0-0"),
        ("Range", "bytes=-2"),
        ("Range", "bytes=100-"),
        ("Range", "bytes=5-2"),
        ("Range", "bytes=0-1,3-4"),
        ("Range", "bogus"),
        ("If-Modified-Since", "Mon, 01 Jan 2035 00:00:00 GMT"),
        ("If-Modified-Since", "Mon, 01 Jan 1990 00:00:00 GMT"),
        ("If-Modified-Since", "bogus"),
        ("If-Unmodified-Since", "Mon, 01 Jan 1990 00:00:00 GMT"),
        ("If-Range", "Mon, 01 Jan 1990 00:00:00 GMT"),
        ("If-None-Match", '"x"'),
        ("Accept-Encoding", "gzip"),
    ]
    for route in ROUTES:
        for hk, hv in HDRS:
            for tgt in ("a.txt", "big.bin", "empty.bin"):
                p = route + "?id=9901&target=" + tgt
                h = {"token": "%s", hk: hv}
                a = co.req("GET", p, {"token": to, hk: hv})
                b = cn.req("GET", p, {"token": tn, hk: hv})
                cmp("dlb %s %s=%s" % (tgt, hk, hv), a, b)
        for tgt in ("a.txt", "sub"):
            p = route + "?id=9901&target=" + tgt
            a = co.req("HEAD", p, {"token": to})
            b = cn.req("HEAD", p, {"token": tn})
            cmp("dlb HEAD %s %s" % (route, tgt), a, b)
    # If-Range + Range 组合
    for route in ROUTES:
        p = route + "?id=9901&target=big.bin"
        hh = {"token": "%s", "Range": "bytes=1-3", "If-Range": "Mon, 01 Jan 1990 00:00:00 GMT"}
        cmp("dlb %s ifrange old" % route,
            co.req("GET", p, {"token": to, "Range": "bytes=1-3",
                              "If-Range": "Mon, 01 Jan 1990 00:00:00 GMT"}),
            cn.req("GET", p, {"token": tn, "Range": "bytes=1-3",
                              "If-Range": "Mon, 01 Jan 1990 00:00:00 GMT"}))
        cmp("dlb %s ifrange new" % route,
            co.req("GET", p, {"token": to, "Range": "bytes=1-3",
                              "If-Range": "Mon, 01 Jan 2035 00:00:00 GMT"}),
            cn.req("GET", p, {"token": tn, "Range": "bytes=1-3",
                              "If-Range": "Mon, 01 Jan 2035 00:00:00 GMT"}))

    # POST 带 JSON body（官方只认 query，body 里的 id/target 应被忽略）
    for route in ROUTES:
        for qs in ("?id=9901&target=a.txt", "?id=9901", "?id=9902", ""):
            body = {"id": 9901, "target": "sub", "size": 6}
            cmp("dlb POST %s%s" % (route, qs),
                co.post(route + qs, body, to), cn.post(route + qs, body, tn),
                )

    # ---------- 2) screenshot/get（离线：id 只从 query 取） ----------
    SQ = [
        "", "?", "?x=1",
        "?id=0", "?id=1", "?id=-1", "?id=abc", "?id=1.5", "?id=63a9", "?id=+1", "?id=%201",
        "?id=0x1", "?ID=1", "?Id=1",
        "?id=1&quality=big", "?id=1&quality=normal", "?id=1&quality=small",
        "?id=1&quality=unknown", "?id=1&quality=", "?id=1&Quality=big",
        "?quality=big", "?quality=big&id=1",
        "?id=1&id=2", "?id=2&id=1",
        "?id=1&quality=big&quality=small",
    ]
    for qs in SQ:
        p = "/api/screenshot/get" + qs
        cmp("scr %s GET" % p, co.req("GET", p, {"token": to}),
            cn.req("GET", p, {"token": tn}))
        body = {"id": 1, "quality": "big"}
        cmp("scr %s POST" % p, co.post(p, body, to), cn.post(p, body, tn))

    # ---------- 3) file/getdownloadper（POST JSON body 口径） ----------
    GDP = [{}, {"id": 9901, "target": "a.txt"}, {"id": 9901, "target": "a.txt", "size": 6},
           {"id": 9901, "target": "a.txt", "size": 3}, {"id": 9901, "target": "a.txt", "size": 100},
           {"id": 9901, "target": "a.txt", "size": 0}, {"id": 9901, "target": "a.txt", "size": -1},
           {"id": 9901, "target": "a.txt", "size": "6"}, {"id": 9901, "target": "a.txt", "size": "abc"},
           {"id": 9901, "target": "missing", "size": 6}, {"id": 9902, "target": "a.txt", "size": 6},
           {"id": 9901, "target": "sub", "size": 6}, {"id": 9901, "target": "big.bin", "size": 5120},
           {"id": 9901, "target": "big.bin", "size": 1000}, {"id": 9901, "target": "empty.bin", "size": 0},
           {"id": 9901, "target": "empty.bin", "size": 5},
           {"id": 9901, "target": "a.txt", "size": 6, "fileSize": 6, "total": 6},
           {"ID": 9901, "target": "a.txt", "size": 6},
           {"id": 9901, "Target": "a.txt", "size": 6},
           {"id": 9901, "target": "", "size": 6},
           {"id": 9901, "target": "sub/inner.txt", "size": 6},
           {"id": 0, "target": "missing", "size": 6},
           {"id": 9901, "target": "a.txt", "size": 6.0},
           {"id": 9901, "target": "a.txt", "size": True}
           ]
    for b in GDP:
        cmp("gdp %s" % json.dumps(b), co.post("/api/file/getdownloadper", b, to),
            cn.post("/api/file/getdownloadper", b, tn))
    # query 口径（GET 与带 query 的 POST）
    for qs in ("", "?id=9901&target=a.txt&size=6", "?id=9901&target=a.txt", "?id=9902&target=a.txt&size=6",
               "?id=9901&target=sub&size=6", "?id=9901&target=a.txt&size=abc"):
        for m in ("GET", "POST"):
            if m == "GET":
                a = co.req("GET", "/api/file/getdownloadper" + qs, {"token": to})
                n = cn.req("GET", "/api/file/getdownloadper" + qs, {"token": tn})
            else:
                a = co.post("/api/file/getdownloadper" + qs, {}, to)
                n = cn.post("/api/file/getdownloadper" + qs, {}, tn)
            cmp("gdp %s %s" % (m, qs), a, n)
    return 0


if __name__ == "__main__":
    sys.exit(main())
