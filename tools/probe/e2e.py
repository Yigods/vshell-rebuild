"""端到端：用重建版生成的载荷连回原程序，验证"生成的东西真能用"。

步骤：原程序起一个 tcp 监听 → 从重建版下载 stageless/stage → 在容器里执行 →
在原程序侧查客户端是否上线。
"""
import json, subprocess, sys, time, urllib.request as u

ORIG, NEW, AUTH = "http://127.0.0.1:8083", "http://127.0.0.1:18084", {"username": "admin", "password": "qwe123qwe"}


def post(base, path, body, tok=None):
    r = u.Request(base + path, data=json.dumps(body).encode(), headers={"Content-Type": "application/json"})
    if tok:
        r.add_header("token", tok)
    return json.loads(u.urlopen(r, timeout=180).read())


def get(base, path, tok):
    r = u.Request(base + path)
    r.add_header("token", tok)
    with u.urlopen(r, timeout=300) as x:
        return x.read()


def main():
    kind = sys.argv[1] if len(sys.argv) > 1 else "stageless"
    arch = sys.argv[2] if len(sys.argv) > 2 else "linux_arm64"
    to, tn = post(ORIG, "/api/login", AUTH)["result"]["token"], post(NEW, "/api/login", AUTH)["result"]["token"]
    # 两个服务共用同一个 netns，监听端口错开；连接地址保持一样
    body = {"Mode": "tcp", "ListenAddr": "0.0.0.0:18765", "ConnectAddr": "127.0.0.1:18765",
            "Vkey": "e2e" * 5 + "e", "EncryptSalt": "salt", "Remark": "e2e"}
    print(post(ORIG, "/api/listener/add", body, to))
    body_new = dict(body, ListenAddr="0.0.0.0:26765")
    post(NEW, "/api/listener/add", body_new, tn)

    def own_id(base, tok, want):
        for i in post(base, "/api/listener/list", {"page": 1, "pageSize": 99}, tok)["result"]["items"]:
            if i["Remark"] == "e2e" and i["ListenAddr"] == want:
                return i["Id"]
        raise SystemExit("找不到本侧监听器")

    lid = own_id(NEW, tn, "0.0.0.0:26765")
    data = get(NEW, "/api/download/%s?arch=%s&id=%d" % (kind, arch, lid), tn)
    print("payload", kind, arch, len(data))
    path = "/tmp/e2e_%s_%s" % (kind, arch)
    open(path, "wb").write(data)
    subprocess.run(["chmod", "+x", path])
    subprocess.Popen([path], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    for _ in range(20):
        time.sleep(2)
        items = post(ORIG, "/api/client/list", {"page": 1, "pageSize": 99}, to)["result"]["items"]
        online = [(i["Id"], i["Addr"], i["ProcessName"]) for i in items if i["IsConnect"]]
        if online:
            print("ONLINE:", online)
            return 0
    print("未上线")
    return 1


if __name__ == "__main__":
    sys.exit(main())
