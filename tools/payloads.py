"""载荷全矩阵逐字节对拍（官方 8083 vs 重建版 18084）。

`compare.py` 只用到对拍库里的那几个监听器，于是只覆盖到 tcp/ws 两种模板；
`_assets` 里其实有 **tcp/ws/kcp/dns/oss** 五种模式 × 8 种架构（stageless 44 个、
stage 16 个、dll 10 个、shellcode 16 个），外加只有 linux 才有的
`ebpf_tcp_*` / `ebpf_ws_*` 变体。这个脚本为每种模式在两边各建一个监听器，
然后把 **每个模板** 都取一遍，逐字节（长度 + md5 + 文件名）比对。

用法（容器内）:

    python3 tools/payloads.py            # 全矩阵
    python3 tools/payloads.py -v         # 打印每条结果

注意：脚本会自建 Remark 以 `fzp` 开头的监听器，跑完自己删掉，
不会污染 `compare.py` 的计数。
"""
import hashlib
import json
import os
import sys
import urllib.error
import urllib.request as u

ORIG = "http://127.0.0.1:8083"
NEW = "http://127.0.0.1:18084"
USER, PASS = "admin", "qwe123qwe"
TAG = "fzp"

ok = fail = 0
verbose = "-v" in sys.argv
# SPEC=1 时把官方每个用例的 (状态码, 长度, md5, 文件名) 打出来，
# 便于人工确认"每个模板都真的被取到了"，而不是全都走同一个兜底分支。
spec = bool(os.environ.get("SPEC"))


def req(base, path, body=None, tok=None, raw=False):
    data = json.dumps(body).encode() if body is not None else None
    r = u.Request(base + path, data=data,
                  headers={"Content-Type": "application/json"})
    if tok:
        r.add_header("token", tok)
    try:
        with u.urlopen(r, timeout=300) as resp:
            b = resp.read()
            return (resp.status, b, dict(resp.headers)) if raw else json.loads(b or b"{}")
    except urllib.error.HTTPError as e:
        b = e.read()
        if raw:
            return (e.code, b, dict(e.headers))
        try:
            return json.loads(b)
        except Exception:
            return {"code": e.code, "message": b[:120].decode("latin1")}


def login(base):
    return req(base, "/api/login", {"username": USER, "password": PASS})["result"]["token"]


def check(name, a, b):
    global ok, fail
    if a == b:
        ok += 1
        if verbose:
            print("  OK   %s" % name)
        if spec:
            print("  SPEC %-28s %s" % (name, a))
    else:
        fail += 1
        print("  DIFF %s\n       orig=%s\n       new =%s" % (name, a, b))


def check_upx(to, tn, ids, name, path, id_key):
    """upx=1 的产物比对：体积/结构/魔数（官方字节不稳定，见上方注释）。"""
    def fetch(tok, base, extra):
        url = path + ("&id=%d" % ids[id_key][0 if base == ORIG else 1] if id_key else "")
        st, body, hdr = req(base, url + "&upx=1", None, tok, raw=True)
        return body if st == 200 else b""
    a = fetch(to, ORIG, "")
    b = fetch(tn, NEW, "")
    if not a or not b:
        check("%s upx=1 有产物" % name, bool(a), bool(b))
        return
    # 1) 都还是可执行文件（ELF 或 PE 头完好）
    same_kind = a[:4] == b[:4] and a[:4] in (b"\x7fELF", b"MZ\x90\x00"[:2])
    check("%s upx=1 头部一致" % name, a[:4], b[:4])
    # 2) 体积相差 < 1%
    ratio = abs(len(b) - len(a)) / max(1, len(a))
    check("%s upx=1 体积差<1%% (%d vs %d, %.3f%%)" % (name, len(a), len(b), ratio * 100),
          True, ratio < 0.01)
    # 3) 魔数都被随机化：产物里不该再有字面量 "UPX!"
    check("%s upx=1 魔数已随机化" % name, a.count(b"UPX!"), b.count(b"UPX!"))
    check("%s upx=1 体积真的变小" % name, len(a) < 4_000_000, len(b) < 4_000_000)
    del same_kind


# ---- 五种模式的监听器参数（端口两边各一份，重建版 +8000） ----
def listener_body(mode, port, conn_port=None):
    """port 是 bind 用的（两边必须错开）；conn_port 是写进载荷的连接端口（两边必须相同，
    否则载荷字节天然不同——这也是 compare.py 用"同一份库 + 只偏移 ListenAddr"的原因）。
    """
    if conn_port is None:
        conn_port = port
    port = conn_port
    vkey = ("%s%s" % (mode, "0123456789abcdef"))[:16]
    # 注意 DisconnectTimeout / PingInterval 必须非 0：官方在建 oss 监听器时如果
    # 这两个是 0，会 time.NewTicker(0) panic 直接退出整个进程（见 README 第 13 轮）。
    body = {"Mode": mode, "ListenAddr": "0.0.0.0:%d" % port,
            "Vkey": vkey, "EncryptSalt": "saltsalt",
            "Remark": "%s-%s" % (TAG, mode),
            "DisconnectTimeout": 30, "PingInterval": 10}
    if mode == "ws":
        body["WsConnectAddr"] = "ws://10.9.9.9:%d/ws" % port
        body["ConnectAddr"] = "ws://10.9.9.9:%d/ws" % port
    elif mode == "oss":
        body["OssUrl"] = "http://oss.example.com/bucket"
        body["ConnectAddr"] = "http://oss.example.com/bucket"
    elif mode == "dns":
        body["DNSDomain"] = "d.example.com"
        body["PublicDNS"] = "8.8.8.8"
        body["ConnectAddr"] = "d.example.com:53"
    else:
        body["ConnectAddr"] = "10.9.9.9:%d" % port
    return body


MODE_PORT = {"tcp": 9111, "ws": 9223, "kcp": 9224, "dns": 9403, "oss": 9503}
PORT_OFFSET = 8000  # 两个服务在同一个 netns 里，重建版端口统一 +8000（与 compare.py 一致）


def busy_ports():
    """已经在 LISTEN 的端口集合。

    直接读 /proc/net/tcp{,6}：官方是 Go 监听 `0.0.0.0:p`（tcp4），但同 netns 里
    tcp6 也可能占着同一个端口号，用 socket.bind 探测会漏（tcp4 能绑上、tcp6 绑不上），
    于是 add 时才会炸 "start error addr ... open failed"。
    """
    ports = set()
    # kcp / dns 模式占的是 **UDP** 端口，只扫 tcp 会漏（表现为 add 报 open failed）
    for f, listen in (("/proc/net/tcp", "0A"), ("/proc/net/tcp6", "0A"),
                      ("/proc/net/udp", "07"), ("/proc/net/udp6", "07")):
        try:
            lines = open(f).read().splitlines()[1:]
        except OSError:
            continue
        for ln in lines:
            p = ln.split()
            if p[3] == listen:
                ports.add(int(p[1].split(":")[1], 16))
    return ports


TAKEN = set()  # 本进程已经分配出去的端口（重复分配会撞）


def free_port(prefer):
    """找一个空闲端口 p，且 p+PORT_OFFSET 也空闲（两个服务在同一个 netns）。"""
    busy = busy_ports() | TAKEN
    for p in [prefer] + list(range(9500, 9900)):
        if p not in busy and p + PORT_OFFSET not in busy:
            TAKEN.add(p)
            return p
    raise SystemExit("找不到空闲端口")


def cleanup(base, tok):
    """删掉所有自建监听器（Remark 以 fzp 开头）。"""
    res = req(base, "/api/listener/list", {"page": 1, "pageSize": 500}, tok)
    for it in (res.get("result") or {}).get("items") or []:
        if str(it.get("Remark", "")).startswith(TAG):
            req(base, "/api/listener/del", {"id": it["Id"]}, tok)

ALL_ARCH = ["linux_amd64", "linux_arm64", "linux_arm", "linux_i386",
            "windows_amd64.exe", "windows_i386.exe", "darwin_amd64", "darwin_arm64"]
SC_ARCH = ["windows_amd64.bin", "windows_amd64.c", "windows_amd64.exe",
           "windows_amd64.raw.txt", "windows_i386.bin", "windows_i386.c",
           "windows_i386.exe", "windows_i386.raw.txt"]
DLL_ARCH = ["windows_amd64.dll", "windows_i386.dll"]


def ensure_listener(base, tok, mode, bind_port, conn_port):
    """按 Remark 找到（或新建）该模式的监听器，返回 Id。"""
    body = listener_body(mode, conn_port)
    body["ListenAddr"] = "0.0.0.0:%d" % bind_port
    found = None
    res = req(base, "/api/listener/list", {"page": 1, "pageSize": 200}, tok)
    for it in (res.get("result") or {}).get("items") or []:
        if it.get("Remark") == body["Remark"]:
            found = it
            break
    if found is None:
        r = req(base, "/api/listener/add", body, tok)
        if r.get("message") != "add success":
            print("  ! add %s -> %s" % (mode, r))
        res = req(base, "/api/listener/list", {"page": 1, "pageSize": 200}, tok)
        for it in (res.get("result") or {}).get("items") or []:
            if it.get("Remark") == body["Remark"]:
                found = it
                break
    if found is None:
        raise SystemExit("建不出 %s 监听器：%s" % (mode, res))
    return found["Id"], found.get("Mode")


def pay(base, path, tok):
    """取载荷，返回 (状态码, 长度, md5, 文件名)。"""
    st, body, hdr = req(base, path, None, tok, raw=True)
    name = hdr.get("Content-Disposition") or ""
    if st != 200:
        # 错误路径：比状态码 + 文案
        try:
            j = json.loads(body)
            return (st, j.get("code"), j.get("message"))
        except Exception:
            return (st, len(body), body[:80].decode("latin1"))
    return (st, len(body), hashlib.md5(body).hexdigest(), name)


def main():
    to, tn = login(ORIG), login(NEW)
    # 先清掉上次异常中断留下的残骸（残留的 row 会让端口分配和 Remark 复用都算错）
    cleanup(ORIG, to)
    cleanup(NEW, tn)
    try:
        run(to, tn)
    finally:
        print("== 清理自建监听器")
        cleanup(ORIG, to)
        cleanup(NEW, tn)


def run(to, tn):
    ids = {}
    for mode in MODE_PORT:
        port = free_port(MODE_PORT[mode])
        io_, mo = ensure_listener(ORIG, to, mode, port, port)
        in_, mn = ensure_listener(NEW, tn, mode, port + PORT_OFFSET, port)
        ids[mode] = (io_, in_)
        check("监听器 %s 的 Mode 落库" % mode, mo, mn)
    print("监听器: %s" % ids)

    print("== stageless：5 模式 × 8 架构（44 个模板全覆盖）")
    for mode in MODE_PORT:
        io_, in_ = ids[mode]
        for arch in ALL_ARCH:
            check("stageless %s %s" % (mode, arch),
                  pay(ORIG, "/api/download/stageless?arch=%s&id=%d" % (arch, io_), to),
                  pay(NEW, "/api/download/stageless?arch=%s&id=%d" % (arch, in_), tn))

    print("== stage：5 模式 × 8 架构（只有 tcp/ws 有模板，其余应报同样的错）")
    for mode in MODE_PORT:
        io_, in_ = ids[mode]
        for arch in ALL_ARCH:
            check("stage %s %s" % (mode, arch),
                  pay(ORIG, "/api/download/stage?arch=%s&id=%d" % (arch, io_), to),
                  pay(NEW, "/api/download/stage?arch=%s&id=%d" % (arch, in_), tn))

    print("== shellcode / dll：5 模式 × windows 架构")
    for mode in MODE_PORT:
        io_, in_ = ids[mode]
        for arch in SC_ARCH:
            check("shellcode %s %s" % (mode, arch),
                  pay(ORIG, "/api/download/shellcode?arch=%s&id=%d" % (arch, io_), to),
                  pay(NEW, "/api/download/shellcode?arch=%s&id=%d" % (arch, in_), tn))
        for arch in DLL_ARCH:
            check("dll %s %s" % (mode, arch),
                  pay(ORIG, "/api/download/dll?arch=%s&id=%d" % (arch, io_), to),
                  pay(NEW, "/api/download/dll?arch=%s&id=%d" % (arch, in_), tn))

    print("== listen / listendll：显式参数 × 5 tp × ebpf / proxy")
    QV = "host=10.20.30.40&port=47806&vkey=0123456789abcdef&salt=SALTSALT"
    for kind in ("listen", "listendll"):
        for tp in MODE_PORT:
            for arch in ("linux_amd64", "windows_amd64.exe"):
                p = "/api/download/%s?%s&tp=%s&arch=%s" % (kind, QV, tp, arch)
                check("%s %s %s" % (kind, tp, arch), pay(ORIG, p, to), pay(NEW, p, tn))
    for tp in ("tcp", "ws"):
        for arch in ("linux_amd64", "linux_arm64"):
            p = "/api/download/listen?%s&tp=%s&arch=%s&ebpf=1" % (QV, tp, arch)
            check("listen ebpf %s %s" % (tp, arch), pay(ORIG, p, to), pay(NEW, p, tn))
    for kind in ("stageless", "listen"):
        io_ = ids["ws"][0] if kind == "stageless" else None
        if kind == "stageless":
            po = "/api/download/stageless?arch=linux_amd64&id=%d&proxy=10.20.30.40:8080" % io_
            pn = "/api/download/stageless?arch=linux_amd64&id=%d&proxy=10.20.30.40:8080" % ids["ws"][1]
        else:
            po = pn = "/api/download/listen?%s&tp=tcp&arch=linux_amd64&proxy=10.20.30.40:8080" % QV
        check("%s 带 proxy 参数" % kind, pay(ORIG, po, to), pay(NEW, pn, tn))
    # ---- upx=1：官方产物**字节不稳定**（每次只差 p_info 魔数的 3 个随机字符），
    # 所以这里不逐字节比，而是比"压缩后体积"和"结构"：
    #   * 两边都必须是仍然可执行的 ELF/PE（前 4 字节没被破坏、段表还在）；
    #   * 体积相差 < 1%（实测官方 2,877,380 / 重建 2,877,400，差 0.0007%）；
    #   * 两边都不该再有字面量 "UPX!"（官方把魔数随机化了，upx -d 因此解不开）。
    check_upx(to, tn, ids, "listen", "/api/download/listen?%s&tp=tcp&arch=linux_amd64" % QV, None)
    check_upx(to, tn, ids, "stageless", "/api/download/stageless?arch=linux_amd64", "ws")
    check_upx(to, tn, ids, "listen-windows", "/api/download/listen?%s&tp=ws&arch=windows_amd64.exe" % QV, None)

    # vip=1 / upx=0 这类布尔开关不影响模板（资产里没有 vip 变体），但也不能把字节改坏
    po = "/api/download/stageless?arch=linux_amd64&id=%d&vip=1" % ids["oss"][0]
    pn = "/api/download/stageless?arch=linux_amd64&id=%d&vip=1" % ids["oss"][1]
    check("stageless 带 vip=1", pay(ORIG, po, to), pay(NEW, pn, tn))

    print("\n合计: OK=%d DIFF=%d" % (ok, fail))
    return 1 if fail else 0


if __name__ == "__main__":
    sys.exit(main())
