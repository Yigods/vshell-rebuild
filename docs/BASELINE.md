# 回归基线（第 135 轮，2026-12-22）

判据：官方 8083 vs 重建 18084 逐字节/逐行为对拍。入口：

    docker exec vs sh -c 'cd /w/rebuild && sh tools/run_all.sh'          # 全量（约 25 分钟）
    docker exec vs sh -c 'cd /w/rebuild && sh tools/run_all.sh --fast'   # 跳过慢的（约 13 分钟）
    docker exec vs sh -c 'cd /w/rebuild && sh tools/run_all.sh upload'   # 按名字过滤

每次跑前都会 `sh /w/dev/cmp/run.sh` 重置两侧 DB（种子 56 clients）。

## 基线数字（必须全部 DIFF=0 / FAIL=0，tunproxy_diff 允许 ≤2）

| 工具 | 项数 | 说明 |
|---|---|---|
| compare.py | 168 | 逐接口对拍 |
| conf_diff.py | 8 | conf 连接（登记） |
| fuzz.py | 121 | 接口 fuzz |
| fuzzx.py | 294 | 类型变体 |
| fuzzall.py | 1274 | 全路由 × 24 类型变体 |
| routes_diff.py | 68 | 路由表/方法 |
| headers_diff.py | 148 | 响应头 |
| keyshape_diff.py | 246 | body 键名大小写/值形状 |
| listener_fields.py | 195 | listener add/edit 字段口径 |
| idshape_diff.py | 98 | id 形状口径 |
| tunnel_diff.py | 43 | 隧道 add/edit/start/stop/del 字段 |
| tunproxy_diff.py | 42 | 隧道端口 socks5/http 代理协议（含 1 条补的天线用例） |
| upload_diff.py | 97 | multipart 上传（file/upload + runner/upload） |
| s5udp_diff.py | 42 | socks5 cmd=3 UDP ASSOCIATE 数据面 |
| query_shape_diff.py | 372 | downloadtobrowser/screenshot/getdownloadper 的 query 形状矩阵 |
| download_q_diff.py | 240 | /api/download/* 的 query 形状矩阵（含 UPX 容差） |
| dashboard_fields_diff.py | 217 | dashboard/info 字段集合+类型+归一值，/api/health* 404 探针 |
| tunnel_state_diff.py | 108 | 隧道绑定地址/RunStatus/dashboard 计数/启停/accept 日志 |
| notify_diff.py | 240 | 上线通知（钉钉/微信）+ IP 归属地查询 + 运行态 Location/Addr |
| udp5_quirk.py | 7 | socks5 udp5 官方 exit 2 quirk + VSQUIRK 开关 |
| runner_diff.py | 12 | runplugin 响应口径矩阵（fakeclient 9 种）+ 真 arm64 客户端真插件 |
| client_fields.py | 70 | client edit/add/conf 字段矩阵 + delfile/delprocess/dellist 远端控制与响应/DB/关 chan 语义（约 5 分钟） |
| role_diff.py | 44 | role 之后字节流校验 |
| dp_fuzz.py | 9 | 数据面 fuzz |
| chan_beat.py | 4 | chan 心跳节奏 |
| dns_diff.py | 35 | dns 监听器 |
| kcp_diff.py | 18 | kcp 虚连接 |
| tcp_http_diff.py | 23 | tcp 上的 HTTP 升级 |
| ws_http_diff.py | 26 | ws 升级层 |
| httpws_diff.py | 19 | HTTP→ws |
| smoke.py | 76 | 重建版冒烟 |
| payloads.py | 174 | 载荷全矩阵逐字节 |
| e2e.py | 117 | 重建版端到端 |
| multiclient.py | 12 | 多客户端 |
| limi_diff.py | 2 | 许可上限（慢 84s） |
| dial_diff.py | 10 | 服务端主动拨号（慢 460s） |
| ws_e2e.py | 13 | ws 真客户端（含 /client/list Addr=127.0.0.1） |
| kcp_e2e.py | 13 | kcp 真客户端（含 Addr=127.0.0.1） |
| dns_e2e.py | 39 | dns/doh/dot 真客户端（各含 Addr=16 位会话 id） |
| oss_e2e.py | 13 | OSS 端到端（S3 桩，含 Addr=127.0.0.1） |
| reverse_e2e.py | 36 | 官方 listen 模式真客户端 + `/api/client/add` 主动连接：tcp / tcp+ebpf 标记 / ws / kcp（含在线、ls、shell、dellist） |
| docker_e2e.py | 18 | docker 部署后全部 |
| go test -race ./... (`make test`) | 10 包 | 单元测试（core/dl/httpx/lic/logx/model/remote/tunnel + main + deploy），含 race（新增 ping 时间戳 RFC3339Nano 规则） |
| stage2_matrix.py | 40 | 真客户端全功能矩阵（arm64 本机 / amd64 经 vsx；含 file/upload/wget/http 隧道/terminal/screenshot/plugin/各类隧道/流量/重连） |
| stage2_matrix.py --restart | 47 | 矩阵 + 服务端重启恢复（含重连等待；重启后需重新 start listener，服务端按官方口径清零运行态；实测客户单自动重连约 3.4s，25s 未自动重连时兜底重启客户端） |
| stage2_five_host.py | 5 | 宿主机 5 个不同 hostname 容器真客户端并发（+ 每客户端 ls/touch 并发流） |
| stage2_matrix.py --soak 1800 | 5 操作/秒 | 30 分钟浸泡：**请求 OK=8670 BAD=0**，客户端每 5 分钟例行重连 5 次（每次 1.3~4.9s 恢复，计入 reconnects），合计 PASS=6 FAIL=0 |
| stage2_matrix.py --base :18085 --soak 600 | 5 操作/秒 | `-race` 构建 10 分钟浸泡：请求 OK=2900 BAD=0，`WARNING: DATA RACE`=0（`--soak 600` 含 5 分钟例行重连一次） |
| docker compose e2e | 18 | `docker compose up -d --build`（server + TLS proxy）+ 容器内真客户端 docker_e2e.py（r135 复跑 18/0） |
| compose_check.py | 5 | TLS 反代：登录/dashboard/客户端在线/走反代 WebSocket 终端回显/HTTP→HTTPS 跳转（`--online` 5/0） |

## 已知白名单（环境抖动，不是回归）

- **官方真客户端每 5 分钟自刷新连接**：main/chan 在约 5m0s 时同时被客户端剪断，5 秒后
  重连（`断档 5.0xx s 后连回来`）；若请求正好跨过剪断瞬间，服务端按官方语义把 EOF 当空响应，
  `edit` 等接口会得到 `code=-1/fail`（与官方一致）。`stage2_matrix.py --soak` 把这 5 秒窗口
  计为 `reconnects`（暂停操作→等重新上线/`ls` 恢复→继续），超时 15s 才算 BAD；其余操作错误一律 BAD。
- 服务端重启（`stage2_matrix.py --restart`）按官方口径把 listener 运行态清零（`Status=false`，
  不会自动重新监听）；重启后要 `POST /api/listener/start {id}` 才会监听端口，官方 linux 客户端随后
  约 3.4s 自动重连。`run_restart` 已补这一步，并加了客户端未自动重连时用同一二进制重启的兜底。
- `/w/dev/cmp/run.sh` 原先只 kill `./rv`，`stage2_matrix.py --restart` 用绝对路径
  `/w/rebuild/rv` 起的服杀不掉，导致下一轮 reset 时旧服继续占用 18084（新服 bind failed 退出），
  出现"客户端不上线/重启恢复失败"的假故障；已改为同时匹配 `/w/rebuild/rv` 并等旧进程退出。
  另外跑 `--restart` 前后要清掉遗留的 `/tmp/stage2_cli_*` 客户端进程（旧客户端会抢占
  被 --restart 重启的 56 行种子里的在线名额）。
- 容器 vs 里残留的旧真客户端会抢占 18084/18085 的"快照 56 客户端"种子资源；跑 soak/race
  前先 `pkill -f '/tmp/stage2_cli'`、`pkill -f '/tmp/cp-ce'`，并用干净 DB 快照重启 race 服务端
  （否则第 100 号客户端可能被旧客户端占用导致新客户端不上线）。
- `stage2_matrix.py --five` 同容器多客户端会因 HostName 相同被官方服务端合并成一行；
  用宿主机侧 `tools/stage2_five_host.py`（5 个不同 `--hostname` 容器）验证。
- compose 里 `VSHELL_TUN_PORT` 必须宿主/容器同号映射（`28090:28090` 或 `38090:38090`）；
  `docker_e2e.py` 的 socks5 用例把 `LocalPort` 与 `Port` 设为同一个 `VSHELL_TUN_PORT`，
  若容器内 28090 没发布而宿主用 38090，会 `port ... open failed`。
- `tunproxy_diff.py`：http 用例在官方侧偶发多 1~2 条（工具里已允许 ≤2；第 128 轮
  已把 http 语义对齐并加了空手重试，正常是 42/0）。
- `listener_fields.py` 的重建侧端口改成 25000 起（原 33000 落在 Linux 临时端口段
  32768-60999，偶发被内核分给本地 TCP 客户端源端口 → `listener ... start error addr
  0.0.0.0:<p> open failed` 的假 DIFF；官方侧 23000 不受影响）。
- `fuzz.py` 的 `load` 字段归一化：dashboard 的 `load` 是 JSON 字符串里再转义一层
  （`"load":"{\"load1\":...}"`），原 `LOAD_RE` 漏了反斜杠导致遮不住宿主机负载采样；
  第 133 轮全量回归时暴露（官方 0.12/0.23/0.25 vs 重建 0.27/0.26/0.26），已修正正则，
  与 `cpu/disk` 一样只比结构不比宿主采样值。
- 官方 sucs 前的 IP 归属地查询（opendata.baidu.com）网络慢时会拖几秒：
  `role_diff.py`、`kcp_diff.py`（kcpprobe）已把等待放宽到 8~10 秒。
- fakeclient 的 `-vkey`/`-host` 有效长度上限 16：超过时两端 conf 都会静默断开
  （握手能过、conf 不落库），写测试时用短随机串（`runner_diff.py` 已按此）。
- `notify_diff.py` 依赖容器 vs 内本地抓包桩：`python3 /tmp/nrawlog.py`（监听 80/443，
  日志 `/tmp/nraw.log`），`/etc/hosts` 把 opendata.baidu.com、oapi.dingtalk.com、
  qyapi.weixin.qq.com 指到 127.0.0.1，证书在 `/tmp/ncert/ca.pem`（`SSL_CERT_FILE` 指向它）。
  容器重启后要重新拉起桩。第 132 轮确认官方通知客户端本身**不校验 TLS 证书**，重建版
  `notifyClient` 已对齐（`InsecureSkipVerify`），因此不依赖 `SSL_CERT_FILE` 也能过。
- 容器 vs 里残留的旧真客户端（如 `/tmp/cp-ce*.bin`）会不断重连本地监听器，触发官方/重建
  的额外 geo 查询和上线通知，导致 `notify_diff` 偶发多出 2 条通知/若干 geo（不是代码问题）。
  跑通知对拍前先 `pkill -f /tmp/cp-ce` 清掉这类遗留客户端。

## 每轮收尾流程

1. 改代码 → `make vet && make test`（`gofmt -l`、`go vet ./...`、`go test -race ./...`）
2. `sh tools/run_all.sh`（或至少相关工具 + 核心回归）
3. `docker build -f deploy/Dockerfile -t vshell:4.9.3-rN .` → 准备一个在线真客户端 + 隧道端口映射 →
   `VSHELL_WEB=... VSHELL_TUN_PORT=... python3 tools/docker_e2e.py`；或
   `docker compose -f deploy/docker-compose.yml up -d --build` + `tools/compose_check.py`。
4. `docs/ROUNDS.md` 追加该轮记录；README 只保留入口与基线摘要。

## 第 135 轮补充

- 非 TCP 连接的对端地址口径（`internal/core/remoteIPOf` + `dnsConn.RemoteAddr`）：
  KCP 上行/反向连接此前只认 `*net.TCPAddr`，`remoteIP` 为空 → `/client/list` 的
  `Addr/Location` 为空；DNS（dns/doh/dot）此前暴露 UDP 源地址 `127.0.0.1`，官方是
  8 字节会话 id 的 16 位小写 hex。已对齐并在 `kcp_e2e`/`dns_e2e`/`oss_e2e`/`reverse_e2e`
  里加了 `Addr` 断言（官方/重建都跑通）。
- `tools/reverse_e2e.py` 加入 `run_all.sh`（36 项）；`tools/tunproxy_diff.py` 允许的
  ≤2 条偶发 DIFF 在 `run_all.sh` 里不再被误判为 ERR（工具本身仍因 DIFF>0 退出 1）。


## 第 136 轮补充：Windows 11 真客户端实机测试（Tailscale）

通过 Tailscale（`100.104.230.76` → Windows 节点 `Yigod` / `100.105.146.79`，Windows 11 Pro
10.0.26200 x64）跑官方 4.9.3 `windows_amd64` 真客户端连 Docker 里的重建服务端（镜像
`vshell:4.9.3-r135`，端口映射 18084 管理面 + 38100-38300 tcp/udp 给监听器/隧道）：

| 项 | 结果 |
|---|---|
| `tcp` 传输（tcp/ws/kcp/dns 四传输全套） | 上线、`/client/list` OsName=windows_amd64、HostName=Yigod、LocalIP=169.254.127.109 |
| 文件功能 | `ls C:\`(48 项)/`D:\`/用户目录、mkdir/touch/edit/cat(中文内容 "WIN_xxx_中文")、mv、modifytime、rmlist、rm 全部成功（`mv` 参数是 `path`+`target`+`to`） |
| `terminal/shell` | code=0 ok（Windows 默认 PowerShell，`echo` 回显走 WS） |
| `ws` 传输 | 上线 + 文件/shell/dellist 全过 |
| `kcp` 传输 | 上线 + 文件/shell/dellist 全过（首次触发 Windows 客户端 5 分钟例行的 chan 重配窗口，重试后通过） |
| `dns` 传输 | 上线（Addr 为 16 位十六进制会话 id，与 linux 一致）+ 文件/shell/dellist 全过（PublicDNS 必须写宿主 Tailscale IP） |
| `oss` 传输 | 上线 + `/client/list` 可读（脚本 `tools/windows_oss_stub.py` 18295 + `--with-oss`） |
| 隧道 | `tcp` 转发回显 `ECHO:TCPWIN`、`socks5 cmd=1 CONNECT` 回显 `ECHO:WIN-S5` 全过（目标为 Windows 侧 Python echo 服务） |
| ebpf 载荷 | Windows 容器内（Docker 无 CAP_BPF/MEMLOCK）同样报 `map create: operation not permitted`，环境权限限制；服务端 `ebpf=true` 标记连接已在反向 listen 客户端上实跑验证 |

工具：`tools/windows_tailscale_test.py`（默认 tcp/ws/kcp/dns + 隧道，`--with-oss`/`--with-doh`
可选 OSS stub / 本地 DoH 中继；`--skip-tunnels` 只跑传输）、`tools/windows_echo.py`、
`tools/windows_oss_stub.py`。注意 Windows 节点设了系统代理（Karing 127.0.0.1:3067），
用 urllib/curl 直连 Tailscale 服务端时需清空 `HTTP_PROXY/HTTPS_PROXY` 或加 `--noproxy`；
`file/ls` 结果字段是小写 `name/isDir/time/mode/size`。

最终复跑（同一脚本，干净服务端）：`windows_tailscale_test.py` **49/0**（tcp/ws/kcp/dns 四传输
各 11 项 + 隧道 5 项）。


## 第 137 轮补充：stage loader 下发协议

- `internal/core/stage.go` 实现 stage loader 40 字节请求（magic + 模板 + 配置槽 +
  XOR 0x99）并挂钩在 TCP/WS 监听握手前；新增 `internal/core/stage_test.go`。
- 与官方 4.9.3 服务端在相同监听器配置下响应逐字节一致（5,105,152 字节）。
- Windows 11 真机实测 stage（`arch=windows_amd64.exe`，监听器 `0.0.0.0:28090` →
  `100.104.230.76:28090`）：约 54.7s 上线，`HostName=Yigod, OsName=windows_amd64,
  Tp=tcp`，`/api/file/ls C:\` 48 项、`/api/terminal/shell` code=0。
- `go test ./internal/core ./internal/dl` 通过。
