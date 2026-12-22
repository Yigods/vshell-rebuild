#!/usr/bin/env python3
"""stage2_five_host.py —— 宿主机侧编排：5 个不同 hostname 容器并发跑真客户端。

为什么需要宿主机侧：官方服务端按客户端自报 HostName 复用行，同一容器里起 5 个
客户端会合并成一条；所以用 5 个 --hostname 不同的轻量容器（默认拿已构建的
vshell 镜像里的 /bin 环境，只挂载客户端二进制）连同一个 rebuild 监听器，
验证 >=5 客户端同时在线 + 每客户端并发多流。

用法（宿主机，rebuild 已在 vs 里 18084 跑着；镜像默认 vshell:4.9.3-r129 可用
IMAGE=... 覆盖）:
    python3 tools/stage2_five_host.py
"""
import json
import os
import subprocess
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.abspath(os.path.join(HERE, "..", ".."))   # /Users/yigod/vshell
SHARE = os.path.join(REPO, "stage2_five")                 # vs 里是 /w/stage2_five
IMAGE = os.environ.get("IMAGE", "vshell:4.9.3-r129")
VS = os.environ.get("VS_CONT", "vs")
ARCH = os.environ.get("STAGE2_ARCH", "linux_arm64")
N = int(os.environ.get("STAGE2_FIVE_N", "5"))
ok = fail = 0


def check(name, cond, detail=""):
    global ok, fail
    if cond:
        ok += 1
        print("  PASS", name, detail)
    else:
        fail += 1
        print("  FAIL", name, detail)


def sh(cmd, input=None, timeout=120):
    return subprocess.run(cmd, input=input, text=True, capture_output=True, timeout=timeout)


def vs_ip():
    r = sh(["docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", VS])
    return r.stdout.strip()


def vs_py(code, timeout=180):
    r = sh(["docker", "exec", "-i", VS, "python3", "-"], input=code, timeout=timeout)
    if r.returncode != 0:
        raise RuntimeError("vs_py failed: %s %s" % (r.stdout[-500:], r.stderr[-500:]))
    out = r.stdout.strip().splitlines()
    for ln in reversed(out):
        if ln.startswith("JSON:"):
            return json.loads(ln[5:])
    raise RuntimeError("vs_py no json: %r %r" % (r.stdout[-500:], r.stderr[-500:]))


PREP = r'''
import json, os, random, urllib.request as u, time
B="http://127.0.0.1:18084"
VIP=os.environ.get("S2_VIP","")
def post(path, body=None, tok=None, timeout=60):
    r=u.Request(B+path, data=json.dumps(body or {}).encode() if body is not None else None,
                headers={"Content-Type":"application/json","token":tok or ""})
    try:
        return json.loads(u.urlopen(r,timeout=timeout).read() or b"{}")
    except Exception as e:
        return {"code":-1,"message":str(e)}
def freeport():
    for _ in range(200):
        import socket
        p=random.randint(25000,29000)
        s=socket.socket(); s.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1)
        try: s.bind(("0.0.0.0",p)); s.close(); return p
        except OSError: s.close()
    raise SystemExit("no port")
tok=post("/api/login",{"username":"admin","password":"qwe123qwe"})["result"]["token"]
before=max([i["Id"] for i in (post("/api/client/list",{"page":1,"pageSize":500},tok).get("result") or {}).get("items") or []] or [0])
os.makedirs("/w/stage2_five", exist_ok=True)
lids=[]; ports=[]
for i in range(N):
    p=freeport()
    remark="s2five-%d-%d"%(os.getpid(),i)
    r=post("/api/listener/add",{"Remark":remark,"ListenAddr":"0.0.0.0:%d"%p,
        "ConnectAddr":"%s:%d"%(VIP,p),"Mode":"tcp",
        "Vkey":"s2f"+os.urandom(4).hex(),"EncryptSalt":"s2fs"+os.urandom(3).hex(),
        "PingInterval":15,"DisconnectTimeout":60},tok)
    its=(post("/api/listener/list",{"page":1,"pageSize":500},tok).get("result") or {}).get("items") or []
    lid=max([x["Id"] for x in its if x.get("Remark")==remark] or [0])
    post("/api/listener/start",{"id":lid},tok)
    req=u.Request(B+"/api/download/stageless?id=%d&arch=%s"%(lid,os.environ.get("S2_ARCH","linux_arm64")),headers={"token":tok})
    blob=u.urlopen(req,timeout=120).read()
    fp="/w/stage2_five/cli_%d.bin"%i
    open(fp,"wb").write(blob); os.chmod(fp,0o755)
    lids.append(lid); ports.append(p)
print("JSON:"+json.dumps({"tok":tok,"lids":lids,"ports":ports,"before":before}))
'''

CHECK = r'''
import json, os, sys, threading, urllib.request as u, time
B="http://127.0.0.1:18084"
d=json.loads(sys.stdin.read())
tok=d["tok"]; before=d["before"]
def post(path, body=None, timeout=30):
    r=u.Request(B+path, data=json.dumps(body or {}).encode() if body is not None else None,
                headers={"Content-Type":"application/json","token":tok})
    try: return json.loads(u.urlopen(r,timeout=timeout).read() or b"{}")
    except Exception as e: return {"code":-1,"message":str(e)}
def items():
    return (post("/api/client/list",{"page":1,"pageSize":500}).get("result") or {}).get("items") or []
mode=os.environ.get("MODE","check")
if mode=="wait":
    t0=time.time(); fresh=[]
    while time.time()-t0<45:
        fresh=[i for i in items() if i["Id"]>before and i.get("IsConnect")]
        names={i.get("HostName") for i in fresh}
        if len(fresh)>=N and len(names)>=N: break
        time.sleep(0.3)
    print("JSON:"+json.dumps({"ids":[i["Id"] for i in fresh],"hosts":sorted({i.get("HostName") for i in fresh})}))
elif mode=="verify":
    fresh=[i for i in items() if i["Id"]>before and i.get("IsConnect")]
    res=[]
    for i in fresh:
        r=post("/api/file/ls",{"id":i["Id"],"path":"/"})
        res.append((i["Id"],i.get("HostName"),r.get("code")))
    errs=[]
    def hammer(cid):
        for k in range(5):
            r=post("/api/file/touch",{"id":cid,"path":"/tmp","target":"s2five_%d.txt"%k})
            if r.get("code")!=0: errs.append((cid,r.get("message")))
    ts=[threading.Thread(target=hammer,args=(i["Id"],)) for i in fresh]
    [t.start() for t in ts]; [t.join() for t in ts]
    print("JSON:"+json.dumps({"rows":res,"errs":errs[:10]}))
elif mode=="cleanup":
    ids=[i["Id"] for i in items() if i["Id"]>before]
    if ids: post("/api/client/dellist",{"id":ids},timeout=30)
    for lid in d["lids"]:
        post("/api/listener/stop",{"id":lid})
        post("/api/listener/del",{"id":lid})
    print("JSON:"+json.dumps({"cleaned":ids}))
'''


def main():
    vip = vs_ip()
    if not vip:
        raise SystemExit("找不到 vs 容器 IP")
    os.makedirs(SHARE, exist_ok=True)
    # 清理旧容器
    for i in range(N):
        sh(["docker", "rm", "-f", "s2mc%d" % i])
    prep_code = "import os\nos.environ['S2_VIP']=%r\nos.environ['S2_ARCH']=%r\nN=%d\n" % (vip, ARCH, N) + PREP
    p = vs_py(prep_code)
    tok, lids, before = p["tok"], p["lids"], p["before"]
    print("== 5 客户端并发: 监听器=%s before=%d vs_ip=%s" % (lids, before, vip))
    containers = []
    try:
        for i in range(N):
            name = "s2mc%d" % i
            r = sh(["docker", "run", "-d", "--rm", "--network", "bridge", "--hostname", name,
                    "--name", name, "--user", "0", "--entrypoint", "/clients/cli_%d.bin" % i,
                    "-v", SHARE + ":/clients:ro", IMAGE])
            if r.returncode != 0:
                print("docker run 失败:", r.stderr[-300:])
                break
            containers.append(name)
        check("启动 5 个不同 hostname 容器", len(containers) == N, containers)
        env = "N=%d\n" % N
        wait = vs_py(env + CHECK.replace('d=json.loads(sys.stdin.read())','d=json.loads(%r)'%json.dumps({"tok":tok,"lids":lids,"before":before})).replace('mode=os.environ.get("MODE","check")','mode="wait"'))
        ids = wait.get("ids") or []
        hosts = wait.get("hosts") or []
        check("5 个真客户端同时在线", len(ids) >= N, "ids=%s hosts=%s" % (ids, hosts))
        check("5 个 hostname 各不相同", len(hosts) >= N, hosts)
        code = CHECK.replace('d=json.loads(sys.stdin.read())','d=json.loads(%r)'%json.dumps({"tok":tok,"lids":lids,"before":before})).replace('mode=os.environ.get("MODE","check")','mode="verify"')
        ver = vs_py(env + code)
        rows = ver.get("rows") or []
        check("5 客户端逐个 file/ls 成功", len(rows) >= N and all(c == 0 for _, _, c in rows), rows)
        check("5 客户端并发多流 touch 无错", len(ver.get("errs") or []) == 0, ver.get("errs"))
    finally:
        for c in containers:
            sh(["docker", "rm", "-f", c])
        code = CHECK.replace('d=json.loads(sys.stdin.read())','d=json.loads(%r)'%json.dumps({"tok":tok,"lids":lids,"before":before})).replace('mode=os.environ.get("MODE","check")','mode="cleanup"')
        try:
            vs_py(code)
        except Exception as e:
            print("cleanup warn:", e)
    print("合计: PASS=%d FAIL=%d" % (ok, fail))
    return 0 if fail == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
