#!/bin/sh
# 全量回归：一条命令重置两侧 DB → 逐个对拍/端到端工具跑一遍 → 汇总。
#
# 用法（容器内，/w/rebuild 下）:
#   sh tools/run_all.sh                    # 全部（含慢的 + 真客户端 e2e）
#   sh tools/run_all.sh --fast             # 跳过慢的（limi_diff/dial_diff/ws/kcp/dns/oss_e2e）
#   sh tools/run_all.sh upload s5udp       # 只跑名字含这些子串的工具
#   RUN_SH=/path/run.sh sh tools/run_all.sh
#
# 判据：最后一个汇总行里的 DIFF=n / FAIL=n 必须为 0；tunproxy_diff 因 http 用例固有
# 抖动允许 <=2（见 README 第 116 轮起记录）。有失败退出码 1。
set -u
cd "$(dirname "$0")/.." || exit 1
RUN=${RUN_SH:-/w/dev/cmp/run.sh}
PY=${PYTHON:-python3}
RESET_WAIT=${RESET_WAIT:-2}
FAST=0
ONLY=""
for a in "$@"; do
  if [ "$a" = "--fast" ]; then FAST=1; else ONLY="$ONLY $a"; fi
done

# 工具表：名字 | 允许 DIFF 数 | 超时秒 | 是否慢
TOOLS='compare.py 0 1800 0
tools/conf_diff.py 0 900 0
tools/fuzz.py 0 1800 0
tools/fuzzx.py 0 1800 0
tools/fuzzall.py 0 2400 0
tools/routes_diff.py 0 600 0
tools/headers_diff.py 0 600 0
tools/keyshape_diff.py 0 1800 0
tools/listener_fields.py 0 1800 0
tools/idshape_diff.py 0 1800 0
tools/tunnel_diff.py 0 1200 0
tools/tunproxy_diff.py 2 1800 0
tools/upload_diff.py 0 1800 0
tools/s5udp_diff.py 0 1800 0
tools/query_shape_diff.py 0 1200 0
tools/download_q_diff.py 0 2400 0
tools/role_diff.py 0 1200 0
tools/dp_fuzz.py 0 1200 0
tools/chan_beat.py 0 600 0
tools/dns_diff.py 0 900 0
tools/kcp_diff.py 0 1200 0
tools/tcp_http_diff.py 0 900 0
tools/ws_http_diff.py 0 900 0
tools/httpws_diff.py 0 900 0
tools/smoke.py 0 1200 0
tools/payloads.py 0 1800 0
tools/e2e.py 0 1800 0
tools/multiclient.py 0 900 0
tools/limi_diff.py 0 900 1
tools/dial_diff.py 0 1800 1
tools/ws_e2e.py 0 1200 1
tools/kcp_e2e.py 0 1200 1
tools/dns_e2e.py 0 1800 1
tools/oss_e2e.py 0 1800 1
tools/dashboard_fields_diff.py 0 1800 0
tools/tunnel_state_diff.py 0 1200 0
tools/notify_diff.py 0 900 0
tools/udp5_quirk.py 0 600 0
tools/runner_diff.py 0 600 0
tools/client_fields.py 0 1800 0
tools/reverse_e2e.py 0 900 0'

reset() {
  sh "$RUN" >/dev/null 2>&1
  sleep "$RESET_WAIT"
}

FAILF=/tmp/run_all.failed.$$
NPASS=0; NFAIL=0; NRUN=0
: > "$FAILF"
echo "== run_all $(date '+%F %T')  fast=$FAST  only=${ONLY:-all}"
printf '%s\n' "$TOOLS" | while read -r name allow tmo slow; do
  [ -z "$name" ] && continue
  if [ "$FAST" = 1 ] && [ "$slow" = 1 ]; then continue; fi
  if [ -n "$ONLY" ]; then
    hit=0
    for sub in $ONLY; do
      case "$name" in *"$sub"*) hit=1 ;; esac
    done
    [ "$hit" = 0 ] && continue
  fi
  reset
  t0=$(date +%s)
  out=$(timeout "$tmo" $PY -u "$name" 2>&1)
  rc=$?
  el=$(( $(date +%s) - t0 ))
  last=$(printf '%s\n' "$out" | grep -E "合计|SAME=|PASS=|DIFF=" | tail -1)
  d=$(printf '%s\n' "$last" | sed -n 's/.*DIFF=\([0-9][0-9]*\).*/\1/p')
  [ -z "$d" ] && d=$(printf '%s\n' "$last" | sed -n 's/.*FAIL=\([0-9][0-9]*\).*/\1/p')
  # 工具脚本发现任何差异都会 exit 1；白名单允许的 DIFF<=allow 仍算 OK
  # （tunproxy_diff 的 http 用例偶发官方多 1~2 条，允许 2）。没有汇总行/超时才 ERR。
  if [ -z "$d" ]; then
    st="ERR "
  elif [ "$d" -le "$allow" ]; then
    st="OK  "
  else
    st="DIFF"
  fi
  printf '%s %-26s %5ss  %s\n' "$st" "$name" "$el" "$last"
  if [ "$st" != "OK  " ]; then
    printf '%s\n' "$out" | tail -24 | sed 's/^/      /'
    printf '%s\n' "$name" >> "$FAILF"
  fi
done
if [ -s "$FAILF" ]; then
  echo "== 失败: $(tr '\n' ' ' < "$FAILF")"
  rm -f "$FAILF"
  exit 1
fi
rm -f "$FAILF"
echo "== 全部通过 $(date '+%F %T')"
