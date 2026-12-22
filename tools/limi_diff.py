#!/usr/bin/env python3
"""limi_diff.py —— "超授权"（在线客户端数 > 授权 ClientNum）拨号分支对拍。

第 101/102 轮是手工测的，这里固化成脚本：自动把两侧 conf 的 license 换成
ClientNum=1 的一份（用 rework/tools/vslic.py 现生成）、重启、用两个 fakeclient
把在线数顶到 2，然后拨号比"服务端 4 字节回包"：

  * 拨号 vkey = 在线客户端的 VerifyKey（→ 密钥 = md5hex(VerifyKey)）→ 两边都回 `limi`
  * 拨号 vkey 随便 → 两边都不回包

跑完（不管成功失败）会把两份 conf 还原并重启。

用法（容器里）：
    cd /w/rebuild && python3 tools/limi_diff.py
"""
import json
import os
import re
import socket
import subprocess
import sys
import time
import urllib.request as u

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import dial_diff as D  # noqa: E402

ORIG = D.ORIG
NEW = D.NEW
CONFS = [os.environ.get("VS_CONF_ORIG", "/w/dev/cmp/conf/setting.conf"),
         os.environ.get("VS_CONF_NEW", "/w/rebuild/conf/setting.conf")]
RUNSH = os.environ.get("VS_RUNSH", "/w/dev/cmp/run.sh")
VSLIC = os.environ.get("VS_VSLIC", "/w/rework/tools/vslic.py")
FAKECLIENT = os.environ.get("VS_FAKECLIENT", "/tmp/fakeclient")


def call(base, path, body=None, tok=None):
    r = u.Request(base + path, data=json.dumps(body or {}).encode(),
                  headers={"Content-Type": "application/json"})
    if tok:
        r.add_header("token", tok)
    with u.urlopen(r, timeout=60) as x:
        return json.loads(x.read() or b"{}")


def login(base):
    return (call(base, "/api/login", {"username": "admin", "password": "qwe123qwe"}).get("result") or {}).get("token", "")


def gen_lic(num):
    out = subprocess.run([sys.executable, VSLIC, "gen", "--name", "public", "--pass-uuid",
                          "--client-num", str(num), "--expiry", "20991201", "--vip",
                          "--not-test", "-q"], capture_output=True, text=True, check=True)
    return out.stdout.strip().splitlines()[-1].strip()


def set_lic(lic):
    for p in CONFS:
        s = open(p).read()
        s = re.sub(r"^license=.*$", "license=" + lic.replace("\\", "\\\\"), s, flags=re.M)
        open(p, "w").write(s)


def bring(base, portbase):
    tok = login(base)
    ps = []
    for i in (1, 2):
        port = portbase + i
        call(base, "/api/listener/add", {
            "Remark": "lim%d" % i, "ListenAddr": "0.0.0.0:%d" % port,
            "ConnectAddr": "127.0.0.1:%d" % port, "Mode": "tcp",
            "Vkey": "limvkey%d" % i, "EncryptSalt": "limsalt%d" % i,
            "PingInterval": 30, "DisconnectTimeout": 60}, tok)
        items = (call(base, "/api/listener/list", {"page": 1, "pageSize": 500}, tok).get("result") or {}).get("items") or []
        lid = max(x["Id"] for x in items if x.get("Remark") == "lim%d" % i)
        call(base, "/api/listener/stop", {"id": lid}, tok)
        time.sleep(0.1)
        call(base, "/api/listener/start", {"id": lid}, tok)
        time.sleep(0.3)
        ps.append(subprocess.Popen(
            [FAKECLIENT, "-addr", "127.0.0.1:%d" % port, "-vkey", "limvkey%d" % i,
             "-salt", "limsalt%d" % i, "-keep", "120s", "-ping", "2s",
             "-ver", "hex:05000000|4.9.3", "-reply", '{"data":"hi"}', "-tag", "lim%d" % i],
            stdout=open("/tmp/limi_fc_%d.log" % port, "w"), stderr=subprocess.STDOUT))
    return tok, ps


def main():
    old = {p: open(p).read() for p in CONFS}
    procs = []
    try:
        set_lic(gen_lic(1))
        subprocess.run(["sh", RUNSH], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=300)
        t_o, p_o = bring(ORIG, 26810)
        t_n, p_n = bring(NEW, 26820)
        procs = p_o + p_n
        time.sleep(4)
        for base, tok in ((ORIG, t_o), (NEW, t_n)):
            d = call(base, "/api/dashboard/info", {}, tok).get("result") or {}
            print("%s clientNum=%s online=%s" % (base, d.get("clientNum"), d.get("clientOnlineCount")))
        same = diff = 0
        for name, vk in (("limi_hit", "limvkey1"), ("limi_miss", "nopevkey")):
            a = D.dial_scenario(ORIG, "dialdiff", vk, None)
            b = D.dial_scenario(NEW, "dialdiff", vk, None)
            ok = a[0] == b[0]
            same += ok
            diff += (not ok)
            print("  %s %-10s 官方=%s 重建=%s" % ("SAME" if ok else "DIFF", name, a[0], b[0]))
        print("合计 2 条: SAME=%d DIFF=%d" % (same, diff))
        return 0 if diff == 0 else 1
    finally:
        for p in procs:
            try:
                p.terminate()
            except Exception:  # noqa: BLE001
                pass
        for p, s in old.items():
            open(p, "w").write(s)
        subprocess.run(["sh", RUNSH], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=300)


if __name__ == "__main__":
    sys.exit(main())
