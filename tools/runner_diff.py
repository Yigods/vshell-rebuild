#!/usr/bin/env python3
"""runner_diff.py —— /api/runner/runplugin 的响应口径对拍（PLAN 1.6）。

第 131 轮实测（官方 8083 vs 重建 18084）：

  1. 服务端把客户端响应正文当成插件执行结果：
       · 以 `ERROR://` 开头 → `{"code":-1,"message":"<去掉前缀后的原文>"}`
       · 其它全部 → `{"code":0,"message":"ok","result":"<正文原样>"}`，
         空串、换行、多行加载器 stderr、甚至 `ERROR:`（单冒号）都算成功结果。
     （重建原来把 `ERROR:` 也判错、其它正文回 `the client connect error`，已修。）
  2. 真实客户端执行插件（linux_amd64 真客户端 + 真正 ELF 插件实测）：
       - procArg 按**单个空格**切分成 argv（连续空格保留空参数：`a  b` → `a||b`）；
       - 插件 stdout+stderr 合并原样作为 result；退出码非 0 不影响 code=0；
       - `.so`/`.dylib` 与可执行文件走同一套 memfd 写入/执行路径；
       - 扩展名白名单仍由服务端先判（exe/dll/net → support elf,so,dylib extension）。

本工具自动跑的部分（run_all 可直接执行）：
  A. fakeclient 回复矩阵（9 种正文）逐字节比较官方与重建的 /api/runner/runplugin 响应；
  B. 真实 linux_arm64 客户端 + 现场编译的真 .so 插件：官方 4.9.3 arm64 客户端的
     memfd_create 硬编码了 x86_64 的 syscall 号 319（arm64 上是另一个 syscall→EPERM），
     因此两边的真实响应都应归一化 pid 后逐字节一致：
     `{"code":-1,"message":"open /proc/<pid>/fd/18446744073709551615: no such file or directory"}`。
     （这是官方客户端自身的平台 bug，服务端只负责透传 ERROR:// 文案。）

linux_amd64 真客户端成功执行插件的实测结果见 README 第 131 轮记录。
"""
import http.client
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import time
import urllib.request as u

ORIG = "http://127.0.0.1:8083"
NEW = "http://127.0.0.1:18084"
USER, PASS = "admin", "qwe123qwe"
ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
ok = fail = 0


def check(name, cond, detail=""):
    global ok, fail
    if cond:
        ok += 1
        print("OK   %-52s %s" % (name, detail[:100]))
    else:
        fail += 1
        print("DIFF %-52s %s" % (name, detail[:300]))


def jpost(base, path, body, tok=None, timeout=60):
    req = u.Request(base + path, data=json.dumps(body or {}).encode(),
                    headers={"Content-Type": "application/json", "token": tok or ""})
    raw = u.urlopen(req, timeout=timeout).read()
    return json.loads(raw or b"{}")


def login(base):
    return jpost(base, "/api/login", {"username": USER, "password": PASS})["result"]["token"]


def free_port():
    s = socket.socket()
    s.bind(("0.0.0.0", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def upload(base, tok, name, data):
    bd = "----rd%d" % os.getpid()
    body = (("--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\n"
             "Content-Type: application/octet-stream\r\n\r\n" % (bd, name)).encode()
            + data + ("\r\n--%s--\r\n" % bd).encode())
    req = u.Request(base + "/api/runner/upload", data=body,
                    headers={"Content-Type": "multipart/form-data; boundary=" + bd, "token": tok})
    return u.urlopen(req, timeout=60).read()


def add_listener(base, tok, tag, port, vkey, salt):
    for _ in range(5):
        r = jpost(base, "/api/listener/add", {
            "Remark": tag, "ListenAddr": "0.0.0.0:%d" % port,
            "ConnectAddr": "127.0.0.1:%d" % port, "Mode": "tcp",
            "Vkey": vkey, "EncryptSalt": salt, "PingInterval": 30, "DisconnectTimeout": 60}, tok)
        if r.get("code") == 0:
            break
        time.sleep(0.2)
    items = (jpost(base, "/api/listener/list", {"page": 1, "pageSize": 500}, tok)
             .get("result") or {}).get("items") or []
    lids = [x["Id"] for x in items if x.get("Remark") == tag]
    if not lids:
        return 0
    lid = max(lids)
    jpost(base, "/api/listener/stop", {"id": lid}, tok)
    time.sleep(0.1)
    jpost(base, "/api/listener/start", {"id": lid}, tok)
    time.sleep(0.25)
    return lid


def find_client(base, tok, host):
    its = (jpost(base, "/api/client/list", {"page": 1, "pageSize": 500}, tok)
           .get("result") or {}).get("items") or []
    hit = [i for i in its if i.get("HostName") == host and i.get("IsConnect")]
    return max((i["Id"] for i in hit), default=0)


def kill_by_cmd(substr):
    """按 /proc/*/cmdline 杀进程（不误杀自己）。"""
    for pid in os.listdir("/proc"):
        if not pid.isdigit():
            continue
        try:
            cmd = open("/proc/%s/cmdline" % pid, "rb").read().replace(b"\0", b" ").decode("utf8", "replace")
        except OSError:
            continue
        if substr in cmd and int(pid) != os.getpid():
            try:
                os.kill(int(pid), 9)
            except OSError:
                pass


def fake_reply_matrix(run, tok, plugin_name):
    """A. fakeclient 回复矩阵。"""
    replies = [
        ("one", "1"),
        ("json", '{"code":0,"msg":"ok"}'),
        ("plain", "hello world"),
        ("err_slashes", "ERROR://boom"),
        ("err_empty", "ERROR://"),
        ("err_single_colon", "ERROR:boom"),
        ("loader_stderr", "Error relocating /proc/32/fd/17: unsupported relocation type 1026\n"),
        ("empty", ""),
        ("newline", "\n"),
    ]
    for idx, (label, rep) in enumerate(replies):
        res = {}
        cleanup = []
        for side, base in (("o", ORIG), ("n", NEW)):
            port = free_port()
            vkey = "rd%x%s" % (idx, side)
            host = "rd%x_%s" % (idx, side)
            lid = add_listener(base, tok[side], "rd_" + label, port, vkey, "rdsalt")
            if not lid:
                res[side] = {"code": -99, "message": "listener add failed"}
                continue
            fc = subprocess.Popen(
                [os.environ.get("FAKECLIENT", "/tmp/fakeclient"),
                 "-addr", "127.0.0.1:%d" % port, "-vkey", vkey, "-salt", "rdsalt",
                 "-host", host, "-reply", rep, "-chans", "1", "-keep", "20s",
                 "-ver", "hex:05000000|4.9.3"],
                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            cid = 0
            for _ in range(80):
                cid = find_client(base, tok[side], host)
                if cid:
                    break
                time.sleep(0.1)
            time.sleep(0.25)
            if cid:
                res[side] = jpost(base, "/api/runner/runplugin", {
                    "id": cid, "pluginName": plugin_name, "procArg": "a b"}, tok[side], timeout=30)
            else:
                res[side] = {"code": -98, "message": "client not online"}
            cleanup.append((side, base, lid, cid, fc))
        check("reply[%s] response" % label, res.get("o") == res.get("n"),
              "orig=%r new=%r" % (res.get("o"), res.get("n")))
        for side, base, lid, cid, fc in cleanup:
            fc.terminate()
            try:
                fc.wait(timeout=2)
            except Exception:
                fc.kill()
            jpost(base, "/api/listener/stop", {"id": lid}, tok[side])
            jpost(base, "/api/listener/del", {"id": lid}, tok[side])
            if cid:
                jpost(base, "/api/client/dellist", {"id": cid}, tok[side])


def build_arm_plugin():
    src = "/tmp/rdiff_plug_src"
    shutil.rmtree(src, ignore_errors=True)
    os.makedirs(src)
    open(os.path.join(src, "go.mod"), "w").write("module rdiffplug\n\ngo 1.26.0\n")
    open(os.path.join(src, "main.go"), "w").write(
        "package main\nimport \"fmt\"\nfunc main(){fmt.Println(\"rdiff plugin\")}\n")
    out = "/tmp/rdiff_plugin.so"
    go = os.environ.get("GO", "/usr/local/go/bin/go")
    subprocess.run([go, "build", "-buildmode=plugin", "-o", out, "."], cwd=src,
                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True)
    return out


def real_arm_client(run, tok, plugin_name):
    """B. 真实 linux_arm64 客户端 + 真 .so 插件（官方 4.9.3 arm64 客户端 memfd 平台 bug）。"""
    procs = []
    cids = {}
    for side, base in (("o", ORIG), ("n", NEW)):
        jpost(base, "/api/listener/start", {"id": 1}, tok[side])
        req = u.Request(base + "/api/download/stageless?id=1&arch=linux_arm64",
                        headers={"token": tok[side]})
        blob = u.urlopen(req, timeout=60).read()
        path = "/tmp/rdiff_cli_%s.bin" % side
        try:
            os.unlink(path)
        except OSError:
            pass
        open(path, "wb").write(blob)
        os.chmod(path, 0o755)
        procs.append(subprocess.Popen([path], stdout=subprocess.DEVNULL,
                                      stderr=subprocess.DEVNULL, stdin=subprocess.DEVNULL))
    try:
        t0 = time.time()
        while time.time() - t0 < 20 and len(cids) < 2:
            for side, base in (("o", ORIG), ("n", NEW)):
                if side in cids:
                    continue
                its = (jpost(base, "/api/client/list", {"page": 1, "pageSize": 500}, tok[side])
                       .get("result") or {}).get("items") or []
                on = [i for i in its if i.get("IsConnect") and i.get("OsName") == "linux_arm64"]
                if on:
                    cids[side] = max(i["Id"] for i in on)
            time.sleep(0.3)
        res = {}
        for side, base in (("o", ORIG), ("n", NEW)):
            cid = cids.get(side, 0)
            if not cid:
                res[side] = {"code": -98, "message": "real client offline"}
                continue
            time.sleep(0.3)
            res[side] = jpost(base, "/api/runner/runplugin", {
                "id": cid, "pluginName": plugin_name, "procArg": "hello arg"}, tok[side], timeout=30)
        norm = lambda r: re.sub(r"/proc/\d+/fd/-?\d+", "/proc/P/fd/F", json.dumps(r, ensure_ascii=False))
        check("real-arm64-plugin response", norm(res["o"]) == norm(res["n"]),
              "orig=%s new=%s" % (norm(res["o"]), norm(res["n"])))
        for side, base in (("o", ORIG), ("n", NEW)):
            msg = (res.get(side) or {}).get("message", "")
            check("real-arm64-client-%s memfd-bug-relay" % side,
                  (res.get(side) or {}).get("code") == -1 and "open /proc/" in msg and ": no such file or directory" in msg,
                  str(res.get(side))[:180])
    finally:
        for p in procs:
            p.kill()
            try:
                p.wait(timeout=2)
            except Exception:
                pass
        for side, base in (("o", ORIG), ("n", NEW)):
            if cids.get(side):
                jpost(base, "/api/client/dellist", {"id": cids[side]}, tok[side])
            jpost(base, "/api/listener/stop", {"id": 1}, tok[side])


def main():
    if not os.path.exists("/tmp/fakeclient"):
        subprocess.run(["/usr/local/go/bin/go", "build", "-o", "/tmp/fakeclient",
                        "./tools/fakeclient"], cwd=ROOT, check=True)
    tok = {side: login(base) for side, base in (("o", ORIG), ("n", NEW))}
    plugin_name = "rdiff_%d.txt" % os.getpid()
    blob = b"rdiff plugin fixture\n"
    for side, base in (("o", ORIG), ("n", NEW)):
        upload(base, tok[side], plugin_name, blob)
    try:
        fake_reply_matrix(None, tok, plugin_name)
        arm_so = build_arm_plugin()
        arm_name = "rdiff_%d.so" % os.getpid()
        data = open(arm_so, "rb").read()
        for side, base in (("o", ORIG), ("n", NEW)):
            upload(base, tok[side], arm_name, data)
        try:
            real_arm_client(None, tok, arm_name)
        finally:
            # 清理两边 plugins 里的测试文件
            for d in ("/w/dev/cmp/plugins", os.path.join(ROOT, "plugins")):
                for n in (plugin_name, arm_name):
                    try:
                        os.unlink(os.path.join(d, n))
                    except OSError:
                        pass
    finally:
        for side, base in (("o", ORIG), ("n", NEW)):
            try:
                os.unlink(os.path.join("/w/dev/cmp/plugins" if side == "o" else os.path.join(ROOT, "plugins"), plugin_name))
            except OSError:
                pass
    print("合计 %d 项: PASS=%d FAIL=%d" % (ok + fail, ok, fail))
    return 0 if fail == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
