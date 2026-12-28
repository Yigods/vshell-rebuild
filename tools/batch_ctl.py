#!/usr/bin/env python3
"""batch_ctl.py — VShell 多主机批量控制命令行工具。

只面向已授权的受控主机与实验环境。服务端要求显式确认，并会拒绝明显的
DDoS/泛洪类命令（hping3 / slowloris / --flood 等）；本工具不提供任何攻击能力。

示例：
  # 列出主机
  python3 tools/batch_ctl.py --base http://127.0.0.1:8083 -u admin -p qwe123qwe list

  # 在指定主机并发执行命令（必须加 --yes 或交互确认）
  python3 tools/batch_ctl.py --base http://127.0.0.1:8083 -u admin -p qwe123qwe \\
      exec --id 3 --id 4 --command "hostname" --timeout 60 --concurrency 8 --yes

  # 按系统/备注筛选在线主机执行
  python3 tools/batch_ctl.py ... exec --os windows --remark lab --command "whoami" --yes
"""
import argparse
import getpass
import json
import os
import sys
import urllib.error
import urllib.request


def request(base, path, body=None, token=None, timeout=700):
    url = base.rstrip('/') + path
    headers = {'Content-Type': 'application/json'}
    if token:
        headers['token'] = token
    data = None if body is None else json.dumps(body, ensure_ascii=False).encode('utf-8')
    req = urllib.request.Request(url, data=data, headers=headers, method='POST' if data is not None else 'GET')
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read()
    except urllib.error.HTTPError as e:
        raw = e.read()
        if e.code == 401:
            raise RuntimeError('未登录或 token 已过期')
    except Exception as e:
        raise RuntimeError('请求失败: %s' % e)
    try:
        data = json.loads(raw or b'{}')
    except Exception:
        raise RuntimeError('响应解析失败: %r' % raw[:160])
    if data.get('code') == 401:
        raise RuntimeError('未登录或 token 已过期')
    if data.get('code') != 0:
        raise RuntimeError(data.get('message') or '请求失败')
    return data.get('result')


def login(base, user, password, timeout=30):
    return request(base, '/api/login', {'username': user, 'password': password}, timeout=timeout)['token']


def get_token(args):
    tok = args.token or os.environ.get('VSHELL_TOKEN')
    if tok:
        return tok
    password = args.password or os.environ.get('VSHELL_PASSWORD')
    if password is None:
        if sys.stdin.isatty():
            password = getpass.getpass('VShell 密码: ')
        else:
            raise SystemExit('需要 --password、VSHELL_PASSWORD 或 VSHELL_TOKEN')
    return login(args.base, args.user, password)


def cmd_list(args):
    tok = get_token(args)
    res = request(args.base, '/api/batch/clients', {'search': args.search or '', 'os': args.os or ''}, tok)
    items = res.get('items') or []
    if args.online_only:
        items = [h for h in items if h.get('online')]
    if args.json:
        print(json.dumps(items, ensure_ascii=False, indent=2))
        return 0
    print('%-4s %-18s %-16s %-8s %-8s %-20s %s' % ('ID', '主机名', '系统', '在线', '通道', '地址', '备注'))
    for h in items:
        print('%-4s %-18s %-16s %-8s %-8s %-20s %s' % (
            h.get('id', ''), h.get('hostname', '')[:18], h.get('os', '')[:16],
            '在线' if h.get('online') else '离线', '就绪' if h.get('has_chan') else '无',
            (h.get('addr') or '')[:20], (h.get('remark') or '')[:40]))
    online = sum(1 for h in items if h.get('online'))
    print('\n共 %d 台，在线 %d 台' % (len(items), online))
    return 0


def cmd_exec(args):
    tok = get_token(args)
    body = {
        'command': args.command,
        'timeout': args.timeout,
        'concurrency': args.concurrency,
        'confirm': bool(args.yes),
        'shell': args.shell,
    }
    if args.id:
        body['ids'] = args.id
    else:
        filt = {}
        if args.os:
            filt['os'] = args.os
        if args.remark:
            filt['remark'] = args.remark
        if args.host:
            filt['host'] = args.host
        if args.search:
            filt['search'] = args.search
        if args.include_offline:
            filt['includeOffline'] = True
        if not filt:
            raise SystemExit('请指定 --id，或至少一个筛选条件（--os/--remark/--host/--search）')
        body['filter'] = filt
    if not args.yes:
        print('即将在选中的主机上执行以下命令：\n  %s' % args.command)
        ans = input('输入 yes 确认执行: ').strip().lower() if sys.stdin.isatty() else ''
        if ans != 'yes':
            print('已取消')
            return 2
        body['confirm'] = True
    try:
        res = request(args.base, '/api/batch/exec', body, tok, timeout=max(60, args.timeout + 60))
    except Exception as e:
        print('错误: %s' % e, file=sys.stderr)
        return 1
    if args.json:
        print(json.dumps(res, ensure_ascii=False, indent=2))
    else:
        print('任务 %s | 总数 %d 成功 %d 失败 %d 超时 %d 离线 %d | %dms' % (
            res.get('task_id'), res.get('total'), res.get('success'), res.get('failed'),
            res.get('timeout'), res.get('offline'), res.get('elapsed_ms')))
        for r in res.get('results') or []:
            status = r.get('status')
            mark = {'success': 'OK', 'failed': 'FAIL', 'timeout': 'TIMEOUT', 'offline': 'OFFLINE',
                    'no_chan': 'NO_CHAN', 'not_found': 'NOT_FOUND'}.get(status, status)
            extra = []
            if r.get('exit_code') is not None:
                extra.append('exit=%s' % r.get('exit_code'))
            extra.append('%sms' % r.get('elapsed_ms'))
            if r.get('truncated'):
                extra.append('truncated')
            print('\n[%s] #%s %s (%s) %s' % (
                mark, r.get('client_id'), r.get('hostname') or '-', r.get('os') or '-', ' '.join(extra)))
            if r.get('error'):
                print('  error: %s' % r.get('error'))
            out = (r.get('output') or '').rstrip()
            if out:
                for line in out.splitlines():
                    print('  | ' + line)
    bad = (res.get('failed') or 0) + (res.get('timeout') or 0) + (res.get('offline') or 0)
    return 0 if bad == 0 else 1


def main():
    ap = argparse.ArgumentParser(description='VShell 多主机批量控制（仅限已授权主机；拒绝 DDoS/泛洪命令）')
    ap.add_argument('--base', default=os.environ.get('VSHELL_BASE', 'http://127.0.0.1:8083'), help='服务端地址')
    ap.add_argument('-u', '--user', default=os.environ.get('VSHELL_USER', 'admin'), help='管理端用户名')
    ap.add_argument('-p', '--password', default=None, help='管理端密码（或 VSHELL_PASSWORD）')
    ap.add_argument('--token', default=None, help='已有 JWT（或 VSHELL_TOKEN）')
    sub = ap.add_subparsers(dest='cmd', required=True)

    p_list = sub.add_parser('list', help='列出可用于批量控制的主机')
    p_list.add_argument('--search', default='', help='搜索关键字')
    p_list.add_argument('--os', default='', help='按系统过滤：windows/linux/darwin')
    p_list.add_argument('--online-only', action='store_true', help='只显示在线主机')
    p_list.add_argument('--json', action='store_true', help='输出 JSON')
    p_list.set_defaults(func=cmd_list)

    p_exec = sub.add_parser('exec', help='在选中主机上并发执行命令')
    p_exec.add_argument('--id', type=int, action='append', default=[], help='目标客户端 Id，可重复')
    p_exec.add_argument('--os', default='', help='按系统筛选（需配合 --id 之外的条件）')
    p_exec.add_argument('--remark', default='', help='按备注子串筛选')
    p_exec.add_argument('--host', default='', help='按主机名子串筛选')
    p_exec.add_argument('--search', default='', help='按主机名/备注/地址/用户搜索筛选')
    p_exec.add_argument('--include-offline', action='store_true', help='筛选时把离线主机也列出（离线会被跳过）')
    p_exec.add_argument('-c', '--command', required=True, help='要执行的命令（拒绝 DDoS/泛洪类命令）')
    p_exec.add_argument('--timeout', type=int, default=60, help='每台超时秒数（1-600，默认 60）')
    p_exec.add_argument('--concurrency', type=int, default=8, help='并发数（1-32，默认 8）')
    p_exec.add_argument('--shell', default='auto', choices=['auto', 'windows', 'posix'], help='Shell 包装方式')
    p_exec.add_argument('--yes', action='store_true', help='跳过交互确认（API 仍要求 confirm=true）')
    p_exec.add_argument('--json', action='store_true', help='输出 JSON')
    p_exec.set_defaults(func=cmd_exec)

    args = ap.parse_args()
    try:
        sys.exit(args.func(args))
    except KeyboardInterrupt:
        print('\n已中断', file=sys.stderr)
        sys.exit(130)


if __name__ == '__main__':
    main()
