#!/usr/bin/env python3
"""notify_diff.py —— IP 归属地查询 + 钉钉/企业微信上线通知对拍（官方 8083 vs 重建 18084）。

前置：容器 vs 里的抓包桩 /tmp/nrawlog.py 在跑（80/443，日志 /tmp/nraw.log），
/etc/hosts 把 opendata.baidu.com / oapi.dingtalk.com / qyapi.weixin.qq.com 指到
127.0.0.1；两个服务端用 dev/cmp/run.sh 启动（官方 8083，重建 18084，监听器端口
差 8000：19097 / 27097）；探针 /tmp/nprobe 与 /tmp/fakeclient（重建 tools/ 下可
`go build -o /tmp/nprobe ./tools/nprobe` 生成）。

对拍项：
  1. 默认配置 conf+main+chan（fakeclient）：geo 4 条 + 钉钉 1 + 企业微信 1，
     请求行/请求头/正文逐字节一致
  2. 凭据矩阵：只有 token / token+keyword / 只有 keyword / 只有 wx / 两者都配
     （setting/edit 不能清空旧值，每种配置重跑一次 harness）
  3. geo 失败兜底：data 为空 / HTTP 500 / 非 JSON → Location 都是 Unknown
  4. 不转义：keyword 与地名里带引号/反斜杠，正文原样拼接（官方不转义）
  5. 触发规则（nprobe 分角色）：conf-only 不发；conf 置 pending，下一条 main
     挂上时发一次并消费；重复 main / chan 不再发；conf→chan→main 仍会发
  6. /client/list 与 /client/get 的 Location/Addr：conf-only 维持库里的空串，
     main/chan 挂上后变成 geo 结果 / 对端 IP；DB 行始终是客户端自报值
"""
import base64
import http.client
import json
import os
import re
import subprocess
import sys
import time

ORIG = int(os.environ.get("NOTIFY_ORIG", "8083"))
NEW = int(os.environ.get("NOTIFY_NEW", "18084"))
RAW = os.environ.get("NRAW_LOG", "/tmp/nraw.log")
NPROBE = os.environ.get("NPROBE", "/tmp/nprobe")
FC = os.environ.get("FAKECLIENT", "/tmp/fakeclient")
PASS = FAIL = 0
_seq = 0


def check(name, cond, detail=""):
    global PASS, FAIL
    if cond:
        PASS += 1
    else:
        FAIL += 1
        print("FAIL %s %s" % (name, detail))


def api(port, path, obj, tok=None):
    c = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
    h = {"Content-Type": "application/json"}
    if tok:
        h["token"] = tok
    c.request("POST", path, body=json.dumps(obj).encode(), headers=h)
    r = c.getresponse()
    data = r.read() or b"{}"
    try:
        return json.loads(data)
    except Exception:
        return {}


def login(port):
    r = api(port, "/api/login", {"username": "admin", "password": "qwe123qwe"})
    return r.get("result", {}).get("token", "")


def run_harness():
    subprocess.run(["sh", "/w/dev/cmp/run.sh"], stdout=subprocess.DEVNULL,
                   stderr=subprocess.DEVNULL, cwd="/w/dev/cmp")


def stub_mode(mode="ok", loc="TestCity"):
    open("/tmp/nraw_mode", "w").write(mode)
    open("/tmp/nraw_loc", "w").write(loc)
    open("/tmp/nraw_delay", "w").write("0")


def clear_raw():
    open(RAW, "w").close()


def read_raw():
    out = []
    try:
        for line in open(RAW):
            line = line.strip()
            if not line:
                continue
            try:
                out.append(json.loads(line))
            except Exception:
                pass
    except FileNotFoundError:
        pass
    return out


def classify(rec):
    h = rec.get("head", "")
    first = h.split("\r\n")[0] if h else ""
    if "api.php" in first:
        k = "geo"
    elif "robot/send" in first:
        k = "dingding"
    elif "webhook/send" in first:
        k = "wechat"
    else:
        k = "other"
    return k, first, h


def norm_rec(rec):
    k, first, head = classify(rec)
    lines = head.split("\r\n")
    hdrs = {}
    for ln in lines[1:]:
        if ":" in ln:
            a, b = ln.split(":", 1)
            hdrs[a.strip().lower()] = b.strip()
    first_n = re.sub(r"t=\d+", "t=<T>", first)
    body = base64.b64decode(rec.get("body_b64", "") or "")
    return {
        "kind": k, "line": first_n,
        "host": hdrs.get("host", ""),
        "ua": hdrs.get("user-agent", ""),
        "ctype": hdrs.get("content-type", ""),
        "conn": hdrs.get("connection", ""),
        "enc": hdrs.get("accept-encoding", ""),
        "clen": hdrs.get("content-length", ""),
        "body": body,
    }


def summarize(recs):
    from collections import Counter
    c = Counter()
    for r in recs:
        c[classify(r)[0]] += 1
    return dict(c)


def notify_reqs(recs):
    return [norm_rec(r) for r in recs if classify(r)[0] in ("dingding", "wechat")]


def geo_reqs(recs):
    return [norm_rec(r) for r in recs if classify(r)[0] == "geo"]


def wait_raw(n, timeout=1.5):
    """等异步通知请求落盘（最多 timeout 秒）。"""
    end = time.time() + timeout
    while time.time() < end:
        if len([r for r in read_raw() if classify(r)[0] in ("dingding", "wechat")]) >= n:
            break
        time.sleep(0.05)
    time.sleep(0.1)
    return read_raw()


def run_nprobe(port, host, vkey, conf, order, extra=None):
    clear_raw()
    args = [NPROBE, "-addr", "127.0.0.1:%d" % port, "-host", host,
            "-vkey", vkey, "-conf=%s" % ("true" if conf else "false"),
            "-order", order, "-delay", "150ms", "-keep", "300ms"]
    if conf:
        args.append("-confvk=")
    if extra:
        args += extra
    r = subprocess.run(["timeout", "6"] + args, stdout=subprocess.PIPE,
                       stderr=subprocess.DEVNULL, text=True)
    return r.stdout


def register(port, host):
    out = run_nprobe(port, host, "tvkey1234567890", True, "")
    m = re.search(r'conf ok verify="([^"]+)"', out)
    return m.group(1) if m else ""


def call_client(port, host, extra):
    clear_raw()
    args = [FC, "-addr", "127.0.0.1:%d" % port, "-salt", "tsalt",
            "-ver", "hex:05000000|4.9.3", "-host", host] + extra
    subprocess.run(["timeout", "4"] + args, stdout=subprocess.DEVNULL,
                   stderr=subprocess.DEVNULL)
    time.sleep(0.3)
    return wait_raw(1)


def client_row(port, tok, host):
    items = api(port, "/api/client/list", {"page": 1, "pageSize": 500}, tok)
    for c in items.get("result", {}).get("items", []) or []:
        if c.get("HostName") == host:
            return c
    return None


def client_get(port, tok, cid):
    r = api(port, "/api/client/get", {"id": cid}, tok)
    return r.get("result") or {}


def uniq(port, tag):
    global _seq
    _seq += 1
    return "%s-%d-%d" % (tag, port, _seq)


def fcmp(name, a, b):
    """逐字段比较已规整的通知请求序列。"""
    check(name + ".kinds", [x["kind"] for x in a] == [x["kind"] for x in b],
          "orig=%r new=%r" % ([x["kind"] for x in a], [x["kind"] for x in b]))
    for i in range(min(len(a), len(b))):
        for f in ("line", "host", "ua", "ctype", "conn", "enc", "clen", "body"):
            check("%s[%d].%s" % (name, i, f), a[i][f] == b[i][f],
                  "orig=%r new=%r" % (a[i][f], b[i][f]))


def gcmp(name, a, b):
    check(name + ".count", len(a) == len(b), "%d vs %d" % (len(a), len(b)))
    for i in range(min(len(a), len(b))):
        for f in ("line", "host", "ua", "enc", "conn"):
            check("%s[%d].%s" % (name, i, f), a[i][f] == b[i][f],
                  "orig=%r new=%r" % (a[i][f], b[i][f]))


def ensure_probes():
    """缺 /tmp/nprobe 或 /tmp/fakeclient 时现场编译（make 前先保证工具可用）。"""
    root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    go = os.environ.get("GO", "/usr/local/go/bin/go")
    if not os.path.exists(NPROBE):
        subprocess.run([go, "build", "-o", NPROBE, "./tools/nprobe"], cwd=root, check=False)
    if not os.path.exists(FC):
        subprocess.run([go, "build", "-o", FC, "./tools/fakeclient"], cwd=root, check=False)


def main():
    ensure_probes()
    stub_mode()
    run_harness()
    tok = {ORIG: login(ORIG), NEW: login(NEW)}
    lp = {ORIG: 19097, NEW: 27097}
    for p in (ORIG, NEW):
        r = api(p, "/api/listener/start", {"id": 1}, tok[p])
        check("listener-start-%d" % p, r.get("code") == 0, str(r))
    api(ORIG, "/api/setting/edit", {"dingding_access_token": "tok123",
                                    "dingding_key_word": "kw456", "wx_key": "wx789"}, tok[ORIG])
    api(NEW, "/api/setting/edit", {"dingding_access_token": "tok123",
                                   "dingding_key_word": "kw456", "wx_key": "wx789"}, tok[NEW])

    # ---- 1. 默认配置 conf+main+chan（fakeclient 并行开三条连接） ----
    res = {}
    for p in (ORIG, NEW):
        res[p] = call_client(lp[p], uniq(p, "nd"), ["-main", "-keep", "400ms"])
    so, sn = summarize(res[ORIG]), summarize(res[NEW])
    check("shape-conf+main+chan-counts", so == sn, "orig=%s new=%s" % (so, sn))
    check("shape-conf+main+chan-geo4", so.get("geo") == 4 and sn.get("geo") == 4,
          "orig=%s new=%s" % (so, sn))
    check("shape-conf+main+chan-bots", so.get("dingding") == 1 and so.get("wechat") == 1
          and sn.get("dingding") == 1 and sn.get("wechat") == 1, "orig=%s new=%s" % (so, sn))
    fcmp("notify", notify_reqs(res[ORIG]), notify_reqs(res[NEW]))
    gcmp("geo", geo_reqs(res[ORIG]), geo_reqs(res[NEW]))
    for p in (ORIG, NEW):
        check("geo4-ip-%d" % p,
              all("query=127.0.0.1&" in x["line"] for x in geo_reqs(res[p])), "")

    # ---- 2. 凭据矩阵（每项重置一次 harness；setting/edit 不能清空旧值） ----
    cases = [
        ("tok-only", {"dingding_access_token": "tokA", "dingding_key_word": ""}, []),
        ("tok+kw", {"dingding_access_token": "tokB", "dingding_key_word": "kwB"}, ["dingding"]),
        ("kw-only", {"dingding_access_token": "", "dingding_key_word": "kwC"}, []),
        ("wx-only", {"dingding_access_token": "", "wx_key": "wxD"}, ["wechat"]),
        ("both", {"dingding_access_token": "tokE", "dingding_key_word": "kwE", "wx_key": "wxF"},
         ["dingding", "wechat"]),
    ]
    for name, st, want in cases:
        run_harness()
        for p in (ORIG, NEW):
            tok[p] = login(p)
            api(p, "/api/listener/start", {"id": 1}, tok[p])
            api(p, "/api/setting/edit", {k: v for k, v in st.items() if v}, tok[p])
        recs = {}
        for p in (ORIG, NEW):
            recs[p] = api(p, "/api/setting/get", {}, tok[p]).get("result", {})
        check("matrix-get-%s" % name, recs[ORIG] == recs[NEW],
              "orig=%r new=%r" % (recs[ORIG], recs[NEW]))
        recs = {}
        for p in (ORIG, NEW):
            recs[p] = call_client(lp[p], uniq(p, "nm"), ["-main", "-keep", "400ms"])
        fcmp("matrix-%s" % name, notify_reqs(recs[ORIG]), notify_reqs(recs[NEW]))
        for p in (ORIG, NEW):
            check("matrix-%s-kinds-%d" % (name, p),
                  [x["kind"] for x in notify_reqs(recs[p])] == want,
                  "got=%r want=%r" % ([x["kind"] for x in notify_reqs(recs[p])], want))

    # ---- 后续场景共用一台干净服务端（配置默认三项，客户端每次用新身份） ----
    run_harness()
    for p in (ORIG, NEW):
        tok[p] = login(p)
        api(p, "/api/listener/start", {"id": 1}, tok[p])
        api(p, "/api/setting/edit", {"dingding_access_token": "tok123",
                                     "dingding_key_word": "kw456", "wx_key": "wx789"}, tok[p])

    # ---- 3. geo 失败兜底 ----
    for mode in ("empty", "500", "badjson", "status1", "nodata"):
        stub_mode(mode)
        recs = {}
        for p in (ORIG, NEW):
            h = uniq(p, "nf-" + mode)
            vk = register(lp[p], h)
            check("geo-%s-reg-%d" % (mode, p), len(vk) > 0, "no key")
            if vk:
                run_nprobe(lp[p], h, vk, False, "main")
            recs[p] = wait_raw(1)
        fcmp("geo-%s" % mode, notify_reqs(recs[ORIG]), notify_reqs(recs[NEW]))
        for p in (ORIG, NEW):
            body = b"".join(x["body"] for x in notify_reqs(recs[p]))
            if mode == "nodata":
                # data 有元素但 location 字段缺失 → 官方取出来的就是空串，
                # 正文里 Location：后面直接换行（不是 Unknown）
                check("geo-%s-empty-loc-%d" % (mode, p),
                      "Location\uff1a\n".encode("utf8") in body, repr(body[:120]))
            else:
                check("geo-%s-unknown-%d" % (mode, p),
                      "Location\uff1aUnknown".encode("utf8") in body, repr(body[:120]))
    stub_mode()

    # ---- 4. 不转义（引号 / 反斜杠 / 地名带引号） ----
    stub_mode("ok", 'City"Q')
    for p in (ORIG, NEW):
        api(p, "/api/setting/edit", {"dingding_key_word": 'kw"x\\y', "wx_key": "w1"}, tok[p])
    recs = {}
    for p in (ORIG, NEW):
        h = uniq(p, "ne")
        vk = register(lp[p], h)
        if vk:
            run_nprobe(lp[p], h, vk, False, "main")
        recs[p] = wait_raw(1)
    fcmp("unescaped", notify_reqs(recs[ORIG]), notify_reqs(recs[NEW]))
    for p in (ORIG, NEW):
        body = b"".join(x["body"] for x in notify_reqs(recs[p]))
        check("unescaped-raw-%d" % p, b'kw"x\\y' in body and b'City"Q' in body, repr(body[:120]))
    stub_mode()

    # ---- 5. 触发规则（nprobe 分角色，新客户端身份：conf 报空 VerifyKey 拿随机 key） ----
    for p in (ORIG, NEW):
        api(p, "/api/setting/edit", {"dingding_access_token": "tok123",
                                     "dingding_key_word": "kw456", "wx_key": "wx789"}, tok[p])

    seq = {}
    for p in (ORIG, NEW):
        h = uniq(p, "nt")
        out = []
        vk = register(lp[p], h)
        out.append(("conf-only", summarize(wait_raw(0))))
        if vk:
            run_nprobe(lp[p], h, vk, False, "main")
            out.append(("main1", summarize(wait_raw(1))))
            run_nprobe(lp[p], h, vk, False, "main")
            out.append(("main2", summarize(wait_raw(0))))
            run_nprobe(lp[p], h, vk, False, "chan")
            out.append(("chan", summarize(wait_raw(0))))
        seq[p] = out
    check("trigger-seq-counts", seq[ORIG] == seq[NEW], "orig=%r new=%r" % (seq[ORIG], seq[NEW]))
    for p in (ORIG, NEW):
        d = dict(seq[p])
        check("trigger-%d-conf-only-no-bot" % p, d.get("conf-only", {}).get("dingding", 0) == 0
              and d.get("conf-only", {}).get("wechat", 0) == 0, str(d.get("conf-only")))
        check("trigger-%d-main1-bots" % p, d.get("main1", {}).get("dingding", 0) == 1
              and d.get("main1", {}).get("wechat", 0) == 1, str(d.get("main1")))
        check("trigger-%d-main2-no-bot" % p, d.get("main2", {}).get("dingding", 0) == 0
              and d.get("main2", {}).get("wechat", 0) == 0, str(d.get("main2")))
        check("trigger-%d-chan-no-bot" % p, d.get("chan", {}).get("dingding", 0) == 0
              and d.get("chan", {}).get("wechat", 0) == 0, str(d.get("chan")))

    # conf → chan（不消费 pending）→ main（消费并通知）
    seq2 = {}
    for p in (ORIG, NEW):
        h = uniq(p, "nc")
        vk = register(lp[p], h)
        a = summarize(wait_raw(0))
        b = {}
        c = {}
        if vk:
            run_nprobe(lp[p], h, vk, False, "chan")
            b = summarize(wait_raw(0))
            run_nprobe(lp[p], h, vk, False, "main")
            c = summarize(wait_raw(1))
        seq2[p] = (a, b, c)
    check("trigger-conf-chan-main", seq2[ORIG] == seq2[NEW],
          "orig=%r new=%r" % (seq2[ORIG], seq2[NEW]))
    for p in (ORIG, NEW):
        a, b, c = seq2[p]
        check("trigger-%d-chan-keeps-pending" % p,
              b.get("dingding", 0) == 0 and c.get("dingding", 0) == 1
              and c.get("wechat", 0) == 1, "b=%r c=%r" % (b, c))

    # ---- 6. Location/Addr 可见性（list/get/DB） ----
    stub_mode("ok", "LocCity")
    vis = {}
    for p in (ORIG, NEW):
        h = uniq(p, "nv")
        vk = register(lp[p], h)
        row = client_row(p, tok[p], h) or {}
        after_conf = {k: row.get(k) for k in ("Location", "Addr")}
        if vk:
            run_nprobe(lp[p], h, vk, False, "main")
        time.sleep(0.2)
        row = client_row(p, tok[p], h) or {}
        after_main = {k: row.get(k) for k in ("Location", "Addr")}
        got = client_get(p, tok[p], row.get("Id", 0))
        gotv = {k: got.get(k) for k in ("Location", "Addr")}
        vis[p] = (after_conf, after_main, gotv)
    check("visibility-list-get", vis[ORIG] == vis[NEW], "orig=%r new=%r" % (vis[ORIG], vis[NEW]))
    for p in (ORIG, NEW):
        ac, am, gv = vis[p]
        check("vis-%d-confonly-empty" % p,
              ac["Location"] in ("", None) and ac["Addr"] in ("", None), str(ac))
        check("vis-%d-after-main-geo" % p,
              am["Location"] == "LocCity" and am["Addr"] == "127.0.0.1", str(am))
        check("vis-%d-get-same" % p, gv == am, str(gv))

    print("notify_diff: PASS=%d FAIL=%d" % (PASS, FAIL))
    return 0 if FAIL == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
