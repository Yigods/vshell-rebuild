"""multipart 上传对拍（`/api/file/upload`、`/api/runner/upload`）。

两边各自：建监听器 → 起 fakeclient 上线 → 记下客户端 Id → 用 multipart 打接口。
`file/upload` 比对「响应 JSON」+「fakeclient 落盘的信封」（Type/Z1/File/Pass 等），
`runner/upload` 比对响应 JSON + plugins 目录里新增的文件名。`-v` 打印全部。

用法（容器内）: python3 tools/upload_diff.py [-v]
"""
import json
import os
import shutil
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.request as u

ORIG = "http://127.0.0.1:8083"
NEW = "http://127.0.0.1:18084"
USER, PASS = "admin", "qwe123qwe"
VERBOSE = "-v" in sys.argv

ok = fail = 0


def jpost(base, path, body=None, tok=None, timeout=60):
    req = u.Request(base + path, data=json.dumps(body or {}).encode(), method="POST",
                    headers={"Content-Type": "application/json", "token": tok or ""})
    raw = u.urlopen(req, timeout=timeout).read().decode("utf-8", "replace")
    try:
        return json.loads(raw)
    except Exception:  # noqa: BLE001
        return {"raw": raw}


def raw_post(base, path, body, ct, tok):
    for attempt in range(2):
        req = u.Request(base + path, data=body, method="POST",
                        headers={"Content-Type": ct, "token": tok})
        try:
            return u.urlopen(req, timeout=90).read().decode("utf-8", "replace")
        except urllib.error.HTTPError as e:  # noqa: BLE001
            return "<%d>%s" % (e.code, e.read().decode("utf-8", "replace"))
        except (TimeoutError, OSError):
            if attempt == 1:
                raise


def mp(fields=(), files=(), boundary="----b1"):
    parts = []
    for k, v in fields:
        parts.append(("--%s\r\nContent-Disposition: form-data; name=\"%s\"\r\n\r\n%s\r\n"
                      % (boundary, k, v)).encode())
    for k, fn, data in files:
        parts.append(("--%s\r\nContent-Disposition: form-data; name=\"%s\"; filename=\"%s\"\r\n"
                      "Content-Type: application/octet-stream\r\n\r\n" % (boundary, k, fn)).encode()
                     + data + b"\r\n")
    return b"".join(parts) + ("--%s--\r\n" % boundary).encode()


def mct(boundary="----b1"):
    return "multipart/form-data; boundary=" + boundary


def free_port(lo=23000, hi=29000):
    for p in range(lo, hi):
        s = socket.socket()
        try:
            s.bind(("0.0.0.0", p))
            return p
        except OSError:
            pass
        finally:
            s.close()
    raise SystemExit("没找到空闲端口")


def cmp(name, a, b):
    global ok, fail
    if a == b:
        ok += 1
        if VERBOSE:
            print("OK   %-40s %s" % (name, str(a)[:70]))
    else:
        fail += 1
        print("DIFF %-40s\n   原: %s\n   新: %s" % (name, str(a)[:150], str(b)[:150]))


class Side:
    """一边服务端 + 一个 fakeclient（每次 restart 换新 vkey，避免认到上一轮的在线行）。"""

    def __init__(self, base, tag):
        self.base, self.tag = base, tag
        self.tok = (jpost(base, "/api/login", {"username": USER, "password": PASS})
                    .get("result") or {}).get("token")
        self.dump = "/tmp/upd_dump_" + tag
        self.proc = None
        self.lid = 0
        self.cid = 0

    def restart(self, reply):
        if self.proc:
            self.proc.terminate()
            self.proc.wait()
            jpost(self.base, "/api/listener/stop", {"id": self.lid}, self.tok)
            jpost(self.base, "/api/listener/del", {"id": self.lid}, self.tok)
        self.vkey = "upd" + os.urandom(5).hex()
        port = free_port()
        jpost(self.base, "/api/listener/add", {
            "Remark": self.tag, "ListenAddr": "0.0.0.0:%d" % port, "ConnectAddr": "127.0.0.1:%d" % port,
            "Mode": "tcp", "Vkey": self.vkey, "EncryptSalt": "updsalt", "PingInterval": 30,
            "DisconnectTimeout": 60}, self.tok)
        items = (jpost(self.base, "/api/listener/list", {"page": 1, "pageSize": 99}, self.tok)
                 .get("result") or {}).get("items") or []
        ids = [i["Id"] for i in items if i.get("Remark") == self.tag]
        self.lid = ids[-1] if ids else 0
        jpost(self.base, "/api/listener/start", {"id": self.lid}, self.tok)
        shutil.rmtree(self.dump, ignore_errors=True)
        os.makedirs(self.dump, exist_ok=True)
        self.proc = subprocess.Popen(
            ["/tmp/fakeclient", "-addr", "127.0.0.1:%d" % port, "-vkey", self.vkey, "-salt", "updsalt",
             "-keep", "300s", "-ping", "2s", "-ver", "hex:05000000|4.9.3", "-dump", self.dump,
             "-tag", self.tag, "-reply", reply, "-chans", "1"],
            stdout=open("/tmp/upd_fc_%s.log" % self.tag, "w"), stderr=subprocess.STDOUT)
        self.cid = 0
        for _ in range(80):
            items = (jpost(self.base, "/api/client/list", {"page": 1, "pageSize": 200}, self.tok)
                     .get("result") or {}).get("items") or []
            hit = [i for i in items if i.get("VerifyKey") == self.vkey and i.get("IsConnect")]
            if hit:
                self.cid = max(i["Id"] for i in hit)
                break
            time.sleep(0.25)
        # IsConnect 之后 chan 连接还要一两百毫秒才就绪，太急会撞上官方等应答超时
        time.sleep(0.6)

    def dumps(self):
        return sorted(os.path.join(self.dump, f) for f in os.listdir(self.dump))

    def call(self, path, body, ct):
        """打一个 multipart 请求，返回 (响应文本, 新信封 dict|None)。"""
        before = set(self.dumps())
        text = raw_post(self.base, path, body, ct, self.tok)
        env = None
        for _ in range(120):
            new = [f for f in self.dumps() if f not in before]
            if new:
                time.sleep(0.05)
                new = [f for f in self.dumps() if f not in before]
                try:
                    with open(new[-1], errors="replace") as f:
                        env = json.load(f)
                except Exception:  # noqa: BLE001
                    env = {"raw": new[-1]}
                break
            time.sleep(0.05)
        return text, env

    def close(self):
        if self.proc:
            self.proc.terminate()
            self.proc.wait()
        jpost(self.base, "/api/listener/stop", {"id": self.lid}, self.tok)
        jpost(self.base, "/api/listener/del", {"id": self.lid}, self.tok)


def env_of(env):
    """只取能对拍的那几个字段（信封里的 Id/时间之类两边会差）。"""
    if env is None:
        return None
    if "Req" not in env:
        return {"raw": str(env)[:80]}
    r = env.get("Req") or {}
    return {"ConnType": env.get("ConnType"), "Host": env.get("Host"),
            "RemoteAddr": env.get("RemoteAddr"), "Pass": r.get("Pass"), "Type": r.get("Type"),
            "Z1": r.get("Z1"), "File": r.get("File")}


def main():
    if not os.path.exists("/tmp/fakeclient"):
        subprocess.run(["/usr/local/go/bin/go", "build", "-o", "/tmp/fakeclient",
                        "./tools/fakeclient"], cwd="/w/rebuild", check=True)
    A, B = Side(ORIG, "upda"), Side(NEW, "updb")
    # plugins 目录：官方的 plugins 是指向原版解包目录的软链，重建的是自己的
    before_plug = {k: set(os.listdir(d)) for k, d in
                   [("o", "/w/dev/cmp/plugins"), ("n", "/w/rebuild/plugins")]}
    A.restart("1")
    B.restart("1")
    if not (A.cid and B.cid):
        raise SystemExit("fakeclient 没上线: %s %s" % (A.cid, B.cid))
    try:
        # ---------- file/upload ----------
        # 1) 客户端回复型：Upload 的应答正文必须正好是 "1"，否则透传正文
        for nm, body, ct in [
            ("no-multipart-ct", b'{"id":1}', "application/json"),
            ("urlencoded", b"id=1&path=/tmp", "application/x-www-form-urlencoded"),
            ("empty-multipart", b"", mct()),
            ("bad-boundary", mp([], [("file", "a.txt", b"X")], boundary="zz"), mct("yy")),
            ("missing-file", mp([("id", "1")]), mct()),
            ("id-missing", mp([], [("file", "a.txt", b"X")]), mct()),
            ("id-zero", mp([("id", "0")], [("file", "a.txt", b"X")]), mct()),
            ("id-abc", mp([("id", "abc")], [("file", "a.txt", b"X")]), mct()),
            ("ID-cap", mp([("ID", "1")], [("file", "a.txt", b"X")]), mct()),
        ]:
            a = raw_post(A.base, "/api/file/upload", body, ct, A.tok)
            b = raw_post(B.base, "/api/file/upload", body, ct, B.tok)
            cmp("file/upload(离线) " + nm, a, b)

        # 2) 在线客户端 + 回复 1：比响应 + 信封
        def fup(nm, mkfields, files):
            ta, ea = A.call("/api/file/upload", mp(mkfields(A.cid), files), mct())
            tb, eb = B.call("/api/file/upload", mp(mkfields(B.cid), files), mct())
            cmp("file/upload " + nm + " 响应", ta, tb)
            cmp("file/upload " + nm + " 信封", env_of(ea), env_of(eb))

        fup("id+path+name", lambda c: [("id", str(c)), ("path", "/tmp"), ("name", "up.txt")],
            [("file", "f.txt", b"HELLO")])
        fup("idonly", lambda c: [("id", str(c))], [("file", "f.txt", b"HELLO")])
        fup("nopath", lambda c: [("id", str(c)), ("name", "up2.txt")], [("file", "f.txt", b"HELLO")])
        fup("noname", lambda c: [("id", str(c)), ("path", "/tmp")], [("file", "hdr.txt", b"HELLO")])
        fup("path-slash", lambda c: [("id", str(c)), ("path", "/tmp/"), ("name", "u.txt")],
            [("file", "f.txt", b"H")])
        fup("path-reldir", lambda c: [("id", str(c)), ("path", "a"), ("name", "b.txt")],
            [("file", "f.txt", b"H")])
        fup("name-withslash", lambda c: [("id", str(c)), ("path", "/tmp"), ("name", "x/y.txt")],
            [("file", "f.txt", b"H")])
        fup("fn-withslash", lambda c: [("id", str(c)), ("path", "/tmp"), ("name", "")],
            [("file", "x/y.txt", b"H")])
        fup("fn-dotdot", lambda c: [("id", str(c)), ("path", "/tmp")], [("file", "../e.txt", b"H")])
        fup("name-ignored", lambda c: [("id", str(c)), ("path", "/tmp"), ("name", "ZZ.TXT")],
            [("file", "ff.bin", b"H")])
        fup("name-empty-fn-empty", lambda c: [("id", str(c)), ("path", "/tmp"), ("name", "")],
            [("file", "", b"H")])
        fup("path-empty-fn-empty", lambda c: [("id", str(c))], [("file", "", b"H")])
        fup("file-field-cap-File", lambda c: [("id", str(c)), ("path", "/tmp")],
            [("File", "f.txt", b"H")])
        fup("two-file-parts", lambda c: [("id", str(c)), ("path", "/tmp")],
            [("file", "f1.txt", b"H1"), ("file", "f2.txt", b"H2")])
        fup("empty-content", lambda c: [("id", str(c)), ("path", "/tmp")], [("file", "e.txt", b"")])
        fup("binary-content", lambda c: [("id", str(c)), ("path", "/tmp")],
            [("file", "b.bin", bytes(range(256)))])
        # 表单键大小写：Path/Name 不是官方键（id 精确小写才认）
        fup("Path-cap", lambda c: [("id", str(c)), ("Path", "/tmp"), ("Name", "zz.txt")],
            [("file", "f.txt", b"H")])

        # 3) 客户端回复正文的判定（reply 1 / 0 / ok / 1空格 / ERROR://boom / 空）
        for chunk in ("1", "0", "ok", "1 ", '{"code":0}',
                      "ERROR://boom", "ERROR://", "ERROR:plain", "ERROR://a\nb"):
            A.restart(chunk)
            B.restart(chunk)
            if not (A.cid and B.cid):
                raise SystemExit("fakeclient 没上线: %s" % chunk)
            ta, ea = A.call("/api/file/upload",
                            mp([("id", str(A.cid)), ("path", "/tmp")], [("file", "r.txt", b"Z")]), mct())
            tb, eb = B.call("/api/file/upload",
                            mp([("id", str(B.cid)), ("path", "/tmp")], [("file", "r.txt", b"Z")]), mct())
            cmp("file/upload reply=%r 响应" % chunk, ta, tb)
            cmp("file/upload reply=%r 信封" % chunk, env_of(ea), env_of(eb))

        # ---------- runner/upload ----------
        def plugdir(base):
            return "/w/dev/cmp/plugins" if base == ORIG else "/w/rebuild/plugins"

        for nm, body in [
            ("ok", mp([], [("file", "u_ok.so", b"ELF1")])),
            ("no-file", mp([("x", "1")])),
            ("field-File", mp([], [("File", "u_cap.so", b"E")])),
            ("field-other", mp([], [("other", "u_oth.so", b"E")])),
            ("fn-empty", mp([], [("file", "", b"E")])),
            ("fn-dot", mp([], [("file", ".", b"E")])),
            ("fn-dotdot", mp([], [("file", "..", b"E")])),
            ("fn-dir", mp([], [("file", "a/", b"E")])),
            ("fn-subdir", mp([], [("file", "sub/u_sub.so", b"E")])),
            ("fn-dotdot-file", mp([], [("file", "../u_esc.so", b"E")])),
            ("fn-space", mp([], [("file", " u_sp.so", b"E")])),
            ("fn-noext", mp([], [("file", "u_noext", b"E")])),
            ("fn-txt", mp([], [("file", "u_t.txt", b"E")])),
            ("empty-content", mp([], [("file", "u_empty.so", b"")])),
            ("two-files", mp([], [("file", "u_t1.so", b"E"), ("file", "u_t2.so", b"E")])),
            ("empty-body", b""),
            ("json", b'{"file":"x"}'),
            ("non-multipart-ct", b"data"),
        ]:
            ct = "application/json" if nm == "json" else (
                "text/plain" if nm == "non-multipart-ct" else mct())
            pa, pb = plugdir(A.base), plugdir(B.base)
            ba, bb = set(os.listdir(pa)), set(os.listdir(pb))
            ta = raw_post(A.base, "/api/runner/upload", body, ct, A.tok)
            tb = raw_post(B.base, "/api/runner/upload", body, ct, B.tok)
            da, db = sorted(set(os.listdir(pa)) - ba), sorted(set(os.listdir(pb)) - bb)
            cmp("runner/upload " + nm + " 响应", ta, tb)
            cmp("runner/upload " + nm + " 新文件", da, db)
    finally:
        A.close()
        B.close()
        # 清掉测试往 plugins 里塞的文件（不然 runner/list 会跟官方多出来的行对不上）
        for k, d in [("o", "/w/dev/cmp/plugins"), ("n", "/w/rebuild/plugins")]:
            for f in set(os.listdir(d)) - before_plug[k]:
                try:
                    os.remove(os.path.join(d, f))
                except OSError:
                    pass
    print("合计 %d 项: SAME=%d DIFF=%d" % (ok + fail, ok, fail))
    sys.exit(1 if fail else 0)


main()
