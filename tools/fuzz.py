#!/usr/bin/env python3
"""fuzz.py —— 对每条路由喂一批"边界/错误"输入，比较原程序(8083)与重建版(18084)的响应。

不需要客户端在线：绝大多数路由在参数缺失/非法时就走完自己的判定链，正好能把
错误文案、判定顺序、字段校验全部对出来。

用法（容器内）: sh /w/dev/cmp/run.sh && cd /w/rebuild && python3 tools/fuzz.py
"""
import json
import os
import re
import sys
import urllib.error
import urllib.request as u

ORIG = "http://127.0.0.1:8083"
NEW = "http://127.0.0.1:18084"
USER, PASS = "admin", "qwe123qwe"

PORT_RE = re.compile(r"0\.0\.0\.0:\d+")
# ConnectAddr / WsConnectAddr 里的端口（重建版整体 +8000，见 dev/cmp/run.sh）
ADDR_RE = re.compile(r"(127\.0\.0\.1|10\.\d+\.\d+\.\d+|localhost):\d+")
WS_RE = re.compile(r"(ws{1,2}://[^\s\"]+):\d+")
# cpu/disk 是环境相关采样值（cpu 是非阻塞采样、disk 随宿主机变化），比数值没意义
ENV_INT_RE = re.compile(r'"(cpu|disk)":\d+')
# tcpC/udpCount/socks5Count 是"本进程见过多少次该模式的隧道 add"，只增不减、重启归零：
# 它的绝对值取决于此前跑过多少用例（compare/smoke 都会 add 隧道），所以只在这里遮掉；
# 真正的语义（add → +1、del → 不回退、端口占不上则不计数）由 compare.py 负责核对。
TCOUNT_RE = re.compile(r'"(tcpC|udpCount|socks5Count)":\d+')
# load 是宿主机负载采样（load1/5/15 每次都不同），跟 cpu/disk 一样只遮数值。
LOAD_RE = re.compile(r'"load":"\{\\"load1\\":[0-9.]+,\\"load5\\":[0-9.]+,\\"load15\\":[0-9.]+\}"')
# Rate.PyZh_GL 是令牌桶余量，只在进程启动后很短一段时间里有值（见 README 第 7 轮），
# 这里当"时间相关值"遮掉；它的取值规则由 compare.py（顺序固定）负责核对。
RATE_RE = re.compile(r'"PyZh_GL":\d+')
# 两边 web 端口本来就不一样（8083 / 18084），dashboard 的 web_port 是当前端口号，
# 属于测试环境差异而不是实现差异。
WEBPORT_RE = re.compile(r'"web_port":"\d+"')
LID_RE = re.compile(r"listener \d+")
DL_RE = re.compile(r"/\w[^\s:]*?/download/")


# 重建版的端口整体 +8000（见 dev/cmp/run.sh），隧道列表里的 Port 也要还原。
TPORT_RE = re.compile(r'("Port":)(\d+)')


def _tport(m):
    n = int(m.group(2))
    if n >= 2 * 8000:
        n -= 8000
    return m.group(1) + str(n)


def dep(s):
    s = TPORT_RE.sub(_tport, s)
    s = PORT_RE.sub("0.0.0.0:<p>", s)
    s = ADDR_RE.sub(r"\1:<p>", s)
    s = WS_RE.sub(r"\1:<p>", s)
    s = LID_RE.sub("listener <id>", s)
    s = ENV_INT_RE.sub(r'"\1":<n>', s)
    s = RATE_RE.sub('"PyZh_GL":<rate>', s)
    s = WEBPORT_RE.sub('"web_port":"<p>"', s)
    s = LOAD_RE.sub('"load":"<l>"', s)
    s = TCOUNT_RE.sub(r'"\1":<c>', s)
    return DL_RE.sub("download/", s)


def bump_port(body):
    """同一个 netns 里两边会抢同一个端口：重建版的端口整体 +8000（同 dev/cmp/run.sh）。

    body 里带 Port 的用例（tunnel/add、tunnel/edit）必须错开，否则先绑的那边成功、
    后绑的失败 —— 失败路径不落库也不计数，`tcpC`/`udpCount`/`socks5Count` 和
    `tunnel/list` 的 Id 就会一边加一边不加，跑出假 DIFF。
    listener/add 的 ListenAddr/ConnectAddr 同理（第 83 轮起重建版对任何 Mode 都会
    真去绑端口，和官方一样 —— 不 +8000 两边就会抢同一个端口）。
    """
    if not isinstance(body, dict):
        return body
    if isinstance(body.get("Port"), int) and body["Port"] > 0:
        body = dict(body)
        body["Port"] += 8000
    for k in ("ListenAddr", "ConnectAddr"):
        v = body.get(k)
        if isinstance(v, str) and ":" in v:
            h, p = v.rsplit(":", 1)
            if p.isdigit() and int(p) > 0:
                if body is not None:
                    body = dict(body)
                body[k] = "%s:%d" % (h, int(p) + 8000)
    return body


def post(base, path, body, tok=None, timeout=30):
    req = u.Request(base + path, data=json.dumps(body).encode(),
                    headers={"Content-Type": "application/json"})
    if tok:
        req.add_header("token", tok)
    try:
        with u.urlopen(req, timeout=timeout) as r:
            raw = r.read()
        return raw.decode("utf-8", "replace")
    except urllib.error.HTTPError as e:
        return "<http %d>" % e.code
    except Exception as e:  # noqa: BLE001
        return "<%s>" % type(e).__name__


def ids(base, tok, path):
    """取某列表接口当前所有 Id（用于跑完把测试新增的记录删掉）。"""
    try:
        d = json.loads(post(base, path, {"page": 1, "pageSize": 99}, tok))
        return {x["Id"] for x in (d.get("result", {}).get("items") or []) if x.get("Id")}
    except Exception:  # noqa: BLE001
        return set()


# 上一轮 compare/smoke/routes_diff 留下的垃圾记录会污染 `total` 这类计数用例，
# 所以开跑前先按 Remark 前缀清一遍（谓词与 compare.py 的 is_junk 一致）。
JUNK = ("cmp", "smoke", "fuzz", "t-", "probe", "fz")


def clean_junk(base, tok):
    for path, del_path in LISTS[:2]:
        try:
            d = json.loads(post(base, path, {"page": 1, "pageSize": 99}, tok))
        except Exception:  # noqa: BLE001
            continue
        for it in (d.get("result", {}).get("items") or []):
            r = (it.get("Remark") or "").strip()
            if not r.startswith(JUNK):
                continue
            # 种子记录（cmp/cmp-remark/cmp-ws...）保留，只清空壳和本工具造的
            if r in ("cmp", "cmp-remark", "cmp-ws", "cmp-kcp", "cmp-dns"):
                continue
            if it.get("Id"):
                post(base, del_path, {"id": it["Id"]}, tok)


def sweep(base, tok, path, del_path, before):
    """删掉本次跑出来的新记录，保证重复跑 fuzz 不会越积越多（否则计数类用例会飘）。"""
    for i in sorted(ids(base, tok, path) - before):
        post(base, del_path, {"id": i}, tok)


def login(base):
    return json.loads(post(base, "/api/login", {"username": USER, "password": PASS}))["result"]["token"]


LISTS = (("/api/listener/list", "/api/listener/del"),
         ("/api/tunnel/list", "/api/tunnel/del"),
         ("/api/client/list", "/api/client/dellist"))


CASES = [
    # 无鉴权 / 登录
    ("/api/login", {}),
    ("/api/login", {"username": "admin"}),
    ("/api/login", {"username": "admin", "password": "wrong"}),
    ("/api/login", {"username": "", "password": ""}),
    # 读接口的边界
    ("/api/client/list", {}),
    ("/api/client/list", {"page": 1, "pageSize": 10}),
    ("/api/client/list", {"page": -1, "pageSize": -5}),
    ("/api/client/list", {"page": "x", "pageSize": "y"}),
    ("/api/client/list", {"page": 1, "pageSize": 1000}),
    ("/api/client/list", {"status": True}),
    ("/api/client/list", {"search": "zzz-not-exist"}),
    ("/api/client/get", {}),
    ("/api/client/get", {"id": 0}),
    ("/api/client/get", {"id": 999}),
    ("/api/listener/list", {}),
    ("/api/listener/list", {"page": 1, "pageSize": 2}),
    ("/api/tunnel/list", {}),
    ("/api/tunnel/list", {"page": 1, "pageSize": 2}),
    ("/api/runner/list", {}),
    ("/api/setting/get", {}),
    ("/api/dashboard/info", {}),
    ("/api/dashboard/index", {}),
    # 文件接口：客户端离线/参数缺失
    ("/api/file/getdisk", {}),
    ("/api/file/getdisk", {"id": 999}),
    ("/api/file/ls", {}),
    ("/api/file/ls", {"id": 999, "path": "/tmp"}),
    ("/api/file/cat", {}),
    ("/api/file/cat", {"id": 999, "path": "/tmp", "target": "x"}),
    ("/api/file/mkdir", {"id": 999, "path": "/tmp", "target": "x"}),
    ("/api/file/touch", {"id": 999, "path": "/tmp", "target": "x"}),
    ("/api/file/edit", {"id": 999, "path": "/tmp", "target": "x", "content": "1"}),
    ("/api/file/mv", {"id": 999, "path": "/tmp", "target": "x", "to": "y"}),
    ("/api/file/rm", {"id": 999, "path": "/tmp", "target": "x"}),
    ("/api/file/rmlist", {"id": 999, "path": "/tmp", "name": ["a"]}),
    ("/api/file/modifytime", {"id": 999, "path": "/tmp", "target": "x", "time": "2020-01-01"}),
    ("/api/file/wget", {"id": 999, "path": "/tmp", "target": "http://a/b"}),
    ("/api/file/upload", {}),
    ("/api/file/downloadtoserver", {"id": 999, "target": "/tmp/x"}),
    ("/api/file/downloadtooss", {}),
    ("/api/file/downloadtooss", {"id": 2}),
    ("/api/file/downloadtooss", {"id": 999, "path": "/tmp", "target": "x"}),
    ("/api/file/downloadtooss", {"id": 2, "path": "/etc", "target": "hostname", "name": "y"}),
    ("/api/file/getdownloadper", {}),
    ("/api/file/getdownloadper", {"id": 999, "target": "x", "size": 10}),
    # 安装 / 终端 / 截图 / 插件
    ("/api/install/install", {}),
    ("/api/install/install", {"id": 999, "name": "s1"}),
    ("/api/install/remove", {"id": 999}),
    ("/api/screenshot/get", {}),
    ("/api/screenshot/get", {"id": 999}),
    ("/api/terminal/shell", {}),
    ("/api/terminal/shell", {"id": 999, "command": "id"}),
    ("/api/runner/runplugin", {}),
    ("/api/runner/runplugin", {"id": 999, "pluginName": "x.so"}),
    # 监听器 / 隧道写操作的非法参数
    ("/api/listener/add", {}),
    ("/api/listener/add", {"Mode": "tcp"}),
    ("/api/listener/add", {"Mode": "bad", "ListenAddr": "0.0.0.0:19055", "ConnectAddr": "127.0.0.1:19055",
                           "Vkey": "k1", "EncryptSalt": "s1"}),
    ("/api/listener/edit", {}),
    ("/api/listener/edit", {"Id": 999}),
    ("/api/listener/editremark", {}),
    ("/api/listener/editremark", {"Id": 999, "Remark": "x"}),
    ("/api/listener/start", {}),
    ("/api/listener/start", {"id": 999}),
    ("/api/listener/stop", {"id": 999}),
    ("/api/listener/del", {"id": 999}),
    ("/api/listener/dellist", {}),
    ("/api/tunnel/add", {}),
    ("/api/tunnel/add", {"Port": 0}),
    ("/api/tunnel/add", {"Port": 19999, "Mode": "tcp"}),
    ("/api/tunnel/edit", {}),
    ("/api/tunnel/edit", {"Id": 999, "Port": 19998, "Mode": "tcp"}),
    ("/api/tunnel/editremark", {"Id": 999, "Remark": "x"}),
    ("/api/tunnel/start", {"id": 999}),
    ("/api/tunnel/stop", {"id": 999}),
    ("/api/client/add", {}),
    ("/api/client/add", {"tp": "tcp"}),
    ("/api/client/editremark", {"id": 999, "remark": "x"}),
    ("/api/client/delfile", {"id": 999}),
    ("/api/client/dellist", {}),
    ("/api/client/delprocess", {"id": 999}),
    ("/api/setting/edit", {}),
    ("/api/setting/edit", {"wx_key": "abcdefgh"}),
    ("/api/user/etc", {}),
    ("/api/login/proc", {}),
    # 列表搜索（第 13 轮补的：listener/tunnel 之前完全忽略 search）
    # 关键词都挑"两边种子里都有"或者"都没有"的，避免端口 +8000 造成假 diff。
    ("/api/listener/list", {"page": 1, "pageSize": 100, "search": "zzz"}),
    ("/api/listener/list", {"page": 1, "pageSize": 100, "search": "%"}),
    ("/api/listener/list", {"page": 1, "pageSize": 100, "search": "_"}),
    ("/api/listener/list", {"page": 1, "pageSize": 100, "search": "WS"}),
    ("/api/listener/list", {"page": 1, "pageSize": 100, "search": "ws"}),
    ("/api/listener/list", {"page": 1, "pageSize": 100, "search": "dns"}),
    ("/api/listener/list", {"page": 1, "pageSize": 100, "search": "salt"}),
    ("/api/tunnel/list", {"page": 1, "pageSize": 100, "search": "zzz"}),
    ("/api/tunnel/list", {"page": 1, "pageSize": 100, "search": "%"}),
    ("/api/tunnel/list", {"page": 1, "pageSize": 100, "search": "_"}),
    ("/api/tunnel/list", {"page": 1, "pageSize": 100, "search": "cmp"}),
]


def rawcall(base, path, tok=None, body=None, form=None, extra=None):
    """返回 (状态码, 归一化后的 body 字符串)。

    专给鉴权用例：官方"完全没有 token"时是 HTTP 401 + 空 body，
    "有 token 但无效"时是 HTTP 200 + {"code":401,"result":null}，
    两者必须分开比，所以不能走 post() 的 JSON 解析。
    """
    data = None
    hdr = {}
    if body is not None:
        data = json.dumps(body).encode()
        hdr["Content-Type"] = "application/json"
    if form is not None:
        data = form.encode()
        hdr["Content-Type"] = "application/x-www-form-urlencoded"
    if tok is not None:
        hdr["token"] = tok
    if extra:
        hdr.update(extra)
    req = u.Request(base + path, data=data, headers=hdr)
    try:
        with u.urlopen(req, timeout=30) as r:
            return (r.status, dep(r.read().decode("utf-8", "replace")))
    except urllib.error.HTTPError as e:
        return (e.code, dep(e.read().decode("utf-8", "replace")))


# 鉴权契约（官方实测）：token 取 请求头 → 查询串 → 表单；
# 三处都没有 → HTTP 401 空 body；有但无效 → 200 {"code":401,"result":null}。
def auth_cases(base, tok):
    bad = "not-a-jwt"
    return [
        ("无 token", rawcall(base, "/api/setting/get", None, {})),
        ("空 token 头", rawcall(base, "/api/setting/get", "", {})),
        ("无效 token 头", rawcall(base, "/api/setting/get", bad, {})),
        ("无效 token 查询串", rawcall(base, "/api/setting/get?token=" + bad, None, {})),
        ("坏 JWT", rawcall(base, "/api/setting/get", "aaa.bbb.ccc", {})),
        ("有效 token 查询串", rawcall(base, "/api/setting/get?token=" + tok, None, {})),
        ("有效 token 表单", rawcall(base, "/api/setting/get", None, None, form="token=" + tok)),
        ("有效 token JSON body", rawcall(base, "/api/setting/get", None, {"token": tok})),
        ("头无效+查询串有效", rawcall(base, "/api/setting/get?token=" + tok, bad, {})),
        ("头有效+查询串无效", rawcall(base, "/api/setting/get?token=" + bad, tok, {})),
        ("token 带前导空格", rawcall(base, "/api/setting/get", " " + tok, {})),
        ("空查询串 token", rawcall(base, "/api/setting/get?token=", None, {})),
    ] + ws_auth_cases(base, tok)


# 终端/屏幕 WebSocket 在**升级之前**就做鉴权，失败形态与普通接口完全一致
# （401 空 body / {"code":401,"result":null}），而且客户端离线时退回各自的文案。
def ws_auth_cases(base, tok):
    up = {"Upgrade": "websocket", "Connection": "Upgrade",
          "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ==",
          "Sec-WebSocket-Version": "13"}
    out = []
    for mode, path in (("terminal", "/api/terminal/ws?id=1"), ("screen", "/api/screen/ws?id=1")):
        out.append(("%s/ws 无 token" % mode, rawcall(base, path, None, extra=up)))
        out.append(("%s/ws 错 token" % mode, rawcall(base, path, "bad", extra=up)))
        out.append(("%s/ws 查询串 token（客户端离线）" % mode,
                    rawcall(base, path + "&token=" + tok, extra=up)))
    return out


def main():
    to, tn = login(ORIG), login(NEW)
    for base, tk in ((ORIG, to), (NEW, tn)):
        clean_junk(base, tk)
    # 记下起点的 Id 集合，跑完把自己造出来的记录删掉：否则连跑几轮 fuzz，
    # listener/tunnel 越积越多，`total` 这类计数用例两边会飘。
    snaps = [(p, ids(ORIG, to, p), ids(NEW, tn, p)) for p, _ in LISTS]
    ok = bad = 0
    for path, body in CASES:
        authed = path not in ("/api/login",)
        a = dep(post(ORIG, path, body, to if authed else None))
        n = dep(post(NEW, path, bump_port(body), tn if authed else None))
        if a == n:
            ok += 1
            continue
        bad += 1
        print("DIFF %s %s" % (path, json.dumps(body, ensure_ascii=False)))
        if os.environ.get("FUZZDUMP"):
            tag = path.strip("/").replace("/", "_")
            open("/tmp/fz_%s_a.json" % tag, "w").write(a)
            open("/tmp/fz_%s_b.json" % tag, "w").write(n)
            
        print("   原: %s" % a[:200])
        print("   新: %s" % n[:200])
        import difflib
        for i2,(x,y) in enumerate(zip(a,n)):
            if x!=y:
                print("   首个不同 @%d: ...%s..." % (i2, a[max(0,i2-40):i2+60]))
                print("              新: ...%s..." % n[max(0,i2-40):i2+60])
                break
    # 参数来源契约（第 71 轮）：官方除 /screenshot/get 外一律只认 POST JSON body，
    # query / 表单都不认（query-only 会得到 'id error'）；/screenshot/get 只认 query。
    def rawcall(base, method, path, body, ct, tok):
        data = body.encode() if body is not None else None
        hdr = {"Content-Type": ct}
        if tok:
            hdr["token"] = tok
        req = u.Request(base + path, data=data, headers=hdr, method=method)
        try:
            with u.urlopen(req, timeout=30) as r:
                return r.read().decode("utf-8", "replace")
        except urllib.error.HTTPError as e:
            return "<http %d>" % e.code
        except Exception as e:  # noqa: BLE001
            return "<%s>" % type(e).__name__

    RAW = [
        ("file/ls query-only", "POST", "/api/file/ls?id=1&path=/tmp", None, "application/json"),
        ("file/ls form", "POST", "/api/file/ls", "id=1&path=/tmp",
         "application/x-www-form-urlencoded"),
        ("file/ls GET query", "GET", "/api/file/ls?id=1&path=/tmp", None, "application/json"),
        ("file/touch query-only", "POST", "/api/file/touch?id=1&target=a", None,
         "application/json"),
        ("file/cat query-only", "POST", "/api/file/cat?id=1&target=a", None, "application/json"),
        ("screenshot POST body", "POST", "/api/screenshot/get", '{"id":999}',
         "application/json"),
        ("screenshot GET query", "GET", "/api/screenshot/get?id=999", None, "application/json"),
        ("screenshot GET 无参", "GET", "/api/screenshot/get", None, "application/json"),
        ("terminal/shell query-only", "POST", "/api/terminal/shell?id=999&command=id", None,
         "application/json"),
    ]
    print("== 参数来源契约（body / query / 表单）")
    for desc, meth, path, body, ct in RAW:
        a = dep(rawcall(ORIG, meth, path, body, ct, to))
        n = dep(rawcall(NEW, meth, path, body, ct, tn))
        if a == n:
            ok += 1
        else:
            bad += 1
            print("DIFF %s\n   原: %s\n   新: %s" % (desc, a[:200], n[:200]))

    print("== 鉴权契约")
    for (desc, a), (_, b) in zip(auth_cases(ORIG, to), auth_cases(NEW, tn)):
        if a == b:
            ok += 1
        else:
            bad += 1
            print("DIFF 鉴权 %s\n   原: %s\n   新: %s" % (desc, a, b))

    for path, del_path in LISTS:
        for _, ao, bn in snaps:
            if _ == path:
                sweep(ORIG, to, path, del_path, ao)
                sweep(NEW, tn, path, del_path, bn)
    print("\n合计: OK=%d DIFF=%d" % (ok, bad))
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
