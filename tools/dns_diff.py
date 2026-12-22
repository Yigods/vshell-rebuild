#!/usr/bin/env python3
"""dns_diff.py —— dns 监听器的应答对拍（官方 8083 vs 重建版 18084，36 条报文逐字节比）。

第 92 轮把官方 DNS 应答器的边界量出来了（都是拿畸形/边角报文试出来的）：

  | 输入 | 官方 |
  |---|---|
  | 本域名（t.vs / www.t.vs）A/AAAA/TXT/ANY/MX | NXDOMAIN，**AA=1**（flags 0x8403），question 回显 |
  | 非本域（other.com） | NXDOMAIN，**AA=0**（flags 0x8003） |
  | QDCOUNT=0 / 2 | FORMERR（flags 0x8001、qd 原样、只回显问题段；qd=2 时会做名字压缩） |
  | OPCODE != 0 | NOTIMP（flags 0x8404、问题段回显） |
  | QR=1（是应答不是查询） | 不回 |
  | 包长 < 12、问题段截断 | 不回 |
  | header 的 counts 和字节数对不上（多出来的尾巴 / 附加段乱塞） | 不回 |
  | 附加段带 OPT（EDNS0，counts 对得上） | 正常应答 + OPT 原样回显 |
  | 空包 / 5 字节 / 只有 header 的 qd=1 | 不回（qd=0 的裸 header 回 FORMERR） |

用法（容器内，/w/dev/cmp/run.sh 起好环境后）：
    cd /w/rebuild && python3 tools/dns_diff.py
"""
import json
import os
import socket
import struct
import sys
import time
import urllib.request as u

ORIG = os.environ.get("VS_ORIG", "http://127.0.0.1:8083")
NEW = os.environ.get("VS_NEW", "http://127.0.0.1:18084")
USER, PASS = "admin", "qwe123qwe"


def call(base, path, body=None, tok=None):
    r = u.Request(base + path, data=json.dumps(body or {}).encode(),
                  headers={"Content-Type": "application/json"})
    if tok:
        r.add_header("token", tok)
    with u.urlopen(r, timeout=30) as x:
        return json.loads(x.read() or b"{}")


def qname(name):
    out = b""
    for p in name.split("."):
        if p:
            out += bytes([len(p)]) + p.encode()
    return out + b"\x00"


def query(name, qtype=1, qclass=1, qid=0x1234, flags=0x0100, extra=b"", qd=1):
    return (struct.pack(">HHHHHH", qid, flags, qd, 0, 0, 0) + qname(name)
            + struct.pack(">HH", qtype, qclass) + extra)


def withhdr(qd, an, ns, ar, body, flags=0x0100, qid=0x1234):
    return struct.pack(">HHHHHH", qid, flags, qd, an, ns, ar) + body


Q = qname("t.vs") + struct.pack(">HH", 1, 1)
OPT = b"\x00\x00\x29\x10\x00\x00\x00\x00\x00\x00\x00"

CASES = {
    # 正常/非本域
    "t.vs_a": query("t.vs"),
    "www_t_vs_a": query("www.t.vs"),
    "other_a": query("other.com"),
    "t.vs_aaaa": query("t.vs", 28),
    "t.vs_txt": query("t.vs", 16),
    "t.vs_any": query("t.vs", 255),
    "t.vs_mx": query("t.vs", 15),
    "t_vs_upper": query("T.VS"),
    "many_labels": query(".".join(["a"] * 10) + ".t.vs"),
    "longlabel": query("a" * 60 + ".t.vs"),
    "rd0": query("t.vs", flags=0x0000),
    "cd_flag": query("t.vs", flags=0x0110),
    "ad_flag": query("t.vs", flags=0x0120),
    "tc_flag": query("t.vs", flags=0x0300),
    # 畸形/边角
    "empty": b"",
    "short5": b"\x12\x34\x01",
    "hdr12": struct.pack(">HHHHHH", 0x2222, 0x0100, 0, 0, 0, 0),
    "qd0": struct.pack(">HHHHHH", 0x5555, 0x0100, 0, 0, 0, 0),
    "hdr_qd1_none": struct.pack(">HHHHHH", 0x2222, 0x0100, 1, 0, 0, 0),
    "qr1": struct.pack(">HHHHHH", 0x3333, 0x8100, 1, 0, 0, 0) + Q,
    "opcode2": struct.pack(">HHHHHH", 0x4444, 0x1100, 1, 0, 0, 0) + Q,
    "op1": struct.pack(">HHHHHH", 0x4444, 0x0900, 1, 0, 0, 0) + Q,
    "qd2": withhdr(2, 0, 0, 0, Q + qname("a.vs") + struct.pack(">HH", 1, 1), qid=0x1111),
    "qd0_ar1": withhdr(0, 0, 0, 1, OPT),
    "ans1": withhdr(1, 1, 0, 0, Q + b"\xc0\x0c\x00\x01\x00\x01\x00\x00\x00\x3c\x00\x04\x01\x02\x03\x04",
                    qid=0x4444),
    "trailgarbage": query("t.vs") + b"\xde\xad\xbe\xef",
    "trail16": query("t.vs") + b"\x00" * 16,
    "edns_nocount": query("t.vs", extra=OPT),          # arcount=0 但带了 OPT
    "opt_tiny": query("t.vs") + b"\x00\x00\x29\x10\x00\x00\x00\x00\x00\x00\x00",
    "opt_only_hdr": query("t.vs") + b"\x00\x00\x29",
    "edns_ok": withhdr(1, 0, 0, 1, Q + OPT),
    "edns_bad_rdlen": withhdr(1, 0, 0, 1, Q + b"\x00\x00\x29\x10\x00\x00\x00\x00\x00\x00\x05"),
    "ar_junk": withhdr(1, 0, 0, 1, Q + b"\x00\x00\x01\x00\x01\x00\x00\x00\x00\x00\x00\x04\x01\x02\x03\x04"),
    "ans_ns_ar": withhdr(1, 1, 1, 1, Q + Q + Q + Q),
    "qd1_an1_only": withhdr(1, 1, 0, 0, Q + Q),
}


def run(base, port):
    tok = (call(base, "/api/login", {"username": USER, "password": PASS}).get("result") or {}).get("token", "")
    call(base, "/api/listener/add", {
        "Remark": "dnsdiff", "ListenAddr": "0.0.0.0:%d" % port,
        "ConnectAddr": "127.0.0.1:%d" % port, "Mode": "dns", "Vkey": "dnsdiffvk",
        "EncryptSalt": "dnsdiffsalt", "DNSDomain": "t.vs", "MaxDNSsize": 512,
        "PublicDNS": "127.0.0.1:%d" % port, "PingInterval": 30, "DisconnectTimeout": 60}, tok)
    items = (call(base, "/api/listener/list", {"page": 1, "pageSize": 500}, tok).get("result") or {}).get("items") or []
    lids = [x["Id"] for x in items if x.get("Remark") == "dnsdiff"]
    lid = max(lids)
    for op in ("stop", "start"):
        call(base, "/api/listener/" + op, {"id": lid}, tok)
        time.sleep(0.25)
    out = {}
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.settimeout(0.6)
    for name, pkt in CASES.items():
        try:
            s.sendto(pkt, ("127.0.0.1", port))
            try:
                d, _ = s.recvfrom(4096)
                out[name] = d.hex()
            except socket.timeout:
                out[name] = "NO-REPLY"
        except Exception as e:
            out[name] = "EXC " + repr(e)[:40]
    s.close()
    try:
        call(base, "/api/listener/stop", {"id": lid}, tok)
        call(base, "/api/listener/del", {"id": lid}, tok)
    except Exception:
        pass
    return out


def main():
    p1, p2 = 28600 + (os.getpid() % 200), 28700 + (os.getpid() % 200)
    a = run(ORIG, p1)
    b = run(NEW, p2)
    same = diff = 0
    for k in CASES:
        if a.get(k) == b.get(k):
            same += 1
            print("  SAME %-16s %s" % (k, str(a.get(k))[:70]))
        else:
            diff += 1
            print("  DIFF %-16s\n    官方: %s\n    重建: %s" % (k, a.get(k), b.get(k)))
    print("合计 %d 条: SAME=%d DIFF=%d" % (len(CASES), same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
