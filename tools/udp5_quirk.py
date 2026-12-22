#!/usr/bin/env python3
"""udp5_quirk.py —— 官方 4.9.3 的 socks5 cmd=3 裸回显崩溃 quirk 对拍（PLAN 1.8）。

背景（第 127 轮发现、第 131 轮确认触发机理）：
  fakeclient 默认把 udp5 当普通请求，回 `[u32 LE len]["->|"正文"|<-"]`；
  若 FCUDP5=1 把它当流回显裸数据帧，正文开头是 socks5 UDP 头 `00 00 00 01`，
  官方把前 4 字节按 LE 读成长度 = 16MB → 切片越界 panic → 进程 exit 2 静默退出。
  rebuild 默认安全截断（截到实际剩余长度），`VSQUIRK=udp5` 可复刻官方崩溃。

用例（每个场景都会重跑 /w/dev/cmp/run.sh 拿干净服务端）：
  1. 官方 + FCUDP5=1：管理口 8083 掉线（进程 exit 2），UDP 关联无回包；
  2. rebuild 默认 + FCUDP5=1：管理口 18084 仍在线，UDP 收到去掉 4 字节前缀的数据，
     TCP 关联 EOF（与官方正常路径一致）；
  3. rebuild + VSQUIRK=udp5 + FCUDP5=1：管理口 18084 掉线（exit 2），UDP 无回包。

前置：与 s5udp_diff.py 相同（本地 /tmp/fakeclient、两侧监听器由本工具自建自清）。
"""
import os
import socket
import struct
import subprocess
import sys
import time
import urllib.error
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(HERE)


def load_harness():
    src = open(os.path.join(HERE, "s5udp_diff.py"), encoding="utf-8").read()
    prefix = src.split("def main():")[0]
    g = {"__file__": os.path.join(HERE, "s5udp_diff.py")}
    exec(compile(prefix, "s5udp_diff.py", "exec"), g)
    return g


def reset(quirk=""):
    env = os.environ.copy()
    if quirk:
        env["VSQUIRK"] = quirk
    else:
        env.pop("VSQUIRK", None)
    subprocess.run(["sh", "/w/dev/cmp/run.sh"], env=env, cwd="/w/dev/cmp",
                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def alive(port):
    """能连上 HTTP 端口并拿到任意响应（404/401 也算活着）即视为进程还在。"""
    try:
        urllib.request.urlopen("http://127.0.0.1:%d/api/version" % port, timeout=1).close()
        return True
    except urllib.error.HTTPError:
        return True
    except Exception:
        return False


def one(g, side, base, port):
    os.environ["FCUDP5"] = "1"
    try:
        g["_one_side"](side, base, "1", g["_DGRAM"])
    except Exception as e:  # noqa: BLE001
        # 服务端崩了之后 teardown 的接口清理会报连接失败，忽略
        print("  (side %s teardown/log: %s: %s)" % (side, type(e).__name__, e))
    time.sleep(0.8)
    return alive(port)


def main():
    if not os.path.exists("/tmp/fakeclient"):
        subprocess.run(["/usr/local/go/bin/go", "build", "-o", "/tmp/fakeclient",
                        "./tools/fakeclient"], cwd=ROOT, check=True)
    g = load_harness()
    # 和 s5udp_diff 的 basic 用例同一个数据报
    v4 = socket.inet_aton("127.0.0.1") + struct.pack(">H", 9999)
    g["_DGRAM"] = b"\x00\x00\x00\x01" + v4 + b"E0"
    g["VERBOSE"] = False
    ok = fail = 0

    def check(name, cond, detail=""):
        nonlocal ok, fail
        if cond:
            ok += 1
            print("OK   %-36s %s" % (name, detail))
        else:
            fail += 1
            print("DIFF %-36s %s" % (name, detail))

    # 1. 官方 + FCUDP5=1 → exit 2（管理口挂掉）
    reset()
    before = alive(8083)
    after = one(g, "o", "http://127.0.0.1:8083", 8083)
    check("orig-alive-before", before, "8083 up")
    check("orig-fcudp5-exits", not after, "8083 down after raw echo")

    # 2. rebuild 默认 + FCUDP5=1 → 不崩，安全截断后回给 UDP 用户
    reset()
    # 需要拿一次 UDP 回包结果：重写 _one_side 不方便，直接在这里重放一份最小步骤
    # （复用 Side 的 setup/assoc/teardown）。
    sd = g["Side"]("http://127.0.0.1:18084", "qdefault")
    sd.setup("1")
    resp = "timeout"
    tcp = "?"
    try:
        c, ip, port, _hs = sd.assoc()
        uc = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        uc.settimeout(3)
        uc.sendto(g["_DGRAM"], (ip, port))
        try:
            resp = uc.recvfrom(2048)[0].hex()
        except Exception:
            pass
        c.settimeout(2)
        try:
            tcp = "EOF" if c.recv(1) == b"" else "data"
        except Exception as e:  # noqa: BLE001
            tcp = type(e).__name__
        uc.close()
        c.close()
    finally:
        sd.teardown()
    time.sleep(0.5)
    up = alive(18084)
    check("new-default-stays-alive", up, "18084 up")
    # 裸回显原文 = 00000001 7f000001270f 4530，去掉 4 字节前缀 = 7f000001270f4530
    check("new-default-udp-reply", resp == "7f000001270f4530", "resp=%s" % resp)
    check("new-default-tcp-eof", tcp == "EOF", "tcp=%s" % tcp)

    # 3. rebuild + VSQUIRK=udp5 → 复刻官方 exit 2
    reset("udp5")
    before = alive(18084)
    after = one(g, "n", "http://127.0.0.1:18084", 18084)
    check("new-quirk-alive-before", before, "18084 up")
    check("new-quirk-fcudp5-exits", not after, "18084 down after raw echo")

    # 收尾：恢复干净的默认 harness
    reset()
    print("合计 %d 项: PASS=%d FAIL=%d" % (ok + fail, ok, fail))
    return 0 if fail == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
