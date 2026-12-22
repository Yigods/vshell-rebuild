#!/usr/bin/env python3
"""kcp_diff.py —— kcp 虚连接（Mode=kcp）上的字节级对拍：官方 8083 vs rebuild 18084。

第 94 轮：kcp（以及 dns/doh/dot/oss 那条"虚连接"线）是**裸字节流**，帧全靠
readKCP() 拆（4 字节 flag / 5·13 字节控制帧 / 7 字节头 + 载荷），没有 tcp/ws 那层
AEAD 帧。这一轮用它确认了两件事：

  1. 第 93 轮那套"role 之后按字节流校验"（main 的 [u32 len]、chan 的帧头，
     尤其是 type=06 会让 tcp 上的官方进程直接退出）**在 kcp 上不生效**：
     官方 kcp chan 收到 `06 01 00 00 00` 照样活着。
  2. 已经定了 role 的连接再收到 "main"/"chan"/"conf" 串，官方什么都不做
     （chan 上再发 "chan" 不会又发 00、发 "conf" 也不回 01）。

探针是 tools/kcpprobe（Go，走 kcp-go 握手 + conf 登记 + role 连接上发任意字节）。
用法（容器内，run.sh 起好环境后）：
    cd /w/rebuild && python3 tools/kcp_diff.py
"""
import json
import os
import re
import subprocess
import sys
import time
import urllib.request as u

ORIG = os.environ.get("VS_ORIG", "http://127.0.0.1:8083")
NEW = os.environ.get("VS_NEW", "http://127.0.0.1:18084")
P_ORIG = int(os.environ.get("VS_KCP_ORIG", "25556"))
P_NEW = int(os.environ.get("VS_KCP_NEW", "25555"))
SALT, VKEY = "kcppsalt", "kcppvkey"
PROBE = "/tmp/kcpprobe"
USER, PASS = "admin", "qwe123qwe"


def call(base, path, body=None, tok=None):
    r = u.Request(base + path, data=json.dumps(body or {}).encode(),
                  headers={"Content-Type": "application/json"})
    if tok:
        r.add_header("token", tok)
    with u.urlopen(r, timeout=30) as x:
        return json.loads(x.read() or b"{}")


def alive(base):
    try:
        u.urlopen(base + "/api/version", timeout=3).read()
        return True
    except u.HTTPError:
        return True
    except Exception:
        return False


def setup(base, port):
    tok = (call(base, "/api/login", {"username": USER, "password": PASS}).get("result") or {}).get("token", "")
    items = (call(base, "/api/listener/list", {"page": 1, "pageSize": 500}, tok).get("result") or {}).get("items") or []
    rows = [x for x in items if x.get("Remark") == "kcpprobe"]
    # 第 105 轮：**有就复用，别每次都 add**。脚本连跑第二次时再 add 一条同端口的
    # listener，官方会因为端口被占回 "listener N start error addr … open failed"，
    # 并且顺手把旧那条停掉、进程随后直接退出 → 下一次整套工具全 Connection refused。
    if not rows:
        call(base, "/api/listener/add", {
            "Remark": "kcpprobe", "ListenAddr": "0.0.0.0:%d" % port,
            "ConnectAddr": "127.0.0.1:%d" % port, "Mode": "kcp", "Vkey": VKEY,
            "EncryptSalt": SALT, "PingInterval": 30, "DisconnectTimeout": 60}, tok)
        items = (call(base, "/api/listener/list", {"page": 1, "pageSize": 500}, tok).get("result") or {}).get("items") or []
        rows = [x for x in items if x.get("Remark") == "kcpprobe"]
    lid = max(x["Id"] for x in rows)
    # 第 105 轮：**别再 stop**。跑完这 18 条探针后再 stop 这条 kcp listener，官方进程
    # 会当场退出（"listener N stop" 之后日志就没了）→ 下一次执行全 Connection refused。
    # 直接 start（已启动时官方回 "already start"）即可，效果一样且幂等。
    call(base, "/api/listener/start", {"id": lid}, tok)
    time.sleep(0.3)


# 时间戳长度随 RFC3339Nano 小数尾零变化（30/29 字节，Go 的 2 字节长度字段随之变），
# 归一化时连 7 字节头里的长度一起遮掉，只比类型与结构。
TS = re.compile(rb"\x00\xff\xff\xff\xff.\x00\d{4}-\d\d-\d\dT[\d:.]+Z", re.S)


def norm(hexs):
    try:
        b = bytes.fromhex(hexs.strip())
    except Exception:
        return hexs
    b = TS.sub(b"<PING>", b)
    return b.hex()


def probe(port, role, seq):
    cmd = [PROBE, "-addr", "127.0.0.1:%d" % port, "-salt", SALT, "-vkey", VKEY,
           "-host", "kcpprobe%d" % port, "-role", role, "-seq", seq, "-wait", "800"]
    r = subprocess.run(cmd, capture_output=True, text=True, timeout=60)
    out = r.stdout.strip()
    if out.startswith("OUT "):
        out = out[4:]
    return out


CASES = [
    ("chan", "78"),                              # 1 字节垃圾
    ("chan", "616263"),                          # 3 字节
    ("chan", "0601000000"),                      # type=06：tcp 上会让官方退出，kcp 上不会
    ("chan", "0601000000000000"),
    ("chan", "0000000000"),                      # ping 头（len=0）——kcp 上不关连接
    ("chan", "020000006162"),
    ("chan", "00ffffffff1e00,323032362d31322d31365430353a30303a30302e3030303030303030305a"),  # 正常 ping → 08 回显
    ("chan", "036d61696e"),                      # "ch"+"main" 混着
    ("chan", "6d61696e"),                        # 已 chan 再发 "main" → 官方无动作
    ("chan", "6368616e"),                        # 已 chan 再发 "chan" → 官方无动作
    ("chan", "636f6e66"),                        # 已 chan 再发 "conf" → 官方无动作
    ("main", "78"),
    ("main", "0400000061626364"),                # [u32 len=4]"abcd"
    ("main", "00000000"),                        # 长度 0
    ("main", "0100000041"),
    ("", "6368616e"),                            # 无 role 直接发 "chan" → 收到 00（时间戳归一）
    ("", "6d61696e"),                            # 无 role 发 "main"
    ("", "636f6e66"),                            # 无 role 发 "conf" → 01
]


def main():
    if not os.path.exists(PROBE):
        subprocess.run(["/usr/local/go/bin/go", "build", "-o", PROBE, "./tools/kcpprobe"], check=True)
    # 第 106 轮：官方有个自家 quirk——kcp 探针跑多了它会打
    # `mux: ping time out, checktime 61 threshold 60` 并 **os.Exit(2)**（/tmp/orig_exit
    # 里能抓到 exit=2），之后整条工具链全是 Connection refused。所以开跑前先探活，
    # 有一边死了就重跑一次 run.sh 把环境拉回来。
    if not (alive(ORIG) and alive(NEW)):
        subprocess.run(["sh", "/w/dev/cmp/run.sh"], stdout=subprocess.DEVNULL,
                       stderr=subprocess.DEVNULL, timeout=300)
        time.sleep(2)
    setup(ORIG, P_ORIG)
    setup(NEW, P_NEW)
    same = diff = 0
    for role, seq in CASES:
        a = norm(probe(P_ORIG, role, seq))
        ala = alive(ORIG)
        b = norm(probe(P_NEW, role, seq))
        alb = alive(NEW)
        if a == b and ala == alb:
            same += 1
            print("  SAME role=%-4s %-44s -> %s" % (role or "-", seq[:44], a[:44]))
        else:
            diff += 1
            print("  DIFF role=%-4s %-44s\n    官方: %s alive=%s\n    重建: %s alive=%s"
                  % (role or "-", seq[:44], a[:80], ala, b[:80], alb))
        if not ala or not alb:
            break
    print("合计 %d 条: SAME=%d DIFF=%d" % (len(CASES), same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
