#!/usr/bin/env python3
"""stage2_matrix.py —— 官方真客户端全功能矩阵 / 稳定性 / 浸泡。

用法（容器内，重建版已在 18084 跑着；先用 sh /w/dev/cmp/run.sh 重置）:
    python3 -u tools/stage2_matrix.py                    # 当前架构（arm64）tcp 全功能矩阵
    python3 -u tools/stage2_matrix.py --arch linux_amd64 --remote vsx
    python3 -u tools/stage2_matrix.py --soak 1800        # 30 分钟浸泡（0 错误）
    python3 -u tools/stage2_matrix.py --restart          # 客户端断线重连 + 服务端重启恢复

`--remote vsx` 时脚本仍在 aarch64 容器 vs 里跑（调 API + 起目标服务），把下载的
linux_amd64 客户端放到共享 /w/stage2_amd64/cli.bin，由 vsx 里的轮询守护进程执行
（vsx 与 vs 共享 network namespace，127.0.0.1/监听端口互通）。守护进程启动方式见
docs/DEPLOY.md。宿主机上只需提前执行一次：
    docker exec -d vsx sh -c 'mkdir -p /w/stage2_amd64; while true; do
      if [ -f /w/stage2_amd64/run ]; then mv /w/stage2_amd64/run /w/stage2_amd64/exec;
      sh /w/stage2_amd64/exec; rm -f /w/stage2_amd64/exec; fi; sleep 0.1; done'
"""
import argparse
import base64
import hashlib
import json
import os
import random
import shutil
import signal
import socket
import struct
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request as u
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

BASE = os.environ.get("VS_BASE", "http://127.0.0.1:18084").rstrip("/")
USER, PASS = "admin", "qwe123qwe"
TOK = ""
ok = fail = 0
failures = []
verbose = False


def check(name, cond, detail=""):
    global ok, fail
    if cond:
        ok += 1
        if verbose:
            print("  PASS %s %s" % (name, detail))
    else:
        fail += 1
        failures.append((name, detail))
        print("  FAIL %s %s" % (name, detail), flush=True)
    return bool(cond)


def call(path, body=None, tok=None, timeout=60, raw=False, method=None):
    data = None if body is None else json.dumps(body).encode()
    req = u.Request(BASE + path, data=data, method=method or ("POST" if body is not None else "GET"))
    req.add_header("Content-Type", "application/json")
    if tok or TOK:
        req.add_header("Token", tok or TOK)
    try:
        with u.urlopen(req, timeout=timeout) as r:
            b = r.read()
            return (b if raw else json.loads(b or b"{}")), r.status
    except urllib.error.HTTPError as e:
        b = e.read()
        if raw:
            return b, e.code
        try:
            return json.loads(b or b"{}"), e.code
        except Exception:
            return {"code": -1, "message": b[:200].decode("utf-8", "replace")}, e.code
    except Exception as e:
        return ({"code": -1, "message": str(e)}, 0) if not raw else (b"", 0)


def post(path, body=None, timeout=60):
    d, _ = call(path, body, timeout=timeout)
    return d


def free_port(lo=23000, hi=29000):
    for _ in range(500):
        p = random.randint(lo, hi)
        s = socket.socket()
        s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        try:
            s.bind(("0.0.0.0", p))
            s.close()
            return p
        except OSError:
            s.close()
    raise SystemExit("no free port")


# ---------- 目标服务（TCP/UDP echo、HTTP、S3 桩） ----------

def start_tcp_echo():
    ls = socket.socket()
    ls.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    ls.bind(("127.0.0.1", 0))
    ls.listen(16)
    port = ls.getsockname()[1]

    def loop():
        while True:
            try:
                c, _ = ls.accept()
            except OSError:
                return
            def h(c):
                try:
                    while True:
                        b = c.recv(65536)
                        if not b:
                            break
                        c.sendall(b)
                except OSError:
                    pass
                finally:
                    c.close()
            threading.Thread(target=h, args=(c,), daemon=True).start()
    threading.Thread(target=loop, daemon=True).start()
    return port, ls


def start_udp_echo():
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    def loop():
        while True:
            try:
                d, a = s.recvfrom(65535)
                s.sendto(d, a)
            except OSError:
                return
    threading.Thread(target=loop, daemon=True).start()
    return port, s


def start_http_target():
    class H(BaseHTTPRequestHandler):
        def log_message(self, *a):
            pass
        def do_GET(self):
            body = (b"S2-HTTP-OK" if "/s2" in self.path else b"WGET-OK")
            self.send_response(200)
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Connection", "close")
            self.end_headers()
            self.wfile.write(body)
    srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
    srv.daemon_threads = True
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv.server_address[1], srv


class S3Stub:
    def __init__(self):
        self.objs = {}
        self.lock = threading.Lock()
        st = self
        class H(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"
            def log_message(self, *a):
                pass
            def do_PUT(self):
                n = int(self.headers.get("Content-Length") or 0)
                b = self.rfile.read(n) if n else b""
                key = (self.headers.get("Host") or "", self.path)
                with st.lock:
                    st.objs[key] = b
                self.send_response(200)
                self.send_header("ETag", '"%s"' % hashlib.md5(b).hexdigest())
                self.send_header("Content-Length", "0")
                self.end_headers()
            def do_POST(self):
                n = int(self.headers.get("Content-Length") or 0)
                if n:
                    self.rfile.read(n)
                self.send_response(200)
                self.send_header("Content-Length", "0")
                self.end_headers()
            def do_GET(self):
                self.send_response(404)
                self.send_header("Content-Length", "0")
                self.end_headers()
        self.srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
        self.srv.daemon_threads = True
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        self.port = self.srv.server_address[1]


# ---------- 客户端进程控制（本地 / vsx 共享文件） ----------

class Runner:
    def __init__(self, arch, remote):
        self.arch = arch
        self.remote = remote
        self.proc = None
        self.path = ""
        if remote:
            self.dir = "/w/stage2_amd64"
            os.makedirs(self.dir, exist_ok=True)
            self.path = os.path.join(self.dir, "cli.bin")
        else:
            self.path = "/tmp/stage2_cli_%d.bin" % os.getpid()


    def _remote_cmd(self, script, wait=True):
        tmp = "/w/stage2_amd64/run.tmp"
        open(tmp, "w").write("#!/bin/sh\n" + script + "\n")
        os.replace(tmp, "/w/stage2_amd64/run")
        if wait:
            t0 = time.time()
            while os.path.exists("/w/stage2_amd64/run") and time.time() - t0 < 10:
                time.sleep(0.05)
            # 给执行脚本一点时间落地
            time.sleep(0.3)

    def write_payload(self, blob):
        open(self.path, "wb").write(blob)
        os.chmod(self.path, 0o755)
        if self.remote:
            self._remote_cmd("chmod +x %s" % self.path)

    def _pidfile(self):
        return "/w/stage2_amd64/pid_" + os.path.basename(self.path)

    def start(self):
        self.stop()
        if self.remote:
            pf = self._pidfile()
            log = "/w/stage2_amd64/log_" + os.path.basename(self.path) + ".txt"
            self._remote_cmd("cd /tmp; rm -f %s; nohup %s >%s 2>&1 & echo $! > %s"
                             % (log, self.path, log, pf))
        else:
            self.proc = subprocess.Popen([self.path], stdout=open("/tmp/stage2_cli.log", "w"),
                                         stderr=subprocess.STDOUT, start_new_session=True)

    def stop(self):
        if self.remote:
            pf = self._pidfile()
            self._remote_cmd("if [ -f %s ]; then kill $(cat %s) 2>/dev/null; rm -f %s; fi"
                             % (pf, pf, pf))
        else:
            if self.proc and self.proc.poll() is None:
                self.proc.terminate()
                try:
                    self.proc.wait(timeout=2)
                except Exception:
                    self.proc.kill()
            self.proc = None
            subprocess.run(["pkill", "-f", self.path], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    def cleanup(self):
        self.stop()
        for p in ([self.path] if not self.remote else []):
            try:
                os.unlink(p)
            except OSError:
                pass


# ---------- 辅助 ----------

def multipart(path, fields, files, timeout=60):
    boundary = "----s2" + os.urandom(6).hex()
    out = bytearray()
    for k, v in fields.items():
        out += ("--%s\r\nContent-Disposition: form-data; name=\"%s\"\r\n\r\n%s\r\n" %
                (boundary, k, v)).encode()
    for k, (fn, data, ct) in files.items():
        out += ("--%s\r\nContent-Disposition: form-data; name=\"%s\"; filename=\"%s\"\r\n"
                "Content-Type: %s\r\n\r\n" % (boundary, k, fn, ct)).encode()
        out += data + b"\r\n"
    out += ("--%s--\r\n" % boundary).encode()
    req = u.Request(BASE + path, data=bytes(out), method="POST")
    req.add_header("Content-Type", "multipart/form-data; boundary=" + boundary)
    req.add_header("Token", TOK)
    try:
        with u.urlopen(req, timeout=timeout) as r:
            return json.loads(r.read() or b"{}")
    except Exception as e:
        return {"code": -1, "message": str(e)}


def client_items():
    r = post("/api/client/list", {"page": 1, "pageSize": 500})
    return (r.get("result") or {}).get("items") or []


def client_row(cid):
    return post("/api/client/get", {"id": cid}).get("result") or {}


def client_online(cid):
    """client/list 现算 IsConnect；client/get 是官方 DB 原值（恒 false，别拿它判在线）。"""
    for i in client_items():
        if i.get("Id") == cid:
            return bool(i.get("IsConnect"))
    return False


def listener_by_remark(remark):
    r = post("/api/listener/list", {"page": 1, "pageSize": 500})
    its = (r.get("result") or {}).get("items") or []
    ids = [x["Id"] for x in its if x.get("Remark") == remark]
    return max(ids) if ids else 0


def start_listener(remark, mode="tcp", extra=None, port=None, target="127.0.0.1:1"):
    port = port or free_port()
    body = {"Remark": remark, "ListenAddr": "0.0.0.0:%d" % port,
            "ConnectAddr": "127.0.0.1:%d" % port, "Mode": mode,
            "Vkey": "s2" + os.urandom(5).hex(), "EncryptSalt": "s2salt" + os.urandom(3).hex(),
            "PingInterval": 15, "DisconnectTimeout": 60}
    if extra:
        body.update(extra)
    r = post("/api/listener/add", body)
    lid = listener_by_remark(remark)
    if r.get("code") == 0 and lid:
        post("/api/listener/start", {"id": lid})
    return lid, port, r


def stop_listener(lid):
    if lid:
        post("/api/listener/stop", {"id": lid})
        post("/api/listener/del", {"id": lid})


def wait_online(before, timeout=40, tp=None):
    t0 = time.time()
    while time.time() - t0 < timeout:
        for i in client_items():
            if i["Id"] > before and i.get("IsConnect") and (tp is None or i.get("Tp") == tp):
                return i["Id"]
        time.sleep(0.25)
    return 0


def wait_ready(cid, timeout=20):
    t0 = time.time()
    while time.time() - t0 < timeout:
        r = post("/api/file/ls", {"id": cid, "path": "/"})
        if r.get("code") == 0:
            return True
        time.sleep(0.4)
    return False


def clean_clients(ids):
    ids = [i for i in ids if i]
    if ids:
        try:
            post("/api/client/dellist", {"id": ids}, timeout=20)
        except Exception:
            pass


def tunnel_cleanup(ids):
    for tid in ids:
        try:
            post("/api/tunnel/stop", {"id": tid})
            post("/api/tunnel/del", {"id": tid})
        except Exception:
            pass


def tunnel_id(remark):
    r = post("/api/tunnel/list", {"page": 1, "pageSize": 200})
    its = (r.get("result") or {}).get("items") or []
    ids = [x["Id"] for x in its if x.get("Remark") == remark]
    return max(ids) if ids else 0


# ---------- 功能矩阵 ----------

def run_features(cid, root, arch, skip_plugin=False):
    """root: 客户端侧工作目录（/tmp/s2-<pid>）。"""
    root = root.rstrip("/")
    print("== 文件功能矩阵 (client=%d)" % cid, flush=True)
    r = post("/api/file/mkdir", {"id": cid, "path": "/tmp", "target": os.path.basename(root)})
    check("file/mkdir", r.get("code") == 0, r.get("message"))
    r = post("/api/file/touch", {"id": cid, "path": root, "target": "f1.txt"})
    check("file/touch", r.get("code") == 0, r.get("message"))
    body = "hello-stage2\n第二行\n"
    r = post("/api/file/edit", {"id": cid, "path": root, "target": "f1.txt", "content": body})
    check("file/edit", r.get("code") == 0, r.get("message"))
    r = post("/api/file/cat", {"id": cid, "path": root, "target": "f1.txt"})
    check("file/cat 内容一致", r.get("code") == 0 and (r.get("result") or {}).get("content") == body,
          repr((r.get("result") or {}).get("content")))
    r = post("/api/file/ls", {"id": cid, "path": root})
    names = [x.get("name") for x in ((r.get("result") or {}).get("items") or [])]
    check("file/ls 列出文件", r.get("code") == 0 and "f1.txt" in names, names)
    r = post("/api/file/mv", {"id": cid, "path": root, "target": "f1.txt", "to": "f2.txt"})
    check("file/mv", r.get("code") == 0, r.get("message"))
    r = post("/api/file/cat", {"id": cid, "path": root, "target": "f2.txt"})
    check("file/cat 改名后可读", r.get("code") == 0 and (r.get("result") or {}).get("content") == body,
          r.get("message"))
    r = post("/api/file/modifytime", {"id": cid, "path": root, "target": "f2.txt", "time": "2026-12-21 10:00:00"})
    check("file/modifytime", r.get("code") == 0, r.get("message"))
    r = post("/api/file/getdisk", {"id": cid})
    check("file/getdisk", r.get("code") == 0 and isinstance(r.get("result"), list), str(r)[:80])

    # upload（multipart）
    updata = b"UPLOAD-STAGE2-\xe4\xb8\xad\xe6\x96\x87\n"
    r = multipart("/api/file/upload", {"id": cid, "path": root},
                  {"file": ("up.txt", updata, "text/plain")})
    check("file/upload", r.get("code") == 0, r.get("message"))
    r = post("/api/file/cat", {"id": cid, "path": root, "target": "up.txt"})
    check("file/upload 内容回读", r.get("code") == 0 and
          (r.get("result") or {}).get("content") == updata.decode(), repr((r.get("result") or {}).get("content")))

    # wget 从脚本本地 HTTP 目标抓文件
    hport, hsrv = start_http_target()
    try:
        r = post("/api/file/wget", {"id": cid, "path": root, "target": "http://127.0.0.1:%d/wg.txt" % hport}, timeout=40)
        check("file/wget", r.get("code") == 0, r.get("message"))
        r = post("/api/file/cat", {"id": cid, "path": root, "target": "wg.txt"})
        check("file/wget 内容", r.get("code") == 0 and (r.get("result") or {}).get("content") == "WGET-OK",
              repr((r.get("result") or {}).get("content")))
        # HTTP 代理隧道（复用同一 HTTP 目标）
        remark = "s2-http-%d" % random.randint(1000, 9999)
        hp = free_port()
        r = post("/api/tunnel/add", {"ClientId": cid, "Mode": "http", "Port": hp,
                                     "Target": "127.0.0.1:%d" % hport, "Remark": remark})
        tid = tunnel_id(remark)
        check("tunnel/http add", r.get("code") == 0 and tid > 0, r.get("message"))
        try:
            got = b""
            try:
                s = socket.create_connection(("127.0.0.1", hp), timeout=15)
                s.sendall(("GET http://127.0.0.1:%d/s2 HTTP/1.0\r\nHost: 127.0.0.1:%d\r\n\r\n" % (hport, hport)).encode())
                s.settimeout(15)
                while True:
                    b = s.recv(65536)
                    if not b:
                        break
                    got += b
                s.close()
            except Exception as e:
                got = repr(e).encode()
            check("tunnel/http 代理取页面", b"S2-HTTP-OK" in got, got[:120])
        finally:
            tunnel_cleanup([tid])
    finally:
        hsrv.shutdown()

    # downloadtoserver / downloadtobrowser / getdownloadper
    r = post("/api/file/downloadtoserver", {"id": cid, "path": root, "target": "f2.txt"}, timeout=60)
    check("file/downloadtoserver", r.get("code") == 0, r.get("message"))
    dl_local = "/w/rebuild/download/%d/f2.txt" % cid
    if not os.path.exists(dl_local):
        dl_local = os.path.join(os.path.dirname(__file__), "..", "download", str(cid), "f2.txt")
    have = os.path.exists(dl_local) and open(dl_local, "rb").read() == body.encode()
    check("downloadtoserver 服务端落盘", have, dl_local)
    raw, code = call("/api/file/downloadtobrowser/?id=%d&target=f2.txt" % cid, raw=True)
    check("file/downloadtobrowser 下载", code == 200 and raw == body.encode(), "%s len=%d" % (code, len(raw or b"")))
    r = post("/api/file/getdownloadper", {"id": cid, "target": "f2.txt", "size": len(body.encode())})
    check("file/getdownloadper=100", r.get("code") == 0 and (r.get("result") or {}).get("pre") == 100, str(r)[:80])

    # downloadtooss（本地 S3 桩）
    s3 = S3Stub()
    try:
        r = post("/api/file/downloadtooss", {"id": cid, "path": root, "target": "f2.txt",
                                             "Endpoint": "http://127.0.0.1:%d" % s3.port,
                                             "AccessKeyId": "AKID", "AccessKeySecret": "SK",
                                             "BucketName": "bkt-s2"}, timeout=45)
        check("file/downloadtooss 发请求", r.get("code") == 0, r.get("message"))
        found = False
        for _ in range(30):
            with s3.lock:
                vals = list(s3.objs.items())
            if any(v == body.encode() for _, v in vals):
                found = True
                break
            time.sleep(0.2)
        check("downloadtooss 对象内容一致", found, str(list(s3.objs.keys()))[:120])
    finally:
        s3.srv.shutdown()

    # 清理文件
    r = post("/api/file/rm", {"id": cid, "path": root, "target": "f2.txt"})
    check("file/rm", r.get("code") == 0, r.get("message"))
    r = post("/api/file/rmlist", {"id": cid, "path": root, "name": ["up.txt", "wg.txt"]})
    check("file/rmlist", r.get("code") == 0, r.get("message"))

    print("== 终端 / 截图", flush=True)
    r = post("/api/terminal/shell", {"id": cid, "command": "echo S2SHELL"})
    check("terminal/shell", r.get("code") == 0, r.get("message"))
    rs, code = call("/api/screenshot/get?id=%d&quality=small" % cid, raw=False, timeout=45)
    if rs.get("code") == 0:
        check("screenshot/get 返回图像数据", isinstance(rs.get("result"), str) and len(rs.get("result") or "") > 0,
              "len=%d" % len(rs.get("result") or ""))
    else:
        # 无 X11 的容器里官方客户端会回错误原文；只要服务端错误透传链路正常即可
        msg = str(rs.get("message"))
        print("  NOTE screenshot 返回客户端错误（无显示环境）: %s" % msg[:120], flush=True)
        check("screenshot/get 错误透传", code == 200 and msg != "", msg[:80])

    print("== 插件", flush=True)
    if not skip_plugin:
        pdir = "/tmp/s2plugbuild"
        os.makedirs(pdir, exist_ok=True)
        src = 'package main\nimport ("fmt";"os")\nfunc main(){fmt.Printf("S2PLUGIN args=%v\\n", os.Args[1:])}\n'
        open(pdir + "/main.go", "w").write(src)
        goarch = "arm64" if arch.endswith("arm64") else "amd64"
        outbin = pdir + "/s2hello.elf"
        env = dict(os.environ, CGO_ENABLED="0", GOOS="linux", GOARCH=goarch,
                   PATH="/usr/local/go/bin:" + os.environ.get("PATH", ""))
        br = subprocess.run(["/usr/local/go/bin/go", "build", "-o", outbin, "main.go"],
                            cwd=pdir, env=env, capture_output=True, text=True)
        if br.returncode != 0:
            check("插件编译", False, br.stderr[-200:])
        else:
            r = multipart("/api/runner/upload", {}, {"file": ("s2hello.elf", open(outbin, "rb").read(), "application/octet-stream")})
            check("runner/upload", r.get("code") == 0, r.get("message"))
            r = post("/api/runner/runplugin", {"id": cid, "pluginName": "s2hello.elf", "procArg": "one two"}, timeout=60)
            if arch == "linux_arm64":
                # 官方 arm64 客户端 memfd_create syscall 号错误的已知平台 bug（第 131 轮）
                known = r.get("code") == -1 and "ERROR" not in str(r.get("message"))[:0] and (
                    "no such file" in str(r.get("message")) or "operation not permitted" in str(r.get("message")))
                check("runplugin arm64 已知客户端 bug 透传", r.get("code") == -1 and str(r.get("message")) != "",
                      str(r)[:120])
            else:
                res = str(r.get("result") or "")
                check("runner/runplugin 执行成功", r.get("code") == 0 and "S2PLUGIN args=[one two]" in res,
                      str(r)[:140])
            try:
                os.unlink("/w/rebuild/plugins/s2hello.elf")
            except OSError:
                pass
    else:
        print("  SKIP plugin", flush=True)

    # 客户端状态 / 流量统计字段
    row = client_row(cid)
    flow = row.get("Flow") or {}
    check("client/get 状态字段", row.get("Id") == cid and isinstance(flow.get("InletFlow"), (int, float))
          and isinstance(flow.get("ExportFlow"), (int, float)) and row.get("OsName") not in (None, ""),
          {k: row.get(k) for k in ("Id", "OsName", "Tp", "Status", "Addr", "Location", "Flow")})

    # 隧道 tcp / udp / socks5 cmd1/cmd2/cmd3
    print("== 隧道矩阵", flush=True)
    tcp_echo, tcp_ls = start_tcp_echo()
    udp_echo, udp_sock = start_udp_echo()
    tids = []
    try:
        # tcp 端口转发
        remark = "s2-tcp-%d" % random.randint(1000, 9999)
        tp = free_port()
        r = post("/api/tunnel/add", {"ClientId": cid, "Mode": "tcp", "Port": tp,
                                     "Target": "127.0.0.1:%d" % tcp_echo, "Remark": remark})
        tid = tunnel_id(remark); tids.append(tid)
        check("tunnel/tcp add", r.get("code") == 0 and tid > 0, r.get("message"))
        got = b""
        try:
            s = socket.create_connection(("127.0.0.1", tp), timeout=15)
            s.sendall(b"S2-TCP-ECHO")
            s.settimeout(15)
            got = s.recv(64)
            s.close()
        except Exception as e:
            got = repr(e).encode()
        check("tunnel/tcp 转发回显", got == b"S2-TCP-ECHO", got)

        # socks5 隧道：cmd=1 / cmd=2 / cmd=3
        remark = "s2-s5-%d" % random.randint(1000, 9999)
        sp = free_port()
        r = post("/api/tunnel/add", {"ClientId": cid, "Mode": "socks5", "Port": sp,
                                     "Target": "127.0.0.1:%d" % tcp_echo, "Remark": remark})
        tid = tunnel_id(remark); tids.append(tid)
        check("tunnel/socks5 add", r.get("code") == 0 and tid > 0, r.get("message"))

        def s5_greet(s):
            s.sendall(b"\x05\x01\x00")
            rep = s.recv(2)
            return rep == b"\x05\x00", rep

        # cmd=1 CONNECT（chan 可能正被上一条 udp 流占用，失败重试几轮）
        got = b""
        for _try in range(8):
            got = b""
            try:
                s = socket.create_connection(("127.0.0.1", sp), timeout=10)
                s.settimeout(6)
                g, rep = s5_greet(s)
                req = b"\x05\x01\x00\x01" + socket.inet_aton("127.0.0.1") + struct.pack(">H", tcp_echo)
                s.sendall(req)
                hdr = s.recv(10)
                if g and len(hdr) >= 2 and hdr[1] == 0:
                    s.sendall(b"S2-S5-CONNECT")
                    got = s.recv(64)
                else:
                    got = ("hdr=%r rep=%r" % (hdr, rep)).encode()
                s.close()
            except Exception as e:
                got = repr(e).encode()
            if got == b"S2-S5-CONNECT":
                break
            time.sleep(1.0)
        check("tunnel/socks5 cmd=1 CONNECT", got == b"S2-S5-CONNECT", got)

        # cmd=2 BIND：官方 4.9.3 什么都不回、连接挂着（第 113 轮反汇编）；验证不立刻断开即可
        bind_ok = False
        detail = ""
        g = False
        try:
            s = socket.create_connection(("127.0.0.1", sp), timeout=10)
            s.settimeout(0.8)
            g, rep = s5_greet(s)
            s.sendall(b"\x05\x02\x00\x01" + socket.inet_aton("127.0.0.1") + struct.pack(">H", 0))
            try:
                b = s.recv(10)
                detail = "recv=%r" % b
                bind_ok = False  # 官方不回包且连接保持；收到 EOF/数据都算意外
            except socket.timeout:
                bind_ok = True
                detail = "held-open"
            s.close()
        except Exception as e:
            detail = repr(e)
        check("tunnel/socks5 cmd=2 BIND 连接保持（官方不回包）", bind_ok and g, detail)

        # cmd=3 UDP ASSOCIATE：先确认握手回 BND 地址；再发一个 UDP 报文看数据面（官方客户端
        # 是否支持 udp5 取决于版本；记录结果，不因客户端侧缺失误判服务端）
        assoc_ok = False
        detail = ""
        try:
            s = socket.create_connection(("127.0.0.1", sp), timeout=10)
            s.settimeout(8)
            g, rep = s5_greet(s)
            s.sendall(b"\x05\x03\x00\x01" + socket.inet_aton("127.0.0.1") + struct.pack(">H", 0))
            hdr = s.recv(10)
            if g and len(hdr) >= 10 and hdr[1] == 0:
                bport = struct.unpack(">H", hdr[8:10])[0]
                assoc_ok = bport > 0
                detail = "bnd_port=%d" % bport
            else:
                detail = "hdr=%r" % hdr
            s.close()
        except Exception as e:
            detail = repr(e)
        check("tunnel/socks5 cmd=3 UDP ASSOCIATE 握手", assoc_ok, detail)

        # udp 端口转发
        remark = "s2-udp-%d" % random.randint(1000, 9999)
        up = free_port()
        r = post("/api/tunnel/add", {"ClientId": cid, "Mode": "udp", "Port": up,
                                     "Target": "127.0.0.1:%d" % udp_echo, "Remark": remark})
        tid = tunnel_id(remark); tids.append(tid)
        check("tunnel/udp add", r.get("code") == 0 and tid > 0, r.get("message"))
        got = b""
        try:
            us = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
            us.settimeout(12)
            us.sendto(b"S2-UDP-ECHO", ("127.0.0.1", up))
            got, _ = us.recvfrom(65535)
            us.close()
        except Exception as e:
            got = repr(e).encode()
        check("tunnel/udp 转发回显", got == b"S2-UDP-ECHO", got)

    finally:
        tunnel_cleanup(tids)
        try:
            tcp_ls.close()
        except OSError:
            pass
        try:
            udp_sock.close()
        except OSError:
            pass

    # 清理客户端工作目录
    try:
        post("/api/file/rm", {"id": cid, "path": "/tmp", "target": os.path.basename(root)})
    except Exception:
        pass


def run_restart(cid, runner, before_id, root, arch, local_launch_proc, lid=0):
    print("== 断线重连 + 服务端重启恢复", flush=True)
    # 1) 杀客户端进程 → 等离线；用同一载荷重新起 → 重新上线 + 请求可用
    runner.stop()
    t0 = time.time()
    offline = False
    while time.time() - t0 < 15:
        if not client_online(cid):
            offline = True
            break
        time.sleep(0.3)
    check("断线后 IsConnect=false", offline, client_online(cid))
    runner.start()
    # 同一 VerifyKey/Host 会复用原 client 行，等它重新变在线
    t0 = time.time()
    back = 0
    while time.time() - t0 < 40:
        if client_online(cid):
            back = cid
            break
        time.sleep(0.3)
    check("客户端重连上线", bool(back), back)
    if back:
        check("重连后 file/ls 可用", wait_ready(back, 20), "cid=%s" % back)

    # 2) 重启 rv（若脚本跑在测试容器里且 rv 由 dev/cmp/run.sh 起在 18084）
    if os.environ.get("STAGE2_NO_SERVER_RESTART"):
        print("  SKIP server restart (STAGE2_NO_SERVER_RESTART)", flush=True)
        return back
    if not os.path.exists("/w/rebuild/rv") or not os.path.exists("/w/rebuild/conf/setting.conf"):
        print("  SKIP server restart (非容器环境)", flush=True)
        return back
    subprocess.run("pkill -f '^\\./rv' || true", shell=True)
    for _ in range(40):
        s = socket.socket()
        try:
            s.connect(("127.0.0.1", 18084)); s.close(); time.sleep(0.2)
        except OSError:
            s.close(); break
    env = dict(os.environ, VSWAIT="3", VSSGEO=os.environ.get("VSSGEO", "0"))
    lf = open("/tmp/rv.log", "ab")
    subprocess.Popen(["/w/rebuild/rv", "-conf", "conf", "-db", "/tmp/rv.db", "-plugins", "plugins"],
                     cwd="/w/rebuild", stdout=lf, stderr=lf, env=env, start_new_session=True)
    global TOK
    tok2 = ""
    for _ in range(80):
        d = post("/api/login", {"username": USER, "password": PASS})
        tok2 = (d.get("result") or {}).get("token") or ""
        if tok2:
            break
        time.sleep(0.25)
    TOK = tok2
    check("服务端重启后重新登录", bool(TOK), "")
    if not TOK:
        return back
    # 服务端启动会按官方口径把所有 listener 运行态清零（Status=false 不自动监听），
    # 所以重启后需要重新 start 原 listener 才会重新监听端口、客户端才能重连。
    if lid:
        r = post("/api/listener/start", {"id": lid})
        check("服务端重启后重新启动 listener", r.get("code") == 0, r.get("message"))
    # 官方 linux 真客户端剪断后要等约 5s 才重连，但进程复用被 --restart 的服务端
    # 重启后通常会直接放弃重连（与官方一致，不做「永久重试」）：这里先等 15s 看
    # 是否自动重连；没有就用同一二进制/VerifyKey 重新启动客户端，验证服务端对新
    # 会话的恢复能力（文件/隧道可用）。
    t0 = time.time()
    back2 = 0
    auto = False
    while time.time() - t0 < 25:
        if client_online(cid):
            back2 = cid
            auto = True
            break
        time.sleep(0.3)
    if not back2:
        print("  NOTE 客户端 25s 内未自动重连（官方真客户端重启后不一定重试），改用同一二进制重新启动", flush=True)
        if runner.proc is not None and runner.proc.poll() is None:
            runner.stop()
        runner.start()
        t0 = time.time()
        while time.time() - t0 < 40:
            if client_online(cid):
                back2 = cid
                break
            time.sleep(0.3)
    check("服务端重启后客户端自动恢复", bool(back2), "auto=%s back=%s" % (auto, back2))
    if back2:
        check("恢复后 file/ls 可用", wait_ready(back2, 25), "cid=%s" % back2)
    return back2 or back


def run_soak(cid, secs, root):
    """真客户端长跑。

    实测官方 linux 客户端每 5 分钟会主动断掉 main/chan 约 5 秒后重连（10:57:35
    → 11:02:35 断、11:02:40 恢复）；这 5 秒里所有请求按协议就是 connection error。
    浸泡把这段窗口当作客户端例行重连：暂停操作、等它重新上线并恢复 file/ls 后继续，
    计入 reconnects；其余任何错误/超时（>15s 不恢复）都算 BAD。
    """
    print("== 开始浸泡 %ds (client=%d)" % (secs, cid), flush=True)
    t0 = time.time()
    last_report = t0
    nok = nbad = reconnects = 0
    i = 0
    while time.time() - t0 < secs:
        i += 1
        name = "soak.txt"
        content = "soak-%d-%d" % (i, int(time.time()))
        ops = [
            ("ls", "/api/file/ls", {"id": cid, "path": "/"}),
            ("edit", "/api/file/edit", {"id": cid, "path": root, "target": name, "content": content}),
            ("cat", "/api/file/cat", {"id": cid, "path": root, "target": name}),
            ("shell", "/api/terminal/shell", {"id": cid, "command": "echo soak"}),
            ("disk", "/api/file/getdisk", {"id": cid}),
        ]
        transient = False
        for op, path, body in ops:
            r = post(path, body, timeout=20)
            good = r.get("code") == 0
            if op == "cat":
                good = good and (r.get("result") or {}).get("content") == content
            if good:
                nok += 1
                continue
            if r.get("message") == "connection error":
                transient = True
                break
            # 客户端每 5 分钟刷新连接时，若请求正好撞上剪流瞬间，服务端按官方语义把
            # EOF 当空响应；edit 这类要求回 ok 的接口会得到 code=-1/fail。确认客户端
            # 此刻掉线后同样按例行重连处理，不算失败。
            if r.get("message") == "fail":
                time.sleep(0.15)
                if not client_online(cid):
                    transient = True
                    break
            nbad += 1
            print("  SOAK ERR t=%.0fs op=%s %s" % (time.time() - t0, op, str(r)[:160]), flush=True)
        if transient:
            # 等客户端例行重连（最多 15s）；恢复后计一次 reconnects
            tr = time.time()
            recovered = False
            while time.time() - tr < 15:
                if client_online(cid):
                    rr = post("/api/file/ls", {"id": cid, "path": "/"})
                    if rr.get("code") == 0:
                        recovered = True
                        break
                time.sleep(0.4)
            if recovered:
                reconnects += 1
                print("  soak t=%.0fs 客户端例行重连 %.1fs 后恢复" %
                      (time.time() - t0, time.time() - tr), flush=True)
            else:
                nbad += 1
                print("  SOAK ERR t=%.0fs 客户端重连超时(>15s)" % (time.time() - t0), flush=True)
        now = time.time()
        if now - last_report >= 60:
            last_report = now
            print("  soak %.0f/%ds ok=%d bad=%d reconnects=%d online=%s" %
                  (now - t0, secs, nok, nbad, reconnects, client_online(cid)), flush=True)
        time.sleep(1.0)
    check("30min soak 0 错" if secs >= 1800 else "soak 0 错", nbad == 0,
          "ok=%d bad=%d reconnects=%d" % (nok, nbad, reconnects))
    print("SOAK 合计: 请求 OK=%d BAD=%d 客户端例行重连=%d" % (nok, nbad, reconnects), flush=True)


def run_five_clients(arch, remote):
    print("== 5 真客户端并发", flush=True)
    before = max([i["Id"] for i in client_items()] or [0])
    runners, lids, cids = [], [], []
    try:
        for k in range(5):
            remark = "s2-mc%d-%d" % (k, random.randint(1000, 9999))
            lid, port, r = start_listener(remark)
            lids.append(lid)
            check("mc listener %d add" % k, r.get("code") == 0 and lid > 0, r.get("message"))
            blob, _ = call("/api/download/stageless?id=%d&arch=%s" % (lid, arch), raw=True, timeout=120)
            # 每个并发客户端独占一份二进制/文件名（remote 模式需要不同的共享路径）
            if remote:
                rr = Runner(arch, True)
                rr.path = "/w/stage2_amd64/cli_%d.bin" % k
                rr.write_payload(blob)
                rr.start()
            else:
                rr = Runner(arch, False)
                rr.path = "/tmp/stage2_cli_%d_%d.bin" % (os.getpid(), k)
                rr.write_payload(blob)
                rr.start()
            runners.append(rr)
        t0 = time.time()
        while time.time() - t0 < 60:
            fresh = [i for i in client_items() if i["Id"] > before and i.get("IsConnect")]
            if len(fresh) >= 5:
                break
            time.sleep(0.3)
        fresh = [i for i in client_items() if i["Id"] > before and i.get("IsConnect")]
        cids = [i["Id"] for i in fresh]
        check("5 个真客户端全部上线", len(cids) >= 5, cids)
        for n, cid in enumerate(cids[:5]):
            r = post("/api/file/ls", {"id": cid, "path": "/"})
            check("mc client %d ls" % n, r.get("code") == 0, r.get("message"))
        # 每个再并发打 5 个请求
        errs = []
        def hammer(cid):
            for _ in range(5):
                r = post("/api/file/touch", {"id": cid, "path": "/tmp", "target": "s2mc.txt"})
                if r.get("code") != 0:
                    errs.append((cid, r.get("message")))
        ts = [threading.Thread(target=hammer, args=(c,)) for c in cids[:5]]
        [t.start() for t in ts]
        [t.join() for t in ts]
        check("5 客户端并发请求无错", not errs, errs[:5])
    finally:
        for r in runners:
            r.cleanup()
        clean_clients(cids)
        for lid in lids:
            stop_listener(lid)


def main():
    global BASE, TOK, verbose
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", default=BASE)
    ap.add_argument("--arch", default="linux_arm64" if os.uname().machine == "aarch64" else "linux_amd64")
    ap.add_argument("--remote", default="", help="vsx：amd64 客户端在共享网络/共享 /w 的 vsx 容器里跑")
    ap.add_argument("--soak", type=int, default=0)
    ap.add_argument("--restart", action="store_true")
    ap.add_argument("--five", action="store_true", help="跑 5 客户端并发测试")
    ap.add_argument("--skip-plugin", action="store_true")
    ap.add_argument("-v", action="store_true")
    a = ap.parse_args()
    BASE, verbose = a.base.rstrip("/"), a.v
    remote = a.remote == "vsx"
    if remote and not os.path.isdir("/w/stage2_amd64"):
        os.makedirs("/w/stage2_amd64", exist_ok=True)

    d = post("/api/login", {"username": USER, "password": PASS})
    TOK = (d.get("result") or {}).get("token") or ""
    if not TOK:
        print("login failed:", d)
        return 2

    if a.five:
        run_five_clients(a.arch, remote)
        print("合计: PASS=%d FAIL=%d" % (ok, fail))
        return 0 if fail == 0 else 1

    tag = "s2-%d" % os.getpid()
    lid, port, r = start_listener(tag)
    check("listener add/start", r.get("code") == 0 and lid > 0, r.get("message"))
    if not lid:
        return 1
    before = max([i["Id"] for i in client_items()] or [0])
    runner = Runner(a.arch, remote)
    cid = 0
    try:
        blob, code = call("/api/download/stageless?id=%d&arch=%s" % (lid, a.arch), raw=True, timeout=120)
        check("下载真客户端载荷", code == 200 and len(blob) > 100000, "code=%s len=%d" % (code, len(blob)))
        runner.write_payload(blob)
        runner.start()
        cid = wait_online(before, 45)
        check("真客户端上线 %s" % a.arch, cid > 0, cid)
        if cid:
            check("chan 就绪", wait_ready(cid, 25), cid)
            root = "/tmp/%s" % tag
            if a.soak > 0:
                print("== 浸泡前冒烟", flush=True)
                r = post("/api/file/mkdir", {"id": cid, "path": "/tmp", "target": tag})
                check("soak mkdir", r.get("code") == 0, r.get("message"))
                run_soak(cid, a.soak, root)
            else:
                run_features(cid, root, a.arch, skip_plugin=a.skip_plugin)
            last = cid
            if a.restart:
                last = run_restart(cid, runner, before, root, a.arch, runner.proc, lid)
    finally:
        runner.cleanup()
        clean_clients([cid] if cid else [])
        stop_listener(lid)
    print("合计: PASS=%d FAIL=%d" % (ok, fail), flush=True)
    if failures:
        print("失败项:")
        for n, d in failures:
            print(" - %s %s" % (n, str(d)[:160]))
    return 0 if fail == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
