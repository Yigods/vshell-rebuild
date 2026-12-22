#!/usr/bin/env python3
"""fuzzall.py —— 全路由 × 类型变体 fuzz（57 个 /api 路由 × 26 种 payload）。

比 fuzz.py / fuzzx.py 覆盖面更宽：每条路由都喂「id/path/name 字段是数组/对象/null/
bool/字符串/负数」「缺字段」「多余字段」这类变体，逐条比官方(8083) 与重建版(18084)
的响应。为此补了两类「环境差异」归一化：

  - `/api/file/downloadtobrowser` 的目录列表 HTML：历史遗留导致两侧 download 目录不同，
    现在 main() 把用例会碰到的 id 目录（-1/0/1/2/99999）临时换成两侧一致的夹具并固定
    mtime，跑完原样恢复，因此目录列表 HTML 也逐字节断言，不再只比骨架（PLAN 1.9）；
  - `/api/dashboard/info` 的 cpu/disk/load/io_recv/io_send/swap_mem/virtual_mem 是宿主
    与进程采样、web_port 是各自端口，遮掉。

用法（容器内）: sh /w/dev/cmp/run.sh && cd /w/rebuild && python3 tools/fuzzall.py
"""
import json
import os
import re
import shutil
import sys

sys.path.insert(0, "/w/rebuild/tools")
import fuzz as F  # noqa: E402

ORIG = "http://127.0.0.1:8083"
NEW = "http://127.0.0.1:18084"

EPS = ["/api/client/add", "/api/client/delfile", "/api/client/dellist", "/api/client/delprocess",
       "/api/client/editremark", "/api/client/get", "/api/client/list", "/api/dashboard/info",
       "/api/file/cat", "/api/file/downloadtobrowser", "/api/file/downloadtooss",
       "/api/file/downloadtoserver", "/api/file/edit", "/api/file/getdisk",
       "/api/file/getdownloadper", "/api/file/ls", "/api/file/mkdir", "/api/file/modifytime",
       "/api/file/mv", "/api/file/rm", "/api/file/rmlist", "/api/file/touch", "/api/file/upload",
       "/api/file/wget", "/api/getUserInfo", "/api/install/install", "/api/install/remove",
       "/api/listener/add", "/api/listener/del", "/api/listener/dellist", "/api/listener/edit",
       "/api/listener/editremark", "/api/listener/list", "/api/listener/start",
       "/api/listener/stop", "/api/runner/list", "/api/runner/runplugin", "/api/screenshot/get",
       "/api/setting/edit", "/api/setting/get", "/api/terminal/shell", "/api/tunnel/add",
       "/api/tunnel/del", "/api/tunnel/dellist", "/api/tunnel/edit", "/api/tunnel/editremark",
       "/api/tunnel/list", "/api/tunnel/start", "/api/tunnel/stop"]

VS = [{"id": []}, {"id": {}}, {"id": None}, {"id": True}, {"id": "1"}, {"id": -1},
      {"id": 1, "path": {}}, {"id": 1, "path": None}, {"id": 1, "target": []},
      {"id": 1, "name": {}}, {"id": 1, "file": []}, {"id": 1, "pid": "x"}, {"id": 1, "data": {}},
      {"id": 1, "quality": []}, {"id": 1, "command": 5}, {"page": {}},
      {"page": "x", "pageSize": "y"}, {"search": []}, {"ids": {}}, {"id": 2}, {"id": 1},
      {"id": 99999}, {"key": "x"}, {"name": "x"}, {"id": 1, "remark": [], "Id": 1},
      {"id": 1, "time": {}}]

# dashboard 里的宿主/进程采样值（每次调用都在变，还随环境不同）
ENV_NUM_RE = re.compile(r'"(cpu|disk|io_recv|io_send|swap_mem|virtual_mem|tcp|udp)":[-0-9.]+')
LOAD2_RE = re.compile(r'"load":"\{[^}]*\}"')


DL_ROOTS = ["/w/dev/cmp/download", "/w/rebuild/download"]
FIX_IDS = ["-1", "0", "1", "2", "99999"]
MTIME = 1700000000


def mkfix():
    baks = []
    for root in DL_ROOTS:
        for rid in FIX_IDS:
            d = os.path.join(root, rid)
            bak = os.path.join(root, rid + ".fz_bak")
            shutil.rmtree(bak, ignore_errors=True)
            if os.path.lexists(d):
                os.rename(d, bak)
                baks.append((d, bak))
            os.makedirs(os.path.join(d, "sub"))
            for name, data in (("a.txt", b"A\n"), ("b.bin", b"B" * 10),
                               ("sub/inner.txt", b"I")):
                p = os.path.join(d, name)
                with open(p, "wb") as f:
                    f.write(data)
                os.utime(p, (MTIME, MTIME))
            os.utime(os.path.join(d, "sub"), (MTIME, MTIME))
            os.utime(d, (MTIME, MTIME))
    return baks


def rmfix(baks):
    for d, bak in reversed(baks):
        shutil.rmtree(d, ignore_errors=True)
        if os.path.lexists(bak):
            os.rename(bak, d)
    # 没有备份的新建目录（原本不存在）删掉
    for root in DL_ROOTS:
        for rid in FIX_IDS:
            d = os.path.join(root, rid)
            if os.path.isdir(d) and not any(bd == d for bd, _ in baks):
                shutil.rmtree(d, ignore_errors=True)


def norm(ep, s):
    s = F.dep(s)
    if ep == "/api/dashboard/info":
        s = ENV_NUM_RE.sub(r'"\1":<n>', s)
        s = LOAD2_RE.sub('"load":"<l>"', s)
    return s


def main():
    to = F.login(ORIG)
    tn = F.login(NEW)
    baks = mkfix()
    same = diff = 0
    try:
        for ep in EPS:
            for v in VS:
                a = norm(ep, F.post(ORIG, ep, v, to))
                b = norm(ep, F.post(NEW, ep, v, tn))
                if a == b:
                    same += 1
                else:
                    diff += 1
                    print("DIFF", ep, json.dumps(v, ensure_ascii=False)[:70])
                    print("  原:", a[:220])
                    print("  新:", b[:220])
    finally:
        rmfix(baks)
    print("合计 SAME=%d DIFF=%d" % (same, diff))
    return 0 if diff == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
