#!/usr/bin/env python3
"""compare.py —— 原程序(8083) 与重建版(18084) 逐接口对拍。

用法（容器内）: sh /w/dev/cmp/run.sh && cd /w/rebuild && python3 compare.py
前提: 两个服务用同一份 db 快照启动（由 run.sh 负责）。
     每轮对拍前都要重新 run.sh —— 上一轮绑住的监听端口会让 add 变成 start error。

两个服务在同一个 netns 里，监听端口会互相抢：重建版统一把监听端口 +PORT_OFFSET，
比较列表时再还原（连接地址不使用偏移，所以载荷字节仍然可比）。

比较原则：
  * 只比较语义：JSON 键集合、DB 数据（按 Id 排序）、生成载荷字节、错误文案
  * token 各自签发，天然不同，不比较
  * 先比只读接口，再做写操作，写后再比一次，避免状态漂移造成假 diff
"""
import json
import re
import socket
import sys
import threading
import urllib.error
import urllib.request as u

ORIG = "http://127.0.0.1:8083"
NEW = "http://127.0.0.1:18084"
USER, PASS = "admin", "qwe123qwe"

ok = fail = 0


def post(base, path, body, tok=None):
    req = u.Request(base + path, data=json.dumps(body).encode(),
                    headers={"Content-Type": "application/json"})
    if tok:
        req.add_header("token", tok)
    try:
        with u.urlopen(req, timeout=180) as r:
            raw = r.read()
        return json.loads(raw) if raw else {"code": r.status, "message": "<empty>"}
    except urllib.error.HTTPError as e:
        return {"code": e.code, "message": "<http %d>" % e.code}


def get(base, path, tok=None):
    req = u.Request(base + path)
    if tok:
        req.add_header("token", tok)
    try:
        with u.urlopen(req, timeout=180) as r:
            return r.read()
    except urllib.error.HTTPError as e:
        return ("<http %d> %s" % (e.code, e.read()[:80])).encode()


def head(base, path, tok):
    """只取响应头（同名头合并成字符串）。"""
    req = u.Request(base + path)
    req.add_header("token", tok)
    with u.urlopen(req, timeout=300) as r:
        h = dict(r.headers.items())
        r.read()
    # Date / Last-Modified 每次请求都变，只比较"有没有"和其余键
    return {k: v for k, v in h.items() if k not in ("Date", "Last-Modified")} | \
           {"_lm": "Last-Modified" in h, "_ar": h.get("Accept-Ranges")}


def login(base):
    return post(base, "/api/login", {"username": USER, "password": PASS})["result"]["token"]


def brief(v, n=260):
    s = v if isinstance(v, (bytes, str)) else json.dumps(v, ensure_ascii=False, sort_keys=True)
    if isinstance(v, bytes):
        if len(v) > 512:
            return "<%d bytes>" % len(v)
        try:
            s = v.decode()
        except UnicodeDecodeError:
            return "<%d bytes> %s" % (len(v), v[:24].hex())
    return s if len(s) <= n else s[:n] + "…"


def dep(s):
    """抹掉文案里不可比的部分：

    * 监听端口——两边按 PORT_OFFSET 错开；
    * "listener <id>" 里的 id——进程内计数器，失败的 add 也吃号，而 smoke.py 只
      打重建版，两边跑过的请求数本来就对不齐。
    """
    if not isinstance(s, str):
        return s
    s = LID_RE.sub("listener <id>", PORT_RE.sub("0.0.0.0:<p>", s))
    # 错误文案里带绝对下载目录（两个服务的 cwd 不同）
    return re.sub(r"/\w[^\s:]*?/download/", "download/", s)


def raw(base, path, tok):
    """取 (状态码, 正文前 40 字节, Content-Disposition)，用于非 JSON 响应。"""
    req = u.Request(base + path, data=b"{}", headers={"Content-Type": "application/json"})
    if tok:
        req.add_header("token", tok)

    class NoRedir(urllib.request.HTTPRedirectHandler if False else object):
        pass

    try:
        op = u.build_opener(_NoRedirect)
        with op.open(req, timeout=30) as r:
            return (r.status, r.read(40).decode("latin1"), r.headers.get("Content-Disposition"))
    except urllib.error.HTTPError as e:
        return (e.code, e.headers.get("Location"), e.headers.get("Content-Disposition"))


class _NoRedirect(urllib.request.HTTPRedirectHandler if hasattr(urllib, "request") else object):
    def redirect_request(self, *a, **kw):
        return None


def static(base, path):
    """取静态资源的 (状态码, md5, Content-Type, Cache-Control)，忽略 Last-Modified/Date。"""
    import hashlib
    req = u.Request(base + path, headers={"Authorization": "Basic " +
                    __import__("base64").b64encode(("%s:%s" % (USER, PASS)).encode()).decode()})

    try:
        with u.build_opener(_NoRedirect).open(req, timeout=30) as r:
            body = r.read()
            return (r.status, hashlib.md5(body).hexdigest(), len(body),
                    r.headers.get("Content-Type"), r.headers.get("Cache-Control"))
    except urllib.error.HTTPError as e:
        return (e.code, None, 0, e.headers.get("Content-Type"), e.headers.get("Cache-Control"))


def check(name, a, b):
    global ok, fail
    if dep(a) == dep(b):
        ok += 1
        print("  OK   %s" % name)
        return True
    fail += 1
    if isinstance(a, list) and isinstance(b, list):
        for x, y in zip(a, b):
            if x != y:
                dx = x if isinstance(x, dict) else {}
                dy = y if isinstance(y, dict) else {}
                a = {k: (dx.get(k), dy.get(k)) for k in set(dx) | set(dy) if dx.get(k) != dy.get(k)}
                b = "<差异字段>"
                break
    print("  DIFF %s\n    原: %s\n    新: %s" % (name, brief(a), brief(b)))
    return False


def sorted_items(res, keep_id=True):
    """按内容排序；默认保留 Id。Id 由两个库各自自增分配，跨库比较时可忽略。"""
    items = (res.get("result") or {}).get("items") or []
    if keep_id:
        return sorted(items, key=lambda x: x.get("Id", 0))
    out = []
    for it in items:
        it = dict(it)
        it.pop("Id", None)
        out.append(it)
    return sorted(out, key=lambda x: json.dumps(x, sort_keys=True, ensure_ascii=False))


def mask_items(res, side="orig", keep_id=False):
    """列表对拍：去掉 Id（各自自增）、把随机字段换成定长占位。

    VerifyKey 是服务端每行随机生成的 16 位串，两边先后创建必然不同，遮掉它但保留长度。
    """
    items = (res.get("result") or {}).get("items") or []
    out = []
    for it in items:
        if side == "new":
            it = shift_port(it)
        if not keep_id:
            it.pop("Id", None)
        if "VerifyKey" in it:
            it["VerifyKey"] = "<%d>" % len(it["VerifyKey"] or "")
        # Rate.PyZh_GL 是每客户端一条令牌桶的**实时余量**：满值 ↔ 0 的切换取决于
        # "本进程什么时候第一次看见它/有没有被服务过请求"，两边跑过的请求序列根本不同，
        # 这个值天然对不齐（第 42 轮实测：同一台机器连续读它就会从 16777216 变 0）。
        # 真正钉住它的是 e2e 的两条用例（新客户端满值、服务过一次后为 0）。
        if isinstance(it.get("Rate"), dict) and "PyZh_GL" in it["Rate"]:
            it["Rate"]["PyZh_GL"] = "<rate>"
        out.append(it)
    return sorted(out, key=lambda x: json.dumps(x, sort_keys=True, ensure_ascii=False))


PORT_OFFSET = 8000
PORT_RE = re.compile(r"0\.0\.0\.0:\d+")
LID_RE = re.compile(r"listener \d+")


def shift_port(it):
    """把重建版的端口减回原程序的值（只用于列表比较）。"""
    it = dict(it)
    if isinstance(it.get("Port"), int) and it["Port"] >= 2 * PORT_OFFSET:
        it["Port"] -= PORT_OFFSET
    # ListenAddr / ConnectAddr 都要还原：种子 listener 的端口在 run.sh 里整体 +8000，
    # 只还原 ListenAddr 的话 ConnectAddr 会一直差 8000。
    for k in ("ListenAddr", "ConnectAddr", "WsConnectAddr"):
        addr = it.get(k) or ""
        if ":" not in addr:
            continue
        host, port = addr.rsplit(":", 1)
        # 只有重建版那批被搬过的端口（>= 2*OFFSET）才需要还原
        if port.isdigit() and int(port) >= 2 * PORT_OFFSET:
            it[k] = "%s:%d" % (host, int(port) - PORT_OFFSET)
    return it


def add_body(side, body):
    """重建版的端口加偏移，避免与原程序抢端口（两边同一个 netns）。"""
    if side != "new":
        return body
    body = dict(body)
    if isinstance(body.get("Port"), int):
        body["Port"] += PORT_OFFSET
    if "ListenAddr" not in body:
        return body
    addr = body["ListenAddr"]
    if ":" in addr:
        host, port = addr.rsplit(":", 1)
        if port.isdigit():
            body["ListenAddr"] = "%s:%d" % (host, int(port) + PORT_OFFSET)
    return body


def shape(v):
    """递归返回"键的顺序"，用于逐字节级别地比对 JSON 布局。"""
    if isinstance(v, dict):
        return [(k, shape(x)) for k, x in v.items()]
    if isinstance(v, list):
        return [shape(v[0])] if v else []
    return None


def shape_of(resp):
    return shape(resp.get("result"))


# 测试留下的记录都以这些前缀/名字打标（cleanup 时删掉，保证每轮起点一致）。
# 注意 cmp-* 一族要全覆盖：漏掉一个（比如 cmp-dns）就会一轮轮攒下来，
# 后续 listener/list 的条数对拍就会飘。
TEST_MARKS = {"probe", "snake", "camel", "short", "cap", "smoke2", "smoke-dup",
              "fz", "nomode", "busy", "a", "b"}


def is_junk(remark):
    r = (remark or "").strip()
    return r in TEST_MARKS or r.startswith(("cmp", "smoke", "fuzz", "t-"))


def cleanup(base, tok):
    """把历史测试产生的垃圾记录删掉，保证两边起点一致。"""
    for path, del_path in (("/api/listener/list", "/api/listener/del"),
                           ("/api/tunnel/list", "/api/tunnel/del")):
        for it in sorted_items(post(base, path, {"page": 1, "pageSize": 99}, tok)):
            junk = is_junk(it.get("Remark")) or (it.get("ListenAddr") == "" and it.get("Port") in (0, None)
                                                 and it.get("ConnectAddr") == "")
            if junk and it.get("Id"):
                post(base, del_path, {"id": it["Id"]}, tok)
    for it in sorted_items(post(base, "/api/client/list", {"page": 1, "pageSize": 99}, tok)):
        if is_junk(it.get("Remark")) and it.get("Id"):
            post(base, "/api/client/dellist", {"ids": [it["Id"]]}, tok)


def main():
    to, tn = login(ORIG), login(NEW)
    cleanup(ORIG, to)
    cleanup(NEW, tn)

    print("== 只读接口")
    check("/api/setting/get", post(ORIG, "/api/setting/get", {}, to), post(NEW, "/api/setting/get", {}, tn))
    check("/api/runner/list", post(ORIG, "/api/runner/list", {}, to), post(NEW, "/api/runner/list", {}, tn))
    for path in ("/api/client/list", "/api/listener/list", "/api/tunnel/list"):
        check(path, mask_items(post(ORIG, path, {"page": 1, "pageSize": 50}, to)),
              mask_items(post(NEW, path, {"page": 1, "pageSize": 50}, tn), "new"))

    print("== runplugin 错误路径（不依赖客户端）")
    for body in ({"id": 999, "pluginName": "x.exe"},
                 {"id": 2, "pluginName": "x.exe", "procArg": ""},
                 {"id": 2, "pluginName": "y.dll", "procArg": "-k v"},
                 {"id": 2, "pluginName": "nope.so"},
                 {"id": 2, "pluginName": "../conf/conf.ini"}):
        check("runplugin %s" % body,
              json.dumps(post(ORIG, "/api/runner/runplugin", body, to)),
              json.dumps(post(NEW, "/api/runner/runplugin", body, tn)))

    print("== 静态前端（basic 认证 + 逐字节）")
    for path in ("/index.html", "/app.config.js", "/logo.png", "/favicon.ico",
                 "/assets/v--1HU_l7.js", "/resource/tinymce/skins/ui/oxide/content.min.css"):
        check("static " + path, static(ORIG, path), static(NEW, path))

    print("== 本地下载接口（不依赖客户端）")
    for body in ({"id": 1, "target": "nofile.bin"},
                 {"id": 1, "target": "nofile.bin", "size": 1000}):
        check("getdownloadper %s" % body,
              json.dumps(post(ORIG, "/api/file/getdownloadper", body, to)),
              json.dumps(post(NEW, "/api/file/getdownloadper", body, tn)))
    check("downloadtobrowser 缺文件/带斜杠", raw(ORIG, "/api/file/downloadtobrowser/?id=1&target=nofile.bin", to),
          raw(NEW, "/api/file/downloadtobrowser/?id=1&target=nofile.bin", tn))
    check("downloadtobrowser 缺文件/不带斜杠(301)", raw(ORIG, "/api/file/downloadtobrowser?id=1", to),
          raw(NEW, "/api/file/downloadtobrowser?id=1", tn))

    print("== 响应键顺序（结构体顺序 vs map 字典序）")
    for path, body in (("/api/client/list", {"page": 1, "pageSize": 50}),
                       ("/api/listener/list", {"page": 1, "pageSize": 50}),
                       ("/api/tunnel/list", {"page": 1, "pageSize": 50}),
                       ("/api/runner/list", {}),
                       ("/api/dashboard/info", {}),
                       ("/api/setting/get", {}),
                       ("/api/login", {"username": USER, "password": PASS})):
        ro = post(ORIG, path, body, to)
        rn = post(NEW, path, body, tn)
        check(path + " 键顺序", shape_of(ro), shape_of(rn))

    print("== dashboard")
    do = post(ORIG, "/api/dashboard/info", {}, to)["result"]
    dn = post(NEW, "/api/dashboard/info", {}, tn)["result"]
    check("keys", sorted(do), sorted(dn))
    for k in ("version", "clientCount", "listenerCount", "clientNum", "licTime", "vip"):
        check("value." + k, do.get(k), dn.get(k))

    print("== 写接口（两边同样参数）")
    ops = [
        ("/api/listener/add", {"Mode": "tcp", "ListenAddr": "0.0.0.0:9111",
                               "ConnectAddr": "10.9.9.9:9111", "Vkey": "vvvvvvvvvvvvvvvv",
                               "EncryptSalt": "ssssssss", "Remark": "cmp", "DisconnectTimeout": 30,
                               "PingInterval": 10}),
        ("/api/listener/add", {"Mode": "tcp"}),
        ("/api/listener/add", {"Mode": "ws", "ListenAddr": "0.0.0.0:9223",
                               "WsConnectAddr": "ws://10.9.9.9:9223/ws", "Vkey": "w" * 16,
                               "EncryptSalt": "salt", "Remark": "cmp-ws"}),
        ("/api/listener/add", {"Mode": "kcp", "ListenAddr": "0.0.0.0:9224",
                               "ConnectAddr": "10.9.9.9:9224", "Vkey": "k" * 16,
                               "EncryptSalt": "salt", "Remark": "cmp-kcp"}),
        ("/api/listener/add", {"Mode": "dns", "ListenAddr": "0.0.0.0:9403",
                               "DNSDomain": "d.example.com", "PublicDNS": "8.8.8.8",
                               "Vkey": "d" * 16, "EncryptSalt": "salt", "Remark": "cmp-dns"}),
        ("/api/listener/add", {"Mode": "ws", "ListenAddr": "0.0.0.0:9225",
                               "WsConnectAddr": "http://10.9.9.9:9225/ws", "Vkey": "x" * 16,
                               "Remark": "cmp-ws-bad"}),
        ("/api/listener/add", {"Mode": "ws", "ListenAddr": "0.0.0.0:9226", "Vkey": "y" * 16,
                               "Remark": "cmp-ws-empty"}),
        ("/api/client/add", {"ip": "127.0.0.1", "port": 1, "tp": "tcp", "remark": "cmp"}),
        ("/api/client/add", {"port": 1, "remark": "cmp"}),
        ("/api/tunnel/add", {"ClientId": 2, "Mode": "socks5", "Port": 9101, "Remark": "cmp"}),
    ]
    for path, body in ops:
        ro = post(ORIG, path, body, to)
        rn = post(NEW, path, add_body("new", body), tn)
        check(path + " code", ro.get("code"), rn.get("code"))
        check(path + " msg", ro.get("message"), rn.get("message"))

    for path in ("/api/client/list", "/api/listener/list", "/api/tunnel/list"):
        check(path + " (after)", mask_items(post(ORIG, path, {"page": 1, "pageSize": 50}, to)),
              mask_items(post(NEW, path, {"page": 1, "pageSize": 50}, tn), "new"))

    print("== 备注/删除/启停")
    cases = [
        ("/api/listener/editremark", {"id": 1, "remark": "cmp-remark"}),
        ("/api/listener/start", {"id": 1}),
        ("/api/listener/stop", {"id": 1}),
        ("/api/listener/start", {"id": 99999}),
        ("/api/listener/edit", {"Id": 99999, "Mode": "tcp"}),
        ("/api/tunnel/editremark", {"id": 99999, "remark": "x"}),
        ("/api/tunnel/start", {"id": 99999}),
        ("/api/client/editremark", {"id": 99999, "remark": "x"}),
        ("/api/client/delfile", {"id": 1, "file": "x"}),
        ("/api/client/delprocess", {"id": 1, "pid": 1}),
        ("/api/listener/del", {"id": 99999}),
        ("/api/tunnel/del", {"id": 99999}),
        ("/api/client/dellist", {"ids": [99999]}),
    ]
    for path, body in cases:
        ro, rn = post(ORIG, path, body, to), post(NEW, path, body, tn)
        check(path + " " + json.dumps(body, ensure_ascii=False), (ro.get("code"), ro.get("message")),
              (rn.get("code"), rn.get("message")))

    print("== 客户端 add 的连通性检查（dial 失败 / 连上即断 / 连上但沉默）")
    # 连上就关的临时服务：两边各接一次，期望都回 "EOF"
    srv = socket.socket()
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("127.0.0.1", 0))
    srv.listen(4)
    fast_port = srv.getsockname()[1]

    def accept_twice():
        for _ in range(2):
            try:
                c, _ = srv.accept()
                c.close()
            except OSError:
                return

    threading.Thread(target=accept_twice, daemon=True).start()
    for ip, port, label in ((("127.0.0.1"), 1, "拒绝"),
                            ("127.0.0.1", fast_port, "连上即断开")):
        body = {"ip": ip, "port": port, "tp": "tcp", "remark": "conn"}
        ro = post(ORIG, "/api/client/add", body, to)
        rn = post(NEW, "/api/client/add", body, tn)
        # net 错误里带临时端口，遮掉 127.0.0.1:XXXXX->
        hide = re.sub
        fmt = (lambda m: hide(r"127\.0\.0\.1:\d+->", "127.0.0.1:L->", m or ""))
        check("client/add %s" % label, (ro.get("code"), fmt(ro.get("message"))),
              (rn.get("code"), fmt(rn.get("message"))))

    print("== 依赖 core 通道的接口（离线文案）")
    for path, body in [
        ("/api/file/ls", {"id": 1, "path": "/"}),
        ("/api/file/cat", {"id": 1, "path": "/etc/hostname"}),
        ("/api/file/getdisk", {"id": 1}),
        ("/api/terminal/shell", {"id": 1, "command": "id"}),
        ("/api/install/install", {"id": 1, "path": "/tmp/x"}),
        ("/api/runner/runplugin", {"id": 1, "pluginName": "gost.x64.so", "procArg": ""}),
    ]:
        ro, rn = post(ORIG, path, body, to), post(NEW, path, body, tn)
        check(path, (ro.get("code"), ro.get("message")), (rn.get("code"), rn.get("message")))

    print("== 客户端生成（全矩阵逐字节：kind × mode × arch）")
    def key(it):
        return (it.get("ListenAddr"), it.get("ConnectAddr"), it.get("Mode"),
                it.get("Vkey"), it.get("EncryptSalt"))

    def pair(base, tok):
        raw = sorted_items(post(base, "/api/listener/list", {"page": 1, "pageSize": 99}, tok))
        return {key(it): it["Id"] for it in raw}, {key(it): it for it in raw}

    po, lo = pair(ORIG, to)
    pn, ln = pair(NEW, tn)

    ALL_ARCH = ["linux_amd64", "linux_arm64", "linux_arm", "linux_i386",
                "windows_amd64.exe", "windows_i386.exe", "darwin_amd64", "darwin_arm64"]
    SC_ARCH = ["windows_amd64.bin", "windows_amd64.c", "windows_amd64.exe",
               "windows_amd64.raw.txt", "windows_i386.bin", "windows_i386.c",
               "windows_i386.exe", "windows_i386.raw.txt"]
    DLL_ARCH = ["windows_amd64.dll", "windows_i386.dll"]
    plan = {"stage": ALL_ARCH, "stageless": ALL_ARCH, "shellcode": SC_ARCH, "dll": DLL_ARCH}
    for kind, archs in plan.items():
        for k, lid in sorted(po.items(), key=lambda kv: str(kv[0])):
            lid2 = pn.get(k)
            if lid2 is None:
                continue
            for arch in archs:
                p1 = "/api/download/%s?arch=%s&id=%d" % (kind, arch, lid)
                p2 = "/api/download/%s?arch=%s&id=%d" % (kind, arch, lid2)
                check("%s %s @%s" % (kind, arch, k[2]), get(ORIG, p1, to), get(NEW, p2, tn))

    print("== 客户端生成（listen / listendll：显式参数）")
    QV = "host=10.20.30.40&port=47806&vkey=0123456789abcdef&salt=SALTSALT"
    for kind in ("listen", "listendll"):
        for tp in ("tcp", "ws", "kcp", "dns", "oss"):
            for arch in ("linux_amd64", "linux_arm64", "windows_amd64.exe", "windows_i386.dll"):
                p1 = "/api/download/%s?%s&tp=%s&arch=%s" % (kind, QV, tp, arch)
                check("%s %s %s" % (kind, tp, arch), get(ORIG, p1, to), get(NEW, p1, tn))
    for extra in ("&ebpf=1", "&ebpf=true"):
        p1 = "/api/download/listen?%s&tp=tcp&arch=linux_arm64%s" % (QV, extra)
        check("listen tcp linux_arm64%s" % extra, get(ORIG, p1, to), get(NEW, p1, tn))
    # upx 走外部 upx 可执行文件，官方是内置打包器（且每次结果字节都不同），只比"确实变小了"
    p1 = "/api/download/listen?%s&tp=tcp&arch=linux_arm64&upx=1" % QV
    a, b = get(ORIG, p1, to), get(NEW, p1, tn)
    check("listen tcp linux_arm64&upx=1 体积不增大",
          len(a) <= 7471104, len(b) <= 7471104)

    print("== 客户端生成（错误文案）")
    errs = [
        "/api/download/stage?arch=windows_amd64&id=%d",
        "/api/download/stage?arch=windows_amd64.dll&id=%d",
        "/api/download/shellcode?arch=windows_amd64&id=%d",
        "/api/download/dll?arch=windows_amd64&id=%d",
        "/api/download/stageless?arch=windows_amd64&id=%d",
        "/api/download/stage?arch=linux_amd64&id=99999",
        "/api/download/stageless?id=99999",
        "/api/download/stage?id=%d",
        "/api/download/BadKind?id=%d",
        "/api/download/stage?arch=linux.sh&id=%d",
        "/api/download/listendll?arch=linux.sh",
        "/api/download/listen?tp=tcp&host=1.2.3.4&port=80&vkey=v&salt=s",
        "/api/download/listen?arch=loader&tp=tcp",
        "/api/download/dll?arch=loader",
        "/api/download/listendll?arch=loader",
        "/api/download/ebpf",
        "/api/download/script",
        "/api/unknown/path",
    ]
    k0 = sorted(po, key=str)[0]
    for tpl in errs:
        p1 = tpl % po[k0] if "%d" in tpl else tpl
        p2_ = tpl % pn[k0] if "%d" in tpl else tpl
        # 未知 kind 走静态兜底，需按 404 语义比较
        check(tpl.replace("&id=%d", ""), get(ORIG, p1, to), get(NEW, p2_, tn))

    print("== 客户端生成（响应头）")
    for kind, arch in (("stage", "linux_amd64"), ("dll", "windows_amd64.dll"),
                       ("shellcode", "windows_i386.c")):
        lid = sorted(po.values())[0]
        lid2 = sorted(pn.values())[0]
        h1 = head(ORIG, "/api/download/%s?arch=%s&id=%d" % (kind, arch, lid), to)
        h2 = head(NEW, "/api/download/%s?arch=%s&id=%d" % (kind, arch, lid2), tn)
        check("%s %s 响应头" % (kind, arch), h1, h2)

    # 收尾再清一遍：compare 自己会 add 一堆 Remark 以 cmp 开头的 listener/tunnel/client，
    # 留着的话紧跟着跑 fuzz 就会因为"多出来的行 + Id 不一样"整片 DIFF（Id 是各进程
    # 按"库内 max+1"分配的，两边库里剩的行不同 → 新记录的 Id 也不同）。
    cleanup(ORIG, to)
    cleanup(NEW, tn)

    print("\n合计: OK=%d DIFF=%d" % (ok, fail))
    return 1 if fail else 0


if __name__ == "__main__":
    sys.exit(main())
