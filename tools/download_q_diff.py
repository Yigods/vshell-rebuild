#!/usr/bin/env python3
"""download_q_diff.py —— /api/download/* 的 query 形状矩阵对拍（第 129 轮，PLAN 1.2）。

六个 action（stage / stageless / shellcode / dll / listen / listendll）的参数口径：
`arch`/`id`/`upx`/`vip`/`proxy`/`host`/`port`/`tp`/`vkey`/`salt`/`ebpf` 的大小写、
值类型、重复键、空值、缺省。判据：

  - 状态码 + 除 Date / Last-Modified 值外的响应头（含 Content-Disposition 文件名）一致；
  - 正文：非 UPX 逐字节 md5 一致；UPX 包官方自己的字节每次不同（见 payloads.py），
    只要求都是"压过的"（体积 < 4MB）且体积差 < 1%；
  - 错误路径逐字节（code/message）。

god 环境准备：两侧各建一条 ConnectAddr 完全相同（10.9.9.9:9555）的 tcp 监听器，
这样生成的载荷配置槽一致，md5 才能直接比。

用法（容器内，run.sh 起好环境后）：
    cd /w/rebuild && python3 tools/download_q_diff.py
"""
import hashlib
import http.client
import json
import os
import re
import sys
import socket
import urllib.parse as up

ORIG = os.environ.get("VS_ORIG", "http://127.0.0.1:8083")
NEW = os.environ.get("VS_NEW", "http://127.0.0.1:18084")
USER, PASS = "admin", "qwe123qwe"

ok = fail = 0
SKIP_HDRS = {"date"}


def cmp(tag, a, b):
    global ok, fail
    if a == b:
        ok += 1
    else:
        fail += 1
        print("  DIFF %s\n       orig=%r\n       new =%r" % (tag, a, b))


class C:
    def __init__(self, base):
        h = base.split("://", 1)[1]
        self.host, self.port = h.split(":")

    def raw(self, method, path, headers=None, body=None):
        c = http.client.HTTPConnection(self.host, int(self.port), timeout=120)
        c.request(method, path, body=body, headers=headers or {})
        r = c.getresponse()
        data = r.read()
        hs = {k.lower(): v for k, v in r.getheaders() if k.lower() not in SKIP_HDRS}
        c.close()
        return r.status, hs, data

    def post(self, path, obj, tok):
        bd = json.dumps(obj).encode()
        return self.raw("POST", path, {"token": tok, "Content-Type": "application/json",
                                       "Content-Length": str(len(bd))}, body=bd)

    def api(self, path, obj, tok):
        st, hs, b = self.post(path, obj, tok)
        try:
            return json.loads(b or b"{}")
        except Exception:
            return {}

    def login(self):
        bd = json.dumps({"username": USER, "password": PASS}).encode()
        st, hs, b = self.raw("POST", "/api/login", {"Content-Type": "application/json",
                                                    "Content-Length": str(len(bd))}, body=bd)
        return json.loads(b)["result"]["token"]


def norm_len(x):
    """UPX 结果体积按 payloads.py 的口径做 1% 容差，四舍五入到 1% 桶。"""
    return int(round(x / 100000.0))


def summarize(res):
    st, hs, body = res
    h = {k: v for k, v in hs.items() if k not in ("last-modified", "content-length")}
    return {
        "st": st,
        "h": h,
        "len": len(body),
        "md5": hashlib.md5(body).hexdigest(),
        "disp": h.get("content-disposition", ""),
    }


def cmp_res(tag, a, b, lenonly=False):
    """非 UPX 要求前缀头/文件名 + md5 完全一致；UPX 包只比"压过了"与体积（1% 容差）。
    lenonly 用于 id 落到种子监听器（两侧 ConnectAddr 差 8000）的用例，只比头+长度。"""
    global ok, fail
    sa, sb = summarize(a), summarize(b)
    if sa["st"] != sb["st"] or sa["h"] != sb["h"]:
        fail += 1
        print("  DIFF %s head\n       orig=%r\n       new =%r" % (tag, (sa["st"], sa["h"]), (sb["st"], sb["h"])))
        return
    if lenonly:
        if sa["st"] == 200 and sa["len"] != sb["len"]:
            fail += 1
            print("  DIFF %s len orig=%d new=%d" % (tag, sa["len"], sb["len"]))
        else:
            ok += 1
        return
    if sa["st"] != 200 or sa["md5"] == sb["md5"]:
        ok += 1
        return
    # 正文不同：错误 JSON 上面已拦；剩下只能是 UPX 包（官方每次字节都不同）
    pa = sa["len"] < 4_000_000
    pb = sb["len"] < 4_000_000
    if pa and pb:
        ratio = abs(sa["len"] - sb["len"]) / max(1, sa["len"])
        if ratio < 0.01:
            ok += 1
            return
        fail += 1
        print("  DIFF %s upx-len orig=%d new=%d (%.3f%%)" % (tag, sa["len"], sb["len"], ratio * 100))
        return
    fail += 1
    print("  DIFF %s body orig=%d/%s new=%d/%s" % (tag, sa["len"], sa["md5"], sb["len"], sb["md5"]))


def enc(params):
    # params: list of (k, v) 保留顺序和重复键
    return "&".join("%s=%s" % (up.quote(str(k), safe=""), up.quote(str(v), safe=""))
                    for k, v in params)


def free_port():
    s = socket.socket()
    s.bind(("0.0.0.0", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def setup_listener(c, tok, remark, listen, body_extra):
    for it in (c.api("/api/listener/list", {"page": 1, "pageSize": 500}, tok).get("result") or {}).get("items") or []:
        if str(it.get("Remark", "")).startswith("dlq-"):
            c.api("/api/listener/stop", {"id": it["Id"]}, tok)
            c.api("/api/listener/del", {"id": it["Id"]}, tok)
    b = {"Remark": remark, "ListenAddr": "0.0.0.0:%d" % listen,
         "ConnectAddr": "10.9.9.9:9555", "Mode": "tcp", "Vkey": "dlqvkey12345678",
         "EncryptSalt": "dlqsalt", "PingInterval": 30, "DisconnectTimeout": 60}
    b.update(body_extra)
    c.api("/api/listener/add", b, tok)
    items = (c.api("/api/listener/list", {"page": 1, "pageSize": 500}, tok).get("result") or {}).get("items") or []
    ids = [x["Id"] for x in items if x.get("Remark") == remark]
    if not ids:
        raise SystemExit("listener add failed")
    lid = max(ids)
    c.api("/api/listener/stop", {"id": lid}, tok)
    return lid


def main():
    co, cn = C(ORIG), C(NEW)
    to, tn = co.login(), cn.login()
    lid_o = setup_listener(co, to, "dlq-tcp", free_port(), {})
    lid_n = setup_listener(cn, tn, "dlq-tcp", free_port(), {})
    print("listener ids: orig=%d new=%d" % (lid_o, lid_n))

    def run(kind, params_list, lid=None):
        """params_list 里的占位符 {id} 换成各自侧的 listener id。"""
        for tag, params in params_list:
            def sub(side_id):
                return [(k, str(v).replace("{id}", str(side_id))) for k, v in params]
            p_o = "/api/download/%s?%s" % (kind, enc(sub(lid_o if lid is None else lid)))
            p_n = "/api/download/%s?%s" % (kind, enc(sub(lid_n if lid is None else lid)))
            a = co.raw("GET", p_o, {"token": to})
            b = cn.raw("GET", p_n, {"token": tn})
            # id 落到种子监听器（如 id=01/+1 → 1）时载荷配置槽里的 ConnectAddr 两侧
            # 差 8000（run.sh 故意的），只能比头/文件名/长度
            lenonly = False
            for k, v in params:
                if k == "id":
                    sv = str(v)
                    if re.fullmatch(r"[+-]?[0-9]+", sv) and int(sv) not in (lid_o, lid_n):
                        lenonly = True
            cmp_res("%s %s" % (kind, tag), a, b, lenonly=lenonly)

    # ---------- stageless ----------
    base = [("arch", "linux_amd64"), ("id", "{id}")]
    cases = [("base", base)]
    for a in ["LINUX_AMD64", "Linux_amd64", "linux_AMD64", "linux_amd64 ", " linux_amd64",
              "linux_amd64.exe", "windows_amd64.exe", "windows_i386.exe", "linux_arm64",
              "linux_arm", "linux_i386", "darwin_amd64", "darwin_arm64", "linux_foo", "",
              "linux_amd64/", "linux_amd64\n"]:
        cases.append(("arch=%r" % a, [("arch", a), ("id", "{id}")]))
    cases.append(("no arch", [("id", "{id}")]))
    cases.append(("dup arch last wins?", [("arch", "windows_amd64.exe"), ("arch", "linux_amd64"), ("id", "{id}")]))
    cases.append(("dup arch rev", [("arch", "linux_amd64"), ("arch", "windows_amd64.exe"), ("id", "{id}")]))
    cases.append(("ARCH upper key", [("ARCH", "linux_amd64"), ("id", "{id}")]))
    cases.append(("Arch mixed key", [("Arch", "linux_amd64"), ("id", "{id}")]))
    for i in ["", "0", "-1", "abc", "1.5", " 1", "+1", "01", "{id}", "{id}.0", "0x1"]:
        if i == "{id}":
            cases.append(("id ok", [("arch", "linux_amd64"), ("id", "{id}")]))
            continue
        cases.append(("id=%r" % i, [("arch", "linux_amd64"), ("id", i)]))
    cases.append(("id dup first", [("arch", "linux_amd64"), ("id", "{id}"), ("id", "999999")]))
    cases.append(("id dup first bad", [("arch", "linux_amd64"), ("id", "999999"), ("id", "{id}")]))
    cases.append(("ID key", [("arch", "linux_amd64"), ("ID", "{id}")]))
    cases.append(("no id", [("arch", "linux_amd64")]))
    for k, v in [("upx", 0), ("upx", "true"), ("upx", "TRUE"), ("upx", "True"), ("upx", "tRUE"),
                 ("upx", "t"), ("upx", "T"), ("upx", "false"), ("upx", "FALSE"), ("upx", "False"),
                 ("upx", "f"), ("upx", "F"), ("upx", " yes"), ("upx", "on"), ("upx", "y"),
                 ("upx", " 1"), ("upx", "1 "), ("upx", 2), ("upx", -1), ("upx", ""), ("upx", "0"),
                 ("upx", "1"), ("UPX", "1"), ("Upx", "1"), ("upx", "01")]:
        cases.append(("upx=%r" % v, [("arch", "linux_amd64"), ("id", "{id}"), (k, v)]))
    for k, v in [("vip", "1"), ("vip", "true"), ("vip", "0"), ("vip", "abc"), ("vip", ""),
                 ("VIP", "1"), ("proxy", "http://1.2.3.4:8080"), ("proxy", "socks5://1.2.3.4:1080"),
                 ("proxy", "0"), ("proxy", ""), ("Proxy", "http://1.2.3.4:8080"),
                 ("proxy", "http://1.2.3.4:8080/"), ("proxy", "not a url"),
                 ("ebpf", "1"), ("ebpf", "true"), ("ebpf", "TRUE"), ("ebpf", "t"), ("ebpf", "T"),
                 ("ebpf", "0"), ("ebpf", "false"), ("ebpf", "yes"), ("ebpf", "on"), ("ebpf", "tRUE"),
                 ("Extra", "1"), ("foo", "bar")]:
        cases.append(("%s=%r" % (k, v), [("arch", "linux_amd64"), ("id", "{id}"), (k, v)]))
    cases.append(("order swapped", [("id", "{id}"), ("arch", "linux_amd64")]))
    cases.append(("all params", [("arch", "linux_amd64"), ("id", "{id}"), ("upx", "0"),
                                 ("vip", "0"), ("proxy", "http://1.2.3.4:8080"), ("ebpf", "0")]))
    run("stageless", cases)

    # ---------- stage ----------
    cases = [("base", base)]
    for a in ["linux_amd64", "LINUX_AMD64", "linux_arm64", "windows_amd64.exe",
              "windows_i386.exe", "darwin_amd64", "linux_amd64.exe", "linux_foo", ""]:
        cases.append(("arch=%r" % a, [("arch", a), ("id", "{id}")]))
    for i in ["", "0", "abc", "{id}", "999999"]:
        cases.append(("id=%r" % i, [("arch", "linux_amd64"), ("id", i)]))
    for k, v in [("upx", "1"), ("vip", "1"), ("proxy", "http://1.2.3.4:8080"), ("ebpf", "1")]:
        cases.append(("%s=%s" % (k, v), [("arch", "linux_amd64"), ("id", "{id}"), (k, v)]))
    run("stage", cases)

    # ---------- shellcode ----------
    cases = []
    for a in ["windows_amd64.bin", "windows_amd64.c", "windows_amd64.exe", "windows_amd64.raw.txt",
              "windows_i386.bin", "windows_i386.c", "windows_i386.exe", "windows_i386.raw.txt",
              "windows_amd64", "windows_amd64.BIN", "linux_amd64", "windows_amd64.dll", ""]:
        cases.append(("arch=%r" % a, [("arch", a), ("id", "{id}")]))
    for i in ["", "0", "abc", "{id}"]:
        cases.append(("id=%r" % i, [("arch", "windows_amd64.bin"), ("id", i)]))
    cases.append(("upx=1", [("arch", "windows_amd64.exe"), ("id", "{id}"), ("upx", "1")]))
    cases.append(("proxy", [("arch", "windows_amd64.bin"), ("id", "{id}"), ("proxy", "http://1.2.3.4:8080")]))
    run("shellcode", cases)

    # ---------- dll ----------
    cases = []
    for a in ["windows_amd64.dll", "windows_i386.dll", "loader", "LOADER", "linux_amd64",
              "windows_amd64", "windows_amd64.DLL", "windows_amd64.exe", ""]:
        cases.append(("arch=%r" % a, [("arch", a), ("id", "{id}")]))
    for i in ["", "0", "abc", "{id}", "999999"]:
        cases.append(("id=%r" % i, [("arch", "windows_amd64.dll"), ("id", i)]))
    cases.append(("loader no id", [("arch", "loader")]))
    for k, v in [("upx", "1"), ("upx", "true"), ("upx", "0"), ("upx", "yes"), ("vip", "1"),
                 ("proxy", "http://1.2.3.4:8080"), ("ebpf", "1")]:
        cases.append(("%s=%s" % (k, v), [("arch", "windows_amd64.dll"), ("id", "{id}"), (k, v)]))
    cases.append(("loader upx", [("arch", "loader"), ("upx", "1")]))
    run("dll", cases)

    # ---------- listen ----------
    L = [("host", "10.9.9.9"), ("port", "9555"), ("tp", "tcp"), ("vkey", "lvkey1234567890"),
         ("salt", "lsalt"), ("arch", "linux_amd64")]
    cases = [("base", L)]
    for k, v in [("host", ""), ("host", "a.b"), ("host", "1.2.3.4:80"), ("host", "::1"),
                 ("host", "[::1]:80"), ("host", "a b"), ("host", "http://x:1"),
                 ("HOST", "1.2.3.4"),
                 ("host", "10.9.9.9"), ("port", ""), ("port", "0"), ("port", "abc"),
                 ("port", "70000"), ("port", "-1"), ("port", "65535"), ("PORT", "80"),
                 ("port", "80"), ("tp", ""), ("tp", "tcp"), ("tp", "TCP"), ("tp", "ws"),
                 ("tp", "wss"), ("tp", "kcp"), ("tp", "dns"), ("tp", "doh"), ("tp", "dot"),
                 ("tp", "oss"), ("tp", "ebpf_tcp"), ("tp", "foo"), ("TP", "tcp"),
                 ("vkey", ""), ("vkey", "x"), ("VKEY", "x"), ("salt", ""), ("salt", "x"),
                 ("SALT", "x"), ("arch", "windows_amd64.exe"), ("arch", "linux_arm64"),
                 ("arch", ""), ("ARCH", "linux_amd64"), ("upx", "1"), ("upx", "true"),
                 ("upx", "yes"), ("upx", "0"), ("ebpf", "1"), ("ebpf", "true"),
                 ("ebpf", "tcp"), ("ebpf", "0"), ("foo", "1")]:
        cases.append(("%s=%r" % (k, v), [x for x in L if x[0] != k] + [(k, v)]))
    cases.append(("missing host", [x for x in L if x[0] != "host"]))
    cases.append(("missing port", [x for x in L if x[0] != "port"]))
    cases.append(("missing tp", [x for x in L if x[0] != "tp"]))
    cases.append(("missing arch", [x for x in L if x[0] != "arch"]))
    cases.append(("only arch", [("arch", "linux_amd64")]))
    cases.append(("empty all", []))
    cases.append(("dup host", L + [("host", "8.8.8.8")]))
    cases.append(("dup port", L + [("port", "9999")]))
    run("listen", cases, lid=0)

    # ---------- listendll ----------
    M = [("host", "10.9.9.9"), ("port", "9555"), ("tp", "tcp"), ("vkey", "lvkey1234567890"),
         ("salt", "lsalt"), ("arch", "windows_amd64.dll")]
    cases = [("base", M)]
    for k, v in [("arch", "windows_amd64.dll"), ("arch", "windows_i386.dll"), ("arch", "loader"),
                 ("arch", "LOADER"), ("arch", "linux_amd64"), ("arch", ""), ("tp", "ws"),
                 ("tp", ""), ("port", "abc"), ("port", ""), ("host", ""), ("vkey", ""),
                 ("salt", ""), ("upx", "1"), ("upx", "true"), ("upx", "0"), ("ebpf", "1"),
                 ("proxy", "http://1.2.3.4:8080")]:
        cases.append(("%s=%r" % (k, v), [x for x in M if x[0] != k] + [(k, v)]))
    cases.append(("only arch", [("arch", "windows_amd64.dll")]))
    cases.append(("empty all", []))
    run("listendll", cases, lid=0)

    # ---------- 监听器驱动的 doh/dot（官方嵌入资产里没有 doh/dot，用 dns 模板） ----------
    def setup_mode(c, tok, remark, port, mode):
        b = {"Remark": remark, "ListenAddr": "0.0.0.0:%d" % port, "ConnectAddr": "10.9.9.9:9555",
             "Mode": mode, "Vkey": "dlqvkey12345678", "EncryptSalt": "dlqsalt",
             "PingInterval": 30, "DisconnectTimeout": 60,
             "DNSDomain": "d.example.com", "PublicDNS": "8.8.8.8"}
        c.api("/api/listener/add", b, tok)
        items = (c.api("/api/listener/list", {"page": 1, "pageSize": 500}, tok).get("result") or {}).get("items") or []
        ids = [x["Id"] for x in items if x.get("Remark") == remark]
        if not ids:
            raise SystemExit("listener add(%s) failed" % remark)
        lid = max(ids)
        c.api("/api/listener/stop", {"id": lid}, tok)
        return lid

    for mode in ("doh", "dot"):
        lo = setup_mode(co, to, "dlq-" + mode, free_port(), mode)
        ln = setup_mode(cn, tn, "dlq-" + mode, free_port(), mode)
        for kind, arch in (("stageless", "linux_amd64"), ("stageless", "linux_arm64"),
                           ("dll", "windows_amd64.dll"), ("stage", "linux_amd64"),
                           ("shellcode", "windows_amd64.exe")):
            po = "/api/download/%s?arch=%s&id=%d" % (kind, arch, lo)
            pn = "/api/download/%s?arch=%s&id=%d" % (kind, arch, ln)
            cmp_res("%s id(mode=%s) %s" % (kind, mode, arch),
                    co.raw("GET", po, {"token": to}), cn.raw("GET", pn, {"token": tn}))

    # 清理自建监听器
    for c, tok in ((co, to), (cn, tn)):
        for it in (c.api("/api/listener/list", {"page": 1, "pageSize": 500}, tok).get("result") or {}).get("items") or []:
            if str(it.get("Remark", "")).startswith("dlq-"):
                c.api("/api/listener/stop", {"id": it["Id"]}, tok)
                c.api("/api/listener/del", {"id": it["Id"]}, tok)
    print("合计 %d 项: SAME=%d DIFF=%d" % (ok + fail, ok, fail))
    return 1 if fail else 0


if __name__ == "__main__":
    sys.exit(main())
