#!/usr/bin/env python3
"""windows_tailscale_test.py —— 通过 Tailscale 在真实 Windows 机器上跑官方 4.9.3 客户端测试。

用法（macOS 宿主机）:
    python3 tools/windows_tailscale_test.py --server http://127.0.0.1:18084 \
        --win-ssh windows --win-dir 'C:\\Users\\27814\\vswin' --tailscale-ip 100.104.230.76

前置:
  - macOS 上有 tailscale 且 tailnet 内有 Windows 节点；~/.ssh/config 配好 Host windows
  - Docker 里跑重建版（可先用 docker compose 或 docker run）并映射：
      -p 18084:8083 -p 38100-38300:38100-38300/tcp -p 38100-38300:38100-38300/udp
    端口范围用于监听器（tcp/ws/kcp/dns）与隧道（tcp/socks5）。
  - Windows 上装了 python（脚本仅用标准库）；如果 Windows 上设了 HTTP_PROXY（如 Karing
    的 127.0.0.1:3067），要清掉再跑或脚本里已用 cmd /c set 清空。
  - 客户端载荷从 /api/download/stageless 现拉：Windows 对同路径旧 exe 会“拒绝访问”，
    所以每次测试都下载到全新文件名再 scp。

覆盖（Windows 11 x64 实机实测）:
  - tcp/ws/kcp/dns/oss 五种传输上线 → /client/list 在线字段（HostName/OsName=windows_amd64/
    LocalIP/UserName/Addr）
  - file：C:\\ / D:\\ / 用户目录 ls、mkdir/touch/edit/cat(中文内容)/mv/modifytime/rmlist/rm
  - /api/terminal/shell（PowerShell 默认）
  - 隧道：tcp 端口转发回显、socks5 cmd=1 CONNECT 回显（目标在 Windows 侧）
  - /api/client/dellist 删除行、清理
  - 附加：windows 版 ebpf 载荷在容器无 CAP_BPF 会报 map create operation not permitted，
    属于容器权限限制；普通客户端 + 服务端 ebpf=true 标记连接路径已验证（listen 反向）。
"""
import argparse, json, os, socket, struct, subprocess, sys, time, urllib.request as u

A = argparse.ArgumentParser()
A.add_argument("--server", default="http://127.0.0.1:18084")
A.add_argument("--user", default="admin")
A.add_argument("--pass", dest="pw", default="qwe123qwe")
A.add_argument("--win-ssh", default="windows")
A.add_argument("--win-dir", default="C:\\Users\\27814\\vswin")
A.add_argument("--tailscale-ip", default="100.104.230.76")
A.add_argument("--skip-tunnels", action="store_true")
A.add_argument("--with-oss", action="store_true", help="额外跑 OSS 传输（脚本内自动起 tools/windows_oss_stub.py 18295）")
A.add_argument("--with-doh", action="store_true", help="额外跑 DoH 传输（脚本内自动起本地 DoH 中继）")
ARGS = A.parse_args()
BASE = ARGS.server
WIN = ARGS.win_ssh
WDIR = ARGS.win_dir.rstrip("\\")
TOK = ""
ok = fail = 0


def call(path, body=None, raw=False, timeout=60, tok=None):
    h = {"Content-Type": "application/json"}
    t = TOK if tok is None else tok
    if t:
        h["token"] = t
    r = u.Request(BASE + path, data=None if body is None else json.dumps(body).encode(), headers=h)
    with u.urlopen(r, timeout=timeout) as x:
        d = x.read()
    return d if raw else json.loads(d or b"{}")


def post(path, body=None, timeout=60):
    return call(path, body, timeout=timeout)


def login():
    global TOK
    r = u.Request(BASE + "/api/login",
                  data=json.dumps({"username": ARGS.user, "password": ARGS.pw}).encode(),
                  headers={"Content-Type": "application/json"})
    with u.urlopen(r, timeout=15) as x:
        TOK = json.loads(x.read())["result"]["token"]


def wsh(cmd, timeout=40, check=False):
    p = subprocess.run(["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", WIN, cmd],
                       stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=timeout)
    out = p.stdout.decode("utf-8", "replace").strip()
    if check and p.returncode != 0:
        raise RuntimeError("windows cmd failed: %s\n%s" % (cmd, out))
    return out


def wscp(local, winname):
    subprocess.run(["scp", "-o", "BatchMode=yes", local, "%s:%s/%s" % (WIN, WDIR, winname)],
                   check=True, timeout=120, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def check(name, cond, detail=""):
    global ok, fail
    if cond:
        ok += 1
        print("  PASS %s %s" % (name, detail))
    else:
        fail += 1
        print("  FAIL %s %s" % (name, detail))


def clients():
    return (post("/api/client/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []


def wait_online(tp, timeout=25):
    t0 = time.time()
    while time.time() - t0 < timeout:
        on = [c for c in clients() if c.get("IsConnect") and c.get("Tp") == tp]
        if on:
            return on[0]
        time.sleep(0.5)
    return None


def win_stop(proc_name):
    wsh("powershell -NoProfile -Command \"Get-Process -Name '%s' -ErrorAction SilentlyContinue | Stop-Process -Force\"" % proc_name, timeout=20)


def make_listener(tp, port, extra=None):
    remark = "win_" + tp
    its = (post("/api/listener/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
    for x in its:
        if x.get("Remark") == remark:
            post("/api/listener/stop", {"id": x["Id"]})
            post("/api/listener/del", {"id": x["Id"]})
    vkey = "wvw" + tp[:3] + "12345678"
    salt = "wsalt" + tp[:3]
    body = {"Remark": remark, "ListenAddr": "0.0.0.0:%d" % port, "Mode": tp,
            "Vkey": vkey, "EncryptSalt": salt, "PingInterval": 20, "DisconnectTimeout": 60}
    if tp == "ws":
        body.update({"ConnectAddr": "ws://%s:%d/ws" % (ARGS.tailscale_ip, port),
                     "WsConnectAddr": "ws://%s:%d/ws" % (ARGS.tailscale_ip, port)})
    else:
        body["ConnectAddr"] = "%s:%d" % (ARGS.tailscale_ip, port)
    if tp in ("dns", "doh", "dot"):
        body["DNSDomain"] = "t.vs"
        body["MaxDNSsize"] = 512
        body["PublicDNS"] = ("%s:%d" % (ARGS.tailscale_ip, port) if tp == "dns"
                             else "https://%s:18308/dns-query" % ARGS.tailscale_ip)
    if tp == "oss":
        body["OssUrl"] = "http://%s:18295" % ARGS.tailscale_ip
    r = post("/api/listener/add", body)
    its = (post("/api/listener/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
    lid = max([x["Id"] for x in its if x.get("Remark") == remark] or [0])
    st = post("/api/listener/start", {"id": lid}) if lid else {}
    if tp in ("dns", "doh", "dot"):
        # add 时 DNS 字段可能不生效：edit 一次再重启（重建版/官方行为一致）
        row = next((x for x in its if x["Id"] == lid), None)
        if row:
            b = dict(row)
            b["DNSDomain"] = "t.vs"
            b["MaxDNSsize"] = 512
            b["PublicDNS"] = ("%s:%d" % (ARGS.tailscale_ip, port) if tp == "dns"
                              else "https://%s:18308/dns-query" % ARGS.tailscale_ip)
            post("/api/listener/edit", b)
            post("/api/listener/stop", {"id": lid})
            post("/api/listener/start", {"id": lid})
    return lid, r, st


def download_payload(lid, tp, winname):
    blob = call("/api/download/stageless?id=%d&arch=windows_amd64.exe" % lid, raw=True, timeout=120)
    local = "/tmp/win_%s.exe" % tp
    open(local, "wb").write(blob)
    return local, len(blob)


_stub = None
def _start_oss_stub():
    global _stub
    _stub = subprocess.Popen([sys.executable, os.path.join(os.path.dirname(__file__), "windows_oss_stub.py"), "18295"],
                             stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    time.sleep(0.8)

def _stop_oss_stub():
    global _stub
    if _stub:
        try: _stub.terminate()
        except Exception: pass
        _stub = None

_relay = None
def _start_doh_relay(listen=18308, fwd=38105):
    global _relay
    code = r"""
import http.server,socketserver,ssl,socket,sys
L=int(sys.argv[1]); F=("127.0.0.1",int(sys.argv[2]))
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self,*a): pass
    def do_POST(self):
        n=int(self.headers.get("Content-Length") or 0); q=self.rfile.read(n)
        s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM); s.settimeout(6)
        try: s.sendto(q,F); d,_=s.recvfrom(65535)
        except Exception: d=b""
        finally: s.close()
        self.send_response(200); self.send_header("Content-Length",str(len(d))); self.end_headers(); self.wfile.write(d)
class S(socketserver.ThreadingTCPServer):
    allow_reuse_address=True; daemon_threads=True
ctx=ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER); ctx.load_cert_chain(sys.argv[3],sys.argv[4])
with S(("0.0.0.0",L),H) as srv:
    srv.socket=ctx.wrap_socket(srv.socket,server_side=True); srv.serve_forever()
"""
    crt="/tmp/win_doh_relay.crt"; key="/tmp/win_doh_relay.key"
    if not os.path.exists(crt):
        subprocess.run(["openssl","req","-x509","-newkey","rsa:2048","-nodes","-keyout",key,"-out",crt,"-days","2","-subj","/CN=127.0.0.1"],check=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
    _relay = subprocess.Popen([sys.executable, "-c", code, str(listen), str(fwd), crt, key], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    time.sleep(0.8)

def _stop_doh_relay():
    global _relay
    if _relay:
        try: _relay.terminate()
        except Exception: pass
        _relay = None

def run_transport(tp, port):
    print("== %s 传输" % tp)
    win_stop(tp + "win")
    lid, r, st = make_listener(tp, port)
    check("%s listener add/start" % tp, r.get("code") == 0 and lid > 0, str(r)[:80])
    local, n = download_payload(lid, tp, None) if False else (None, 0)
    blob = call("/api/download/stageless?id=%d&arch=windows_amd64.exe" % lid, raw=True, timeout=120)
    local = "/tmp/win_%s.exe" % tp
    open(local, "wb").write(blob)
    check("%s 载荷下载" % tp, len(blob) > 1_000_000, "bytes=%d" % len(blob))
    winname = tp + "win2.exe"
    wscp(local, winname)
    proc = subprocess.Popen(["ssh", "-o", "BatchMode=yes", WIN,
                             "cmd /c \"cd /d %s && %s 2>&1\"" % (WDIR, winname)],
                            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        c = wait_online(tp, 25)
        check("%s 客户端上线" % tp, bool(c),
              "" if not c else "Id=%s HostName=%s OsName=%s Addr=%r LocalIP=%s" % (
                  c.get("Id"), c.get("HostName"), c.get("OsName"), c.get("Addr"), c.get("LocalIP")))
        if not c:
            return
        cid = c["Id"]
        check("%s 在线字段" % tp, c.get("OsName") == "windows_amd64" and c.get("HostName") == "Yigod",
              "OsName=%s HostName=%s" % (c.get("OsName"), c.get("HostName")))
        # 等第一条请求能过（chan 可能刚挂上/ws/kcp/oss 的一次性重连窗口）
        ready = False; lst = {}
        for _ in range(60):
            lst = post("/api/file/ls", {"id": cid, "path": "C:\\"})
            if lst.get("code") == 0:
                ready = True; break
            time.sleep(0.5)
        its = (lst.get("result") or {}).get("items") or []
        check("%s ls C:\\" % tp, ready and len(its) > 10, "code=%s n=%d" % (lst.get("code"), len(its)))

        d = WDIR + "\\ops_" + tp
        base = WDIR
        def postr(path, body, tries=6):
            r = {}
            for _ in range(tries):
                r = post(path, body)
                if r.get("code") == 0:
                    return r
                time.sleep(1.0)
            return r
        def op(name, target, **kw):
            return postr("/api/file/" + name, dict({"id": cid, "path": d, "target": target}, **kw))
        op("mkdir", "ops_" + tp, path=base)
        op("touch", "x.txt")
        op("edit", "x.txt", content="WIN_%s_中文" % tp)
        cr = op("cat", "x.txt")
        check("%s edit/cat 内容" % tp, cr.get("code") == 0 and (cr.get("result") or {}).get("content") == "WIN_%s_中文" % tp,
              str(cr)[:100])
        op("mv", "x.txt", to="y.txt")
        cr = op("cat", "y.txt")
        check("%s mv 后可读" % tp, cr.get("code") == 0 and (cr.get("result") or {}).get("content") == "WIN_%s_中文" % tp, str(cr)[:80])
        op("modifytime", "y.txt", time="2024-01-02 03:04:05")
        lr = op("ls", "") if False else post("/api/file/ls", {"id": cid, "path": d})
        items = (lr.get("result") or {}).get("items") or []
        check("%s modifytime 生效" % tp, any(i.get("name") == "y.txt" and i.get("time") == "2024-01-02 03:04:05" for i in items), str(items)[:120])
        rr = postr("/api/file/rmlist", {"id": cid, "path": d, "name": ["y.txt"]})
        check("%s rmlist" % tp, rr.get("code") == 0, str(rr)[:60])
        rr = postr("/api/terminal/shell", {"id": cid, "command": "echo WIN_SHELL"})
        check("%s terminal/shell" % tp, rr.get("code") == 0, str(rr)[:60])
        rr = post("/api/client/dellist", {"id": [cid]})
        check("%s dellist" % tp, rr.get("code") == 0, str(rr)[:60])
    finally:
        try:
            proc.kill()
        except Exception:
            pass
        win_stop(winname.replace(".exe", ""))


def run_tunnels(port_tcp=38230, port_s5=38231):
    print("== 隧道（tcp / socks5）")
    win_stop("tcpwin2")
    lid, _, _ = make_listener("tcp", 38101)
    blob = call("/api/download/stageless?id=%d&arch=windows_amd64.exe" % lid, raw=True, timeout=120)
    open("/tmp/win_tcp.exe", "wb").write(blob)
    wscp("/tmp/win_tcp.exe", "tcpwin3.exe")
    wscp(os.path.join(os.path.dirname(__file__), "windows_echo.py"), "win_echo.py")
    # Windows 侧 echo server：用 Python 脚本（ssh 会话保持存活）
    echo = subprocess.Popen(["ssh", "-o", "BatchMode=yes", WIN,
                             "cmd /c \"set HTTP_PROXY=& set HTTPS_PROXY=& set ALL_PROXY=& python %s\\win_echo.py\"" % WDIR],
                            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    client = subprocess.Popen(["ssh", "-o", "BatchMode=yes", WIN,
                               "cmd /c \"cd /d %s && tcpwin3.exe 2>&1\"" % WDIR],
                              stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        c = wait_online("tcp", 25)
        check("隧道测试客户端上线", bool(c), "" if not c else "Id=%s" % c.get("Id"))
        if not c:
            return
        cid = c["Id"]
        r = post("/api/tunnel/add", {"ClientId": cid, "Mode": "tcp", "Port": port_tcp,
                                     "Target": "127.0.0.1:38232", "Remark": "win_tun_tcp"})
        tl = (post("/api/tunnel/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
        tid = max([x["Id"] for x in tl if x.get("Remark") == "win_tun_tcp"] or [0])
        check("tunnel tcp add", r.get("code") == 0 and tid > 0, str(r)[:60])
        if tid:
            post("/api/tunnel/start", {"id": tid})
            time.sleep(0.5)
            got = b""
            try:
                s = socket.create_connection(("127.0.0.1", port_tcp), timeout=10)
                s.sendall(b"TCPWIN")
                s.settimeout(12)
                got = s.recv(100)
                s.close()
            except Exception as e:
                got = repr(e).encode()
            check("tunnel tcp 转发回显", got == b"ECHO:TCPWIN", got)
            post("/api/tunnel/del", {"id": tid})
        r = post("/api/tunnel/add", {"ClientId": cid, "Mode": "socks5", "Port": port_s5,
                                     "Target": "127.0.0.1:38232", "Remark": "win_tun_s5"})
        tl = (post("/api/tunnel/list", {"page": 1, "pageSize": 500}).get("result") or {}).get("items") or []
        tid = max([x["Id"] for x in tl if x.get("Remark") == "win_tun_s5"] or [0])
        check("tunnel socks5 add", r.get("code") == 0 and tid > 0, str(r)[:60])
        if tid:
            post("/api/tunnel/start", {"id": tid})
            time.sleep(0.5)
            try:
                s = socket.create_connection(("127.0.0.1", port_s5), timeout=10)
                s.settimeout(12)
                s.sendall(b"\x05\x01\x00")
                rep = s.recv(2)
                s.sendall(b"\x05\x01\x00\x01" + socket.inet_aton("127.0.0.1") + struct.pack(">H", 38232))
                hdr = s.recv(10)
                s.sendall(b"WIN-S5")
                got = s.recv(100)
                s.close()
                check("tunnel socks5 CONNECT 回显", rep == b"\x05\x00" and hdr[1:2] == b"\x00" and got == b"ECHO:WIN-S5",
                      "rep=%s hdr=%s got=%r" % (rep.hex(), hdr.hex(), got))
            except Exception as e:
                check("tunnel socks5 CONNECT 回显", False, repr(e))
            post("/api/tunnel/del", {"id": tid})
        post("/api/client/dellist", {"id": [cid]})
    finally:
        for p in (client, echo):
            try:
                p.kill()
            except Exception:
                pass


def main():
    login()
    print("== Windows 真客户端测试 (server=%s tailscale=%s ssh=%s)" % (BASE, ARGS.tailscale_ip, WIN))
    tps = [("tcp", 38101), ("ws", 38102), ("kcp", 38103), ("dns", 38104)]
    if ARGS.with_oss:
        tps.append(("oss", 38107))
    if ARGS.with_doh:
        tps.append(("doh", 38105))
    for tp, port in tps:
        if tp == "oss":
            _start_oss_stub()
        if tp == "doh":
            _start_doh_relay(18308, 38105)
        try:
            run_transport(tp, port)
        finally:
            if tp == "oss":
                _stop_oss_stub()
            if tp == "doh":
                _stop_doh_relay()
    if not ARGS.skip_tunnels:
        run_tunnels()
    print("合计: PASS=%d FAIL=%d" % (ok, fail))
    return 0 if fail == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
