"""rclient：用**真客户端**跑一次端到端实验，附带一组可量化的指标。

和第 17 轮的 `tools/e2e.py` 不同：e2e 用的是我们自己写的 `fakeclient`（确定性、
但不代表真客户端），这里跑的是官方载荷解出来的**真客户端**，所以能测出
"真客户端到底认不认我们的服务端"。

指标（都从服务端 debug 日志里数出来）：

  采纳    客户端在 main/chan 上用 md5(VerifyKey) 当会话密钥的次数
          （= 它接受了我们下发的 VerifyKey；只发 conf 的那种连接不算）
  conf    客户端重发登记的条数（**越少越好**：官方稳态只登记一次）
  main    发 "main" 的连接数
  chan    发 "chan" 的连接数（= 数据面通道，请求要靠它）
  请求    每秒打一次 file/ls，统计成功数/延迟

用法（在容器里、/w/rebuild 下）：

  python3 tools/rclient.py <tag> <请求秒数> [ENV=VAL ...]

  python3 tools/rclient.py r1 60                       # 默认配置
  python3 tools/rclient.py r2 60 VSSEGGAP=500          # 带实验开关
  python3 tools/rclient.py r3 45 HPROXY=1              # 中间插一个 TCP 代理

`HPROXY=1` 会让监听器的 ConnectAddr 指向 `tools/rclient.py` 自己起的
`/tmp/proxy.py`（需要先 `docker cp` 进去），用来对照"多一跳代理"时客户端的
行为差异 —— 实测**过代理时客户端明显更愿意采纳 VerifyKey**，说明差别在
线缆时序上，不在载荷/配置里。

跑之前会先 `pkill` 掉同 tag 的客户端和所有 `./rv`，并等 web 端口真的空出来。
容器里**没有 `ss`/`netstat`**（debian:bookworm-slim 裸镜像），端口占用直接读
`/proc/net/tcp`，否则永远等不到"端口空出来"而误报"rv 起不来"。

注意：容器里僵尸进程会一直累积（没有 init 收尸），超过 100 个之后 fork/线程
都会开始失败，表现就是"同一套配置忽好忽坏"。每轮实验前 `ps -eo stat | grep -c Z`
查一下，超了就 `docker restart vs` 再重来 —— 这是本轮最大的噪声源。
"""

import json
import os
import random
import re
import subprocess
import sys
import time
import urllib.request as u

TAG = sys.argv[1]
SECS = float(sys.argv[2])
EXTRA = dict(a.split("=", 1) for a in sys.argv[3:])
# WEBPORT 指向一个**已经在跑**的服务端（8083 = 官方那套 dev/run2），这时不自己
# 起 rv；不给就自己起重建版（18084）。
WEB = int(os.environ.get("WEBPORT", "18084"))
LOG = "/tmp/h-%s.log" % TAG


def sh(cmd):
    return subprocess.run(cmd, shell=True, capture_output=True, text=True).stdout


def port_busy(port):
    # 容器里没装 iproute2（没有 ss/netstat），直接读 /proc/net/tcp（十六进制端口）。
    hexport = ":%04X" % port
    for f in ("/proc/net/tcp", "/proc/net/tcp6"):
        try:
            for line in open(f).read().splitlines()[1:]:
                parts = line.split()
                if len(parts) > 3 and parts[1].endswith(hexport) and parts[3] == "0A":
                    return True
        except OSError:
            pass
    return False


def call(path, body=None, tok=None, timeout=25):
    req = u.Request("http://127.0.0.1:%d%s" % (WEB, path),
                    data=None if body is None else json.dumps(body).encode(),
                    headers={"Content-Type": "application/json"})
    if tok:
        req.add_header("token", tok)
    t = time.time()
    try:
        r = u.urlopen(req, timeout=timeout)
        return r.status, r.read(), (time.time() - t) * 1000
    except Exception as e:
        return 0, str(e).encode(), (time.time() - t) * 1000


def count(pat):
    return sh("grep -c '%s' %s" % (pat, LOG)).strip()


def zombies():
    """容器里僵尸进程数。

    容器 PID 1 如果不是 init（比如 `sleep infinity`），子进程退出后没人收尸，僵尸
    会一直堆：实测跑到第 20 多轮时攒到 164、555 个，之后"同一个配置忽好忽坏"，
    全是调度被拖慢导致的假象。这里把它打出来，一眼就知道该 `docker restart` 了。
    """
    n = 0
    try:
        for pid in os.listdir("/proc"):
            if not pid.isdigit():
                continue
            try:
                with open("/proc/%s/stat" % pid) as f:
                    st = f.read().split(") ", 1)[1].split()[0]
            except Exception:  # noqa: BLE001
                continue
            if st.startswith("Z"):
                n += 1
    except Exception:  # noqa: BLE001
        return -1
    return n


def finish(tok, before, lid, external, TAG):
    """收尾：删掉自己造的监听器和这一轮新登记的客户端行，再杀进程。

    不清理的话紧跟着跑 fuzz/compare（它们比 listener/list、client/list 的内容和
    分页 Id）会多出一行，看到 Id 对不上。规则和 e2e / smoke / compare 一致。
    """
    call("/api/listener/del", {"id": lid}, tok)
    items = json.loads(call("/api/client/list", {"page": 1, "pageSize": 500}, tok)[1])["result"]["items"] or []
    extra = [i["Id"] for i in items if i["Id"] not in before]
    if extra:
        call("/api/client/dellist", {"id": extra}, tok)
    sh("pkill -f 'cli-%s'" % TAG)
    if not external:
        sh("pkill -f '\\./rv'")
    return 0


def chan_alive():
    """窗口结束时还活着的 chan 数 = 通告数 - 已结束数。

    `chan_lifetimes` 只统计**已经结束**的 chan（日志里那行 `连接结束 role=chan`），
    一直活到我们杀进程的那种 chan 根本不会打这行 —— 于是"存活: -"既可能是
    "没有 chan"，也可能是"chan 一直活着"，两者差别巨大，必须分开看。
    """
    return int(count('收到 "chan"') or 0) - int(count("连接结束 role=chan") or 0)


def chan_lifetimes():
    """chan 连接的存活时长列表（秒）。chan 只有活着才能承载请求。"""
    out = sh("grep '连接结束 role=chan' %s" % LOG)
    vals = []
    for line in out.splitlines():
        m = re.search(r"时长=([0-9.]+)(ms|s)", line)
        if m:
            v = float(m.group(1))
            vals.append(v / 1000.0 if m.group(2) == "ms" else v)
    return " ".join("%.2fs" % v for v in vals) or "-"


def main():
    external = WEB != 18084
    sh("pkill -f 'cli-%s'" % TAG)
    if not external:
        sh("pkill -f '\\./rv'")
        for _ in range(80):
            if not port_busy(WEB):
                break
            time.sleep(0.25)
        else:
            print("%s: 端口 %d 一直占用" % (TAG, WEB))
            return 1
        env = dict(os.environ)
        # 请求等 3 秒就够采样了：默认 20 秒的话 60 秒窗口只能拿到 3 个样本，
        # 指标噪声太大。要复现真实超时行为再显式给 VSWAIT=20。
        env.setdefault("VSWAIT", "3")
        env.update(EXTRA)
        log = open(LOG, "w")
        # CONF 可以指一份别的配置目录（比如把 log_level 调低的副本），用来二分
        # "调试日志本身是否拖慢了握手时序"。
        cdir = os.environ.get("CONF", "conf")
        subprocess.Popen(["./rv", "-conf", cdir, "-db", "/tmp/rv.db", "-plugins", "plugins"],
                         cwd="/w/rebuild", stdout=log, stderr=log, env=env, start_new_session=True)
    for _ in range(80):
        if not port_busy(WEB):
            time.sleep(0.25)
            continue
        st, b, _ = call("/api/login", {"username": "admin", "password": "qwe123qwe"}, timeout=2)
        if st == 200:
            break
        time.sleep(0.25)
    else:
        print("%s: rv 起不来" % TAG)
        return 1
    tok = json.loads(call("/api/login", {"username": "admin", "password": "qwe123qwe"})[1])["result"]["token"]

    def online_ids():
        items = json.loads(call("/api/client/list", {"page": 1, "pageSize": 500}, tok)[1])["result"]["items"] or []
        return {i["Id"] for i in items if i.get("IsConnect")}

    before = online_ids()
    # 端口随机：按 tag 末尾字符推导时，几次实验会撞同一个端口，而"端口被占"
    # 会让 listener/add 直接失败（后面取 Id 就 StopIteration）。
    port = random.randint(28100, 28900)
    while port_busy(port):
        port = random.randint(28100, 28900)
    conn_addr = "127.0.0.1:%d" % port
    if EXTRA.pop("HPROXY", ""):
        pport = port + 1000
        subprocess.Popen(["python3", "/tmp/proxy.py", str(pport), str(port), "/tmp/h-%s.proxy" % TAG],
                         stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True)
        time.sleep(1)
        conn_addr = "127.0.0.1:%d" % pport
    st, body, _ = call("/api/listener/add", {"Remark": TAG, "ListenAddr": "0.0.0.0:%d" % port,
                               "ConnectAddr": conn_addr, "Mode": "tcp",
                               "Vkey": TAG + "vkey123456789", "EncryptSalt": TAG + "salt",
                               "PingInterval": 5, "DisconnectTimeout": 30}, tok)
    items = json.loads(call("/api/listener/list", {"page": 1, "pageSize": 200}, tok)[1])["result"]["items"] or []
    lid = next((i["Id"] for i in items if i["Remark"] == TAG), 0)
    if not lid:
        print("%s: 监听器没建起来 %s" % (TAG, body[:120]))
        if not external:
            sh("pkill -f '\\./rv'")
        return 1
    for p in ("stop", "start"):
        call("/api/listener/" + p, {"id": lid}, tok)
        time.sleep(0.3)
    blob = call("/api/download/stageless?id=%d&arch=linux_arm64" % lid, tok=tok, timeout=60)[1]
    path = "/tmp/cli-%s.bin" % TAG
    open(path, "wb").write(blob)
    os.chmod(path, 0o755)
    print("%s %s 载荷 %d B" % (TAG, EXTRA, len(blob)))

    subprocess.Popen([path], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                     start_new_session=True)
    t0 = time.time()
    cid = None
    while time.time() - t0 < 150:
        after = online_ids()
        new = after - before
        if new:
            cid = max(new)
            break
        # 客户端可能被 conf 复用成一条"本来就在线"的老行（keyByHost 按主机名复用
        # VerifyKey），这时新增集合恒为空。但也不能一上来就退回"在线集合里 Id 最大
        # 的那条"——刚启动的那几秒种子库里本来就躺着在线老行，会认错人。等 10 秒
        # 还没有新增再说。
        if after and time.time() - t0 > 10:
            cid = max(after)
            break
        time.sleep(0.5)
    if cid is None:
        print("%s: 客户端 150s 没上线（conf=%s）" % (TAG, count('收到 "conf"')))
        sh("pkill -f 'cli-%s'" % TAG)
        sh("pkill -f '\\./rv'")
        return 1
    online = time.time() - t0
    print("%s 客户端 %d 上线 %.1fs" % (TAG, cid, online))

    ok = bad = 0
    lat = []
    # NOREQ=1：完全不发请求，只看 chan 自己活多久（用来判断"chan 短命"是客户端
    # 关的还是被我们自己的请求消耗掉的）。
    if os.environ.get("NOREQ"):
        time.sleep(SECS)
        print("%s NOREQ 模式：不发请求" % TAG)
        print("%s 哑连接(无客户端密钥)=%s" % (TAG, count("读客户端密钥失败")))
        print("%s 采纳(命中md5VerifyKey)=%s 角色 conf=%s main=%s chan=%s  连接=%s"
              % (TAG, count("命中 md5"), count('收到 "conf"'), count('收到 "main"'),
                 count('收到 "chan"'), count("接入")))
        print("%s chan 存活: %s （窗口结束时仍活着 %d 条）" % (TAG, chan_lifetimes(), chan_alive()))
        print("%s 环境: 僵尸进程 %d 条（>100 就 docker restart）" % (TAG, zombies()))
        return finish(tok, before, lid, external, TAG)

    t0 = time.time()
    while time.time() - t0 < SECS:
        st, b, ms = call("/api/file/ls", {"id": cid, "path": "/tmp"}, tok)
        try:
            d = json.loads(b)
        except Exception:
            d = {}
        # file/ls 的 result 是 {"items": [...], "total": N}——**不是** data。
        # 这里一开始写成 "data" in result，导致明明成功的请求全被算成失败。
        res = d.get("result") or {}
        if d.get("code") == 0 and isinstance(res.get("items"), list):
            ok += 1
            lat.append(ms)
        else:
            bad += 1
        time.sleep(1)
    lat.sort()
    print("%s 请求 成功=%d 失败=%d 中位=%s P90=%s 最大=%s"
          % (TAG, ok, bad,
             "%.0fms" % lat[len(lat) // 2] if lat else "-",
             "%.0fms" % lat[int(len(lat) * 0.9)] if lat else "-",
             "%.0fms" % lat[-1] if lat else "-"))
    print("%s 哑连接(无客户端密钥)=%s" % (TAG, count("读客户端密钥失败")))
    print("%s 采纳(命中md5VerifyKey)=%s 角色 conf=%s main=%s chan=%s  连接=%s"
          % (TAG, count("命中 md5"), count('收到 "conf"'), count('收到 "main"'),
             count('收到 "chan"'), count("接入")))
    print("%s chan 存活: %s （窗口结束时仍活着 %d 条）" % (TAG, chan_lifetimes(), chan_alive()))
    print("%s 环境: 僵尸进程 %d 条（>100 就 docker restart）" % (TAG, zombies()))
    return finish(tok, before, lid, external, TAG)


sys.exit(main())
