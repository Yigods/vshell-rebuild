"""对比原程序与重建版的路由集合：同一批候选路径两边都打一次，看是否同为 404/同为 JSON。"""
import json, sys, urllib.error, urllib.request as u

CANDS = """dashboard/info getUserInfo logout screenshot/get file/getdownloadper
file/downloadtooss file/downloadtoserver file/modifytime file/rmlist install/install install/remove
terminal/shell terminal/ws screen/ws client/list client/add client/delfile client/dellist
client/delprocess client/editremark listener/list listener/add listener/edit listener/del
listener/dellist listener/editremark listener/start listener/stop tunnel/list tunnel/add
tunnel/edit tunnel/del tunnel/dellist tunnel/editremark tunnel/start tunnel/stop runner/list
runner/upload runner/runplugin setting/get setting/edit file/ls file/cat file/rm file/rmlist
file/mv file/mkdir file/touch file/getdisk file/wget file/edit file/downloadtobrowser file/upload
download/stage download/stageless download/shellcode download/dll download/listen download/listendll
dashboard/index user/info client/info client/shell screen/go login/proc about/info screw/me""".split()


def probe(base, path):
    def post(p, b=None, t=None):
        r = u.Request(base + p, data=json.dumps(b or {}).encode(),
                      headers={"Content-Type": "application/json"})
        if t:
            r.add_header("token", t)
        try:
            with u.urlopen(r, timeout=120) as x:
                return x.status, x.read()
        except urllib.error.HTTPError as e:
            return e.code, e.read()

    tok = json.loads(post("/api/login", {"username": "admin", "password": "qwe123qwe"})[1])["result"]["token"]
    st, body = post("/api/" + path, {}, tok)
    is404 = body.lstrip().startswith(b"<!DOCTYPE html>") or body == b""
    return st, is404


def main():
    a = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:8083"
    b = sys.argv[2] if len(sys.argv) > 2 else "http://127.0.0.1:18084"
    bad = 0
    for p in CANDS:
        sa, ia = probe(a, p)
        sb, ib = probe(b, p)
        if ia != ib:
            bad += 1
            print("DIFF %-24s 原(%d,%s) 新(%d,%s)" % (p, sa, "404" if ia else "ok", sb, "404" if ib else "ok"))
    print("路由差异 %d / %d" % (bad, len(CANDS)))
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
