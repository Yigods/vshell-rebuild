#!/usr/bin/env python3
"""官方 / 重建 同条件 A/B：同一窗口轮流跑 rclient，把关键指标并排打出来。

为什么要这个工具：第 24~28 轮有几条结论是靠单次窗口得出的，结果被噪声带偏过
（僵尸堆到 555 个时两边都跑不动，看起来像"官方也 0 成功"）。数据面的指标本身
是随机的，**必须同条件、多轮、并排**看，才有意义。

用法：
    python3 tools/ab.py            # 2 轮 × 120 秒
    python3 tools/ab.py 3 240      # 3 轮 × 240 秒
    python3 tools/ab.py 2 120 NOREQ=1   # 只连不发请求，看 chan 供给

前置：`sh dev/cmp/run.sh` 已经把官方(8083) 和重建版(18084) 都拉起来了。
"""
import os
import re
import subprocess
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(HERE)
RCLIENT = os.path.join(HERE, "rclient.py")

FIELDS = ["成功", "失败", "采纳", "conf", "main", "chan", "中位", "僵尸"]


def parse(text):
    """从 rclient 的输出里抠出指标。"""
    out = {}
    for line in text.splitlines():
        if "请求 成功=" in line:
            m = re.search(r"成功=(\d+) 失败=(\d+) 中位=(\S+) P90=(\S+) 最大=(\S+)", line)
            if m:
                out["成功"], out["失败"], out["中位"] = m.group(1), m.group(2), m.group(3)
        if "采纳(命中md5VerifyKey)=" in line:
            m = re.search(r"=(\d+) 角色 conf=(\d+) main=(\d+) chan=(\d+)", line)
            if m:
                out["采纳"], out["conf"], out["main"], out["chan"] = m.groups()
        if "chan 存活:" in line:
            m = re.search(r"chan 存活: (\S+)", line)
            if m:
                out["存活"] = m.group(1)
        if "僵尸进程" in line:
            m = re.search(r"僵尸进程 (\d+) 条", line)
            if m:
                out["僵尸"] = m.group(1)
    return out


def run(tag, secs, env_extra):
    env = dict(os.environ)
    env.update(env_extra)
    p = subprocess.run([sys.executable, RCLIENT, tag, str(secs)], cwd=ROOT, env=env,
                       stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    return parse(p.stdout)


def side(name, tag, secs, env_extra):
    d = run(tag, secs, env_extra)
    print("  %-6s 成功=%s 失败=%s 采纳=%s conf=%s main=%s chan=%s 中位=%s 存活=%s"
          % (name, d.get("成功", "?"), d.get("失败", "?"), d.get("采纳", "?"),
             d.get("conf", "?"), d.get("main", "?"), d.get("chan", "?"),
             d.get("中位", "?"), d.get("存活", "-")))
    return d


def main():
    rounds = int(sys.argv[1]) if len(sys.argv) > 1 else 2
    secs = int(sys.argv[2]) if len(sys.argv) > 2 else 120
    extra = {}
    for a in sys.argv[3:]:
        if "=" in a:
            k, v = a.split("=", 1)
            extra[k] = v
    print("== A/B：%d 轮 × %d 秒%s" % (rounds, secs, ("  额外环境 " + str(extra)) if extra else ""))
    tot = {"官方": {}, "重建": {}}
    for i in range(rounds):
        print("-- 第 %d 轮" % (i + 1))
        o = side("官方", "abof%d" % i, secs, dict(extra, WEBPORT="8083"))
        r = side("重建", "abrv%d" % i, secs, dict(extra))
        for k in FIELDS:
            for name, d in (("官方", o), ("重建", r)):
                if d.get(k, "").isdigit():
                    s = tot[name]
                    s[k] = s.get(k, 0) + int(d[k])
    print("== 合计（%d 轮）" % rounds)
    for k in ["成功", "失败", "采纳", "conf", "main", "chan"]:
        if k in tot["官方"] or k in tot["重建"]:
            print("  %-4s 官方=%-4s 重建=%-4s" % (k, tot["官方"].get(k, 0), tot["重建"].get(k, 0)))
    return 0


if __name__ == "__main__":
    sys.exit(main())
