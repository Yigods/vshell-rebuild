# vshell-rebuild —— VShell 4.9.3 服务端完整重建版（可二开）

按业务模块重写的 VShell 4.9.3 服务端：与官方 4.9.3 二进制**逐接口/逐字节/逐行为对拍**，
同一套 SQLite schema、同一套 `conf/setting.conf`、客户端生成产物逐字节一致，并补齐真客户端
传输/功能/稳定性验证与 Docker Compose 部署闭环。

- **管理面**：用户、客户端、监听器、隧道、插件、设置、仪表盘、静态前端（内嵌 UI）
- **数据面**：file（ls/getdisk/cat/rm/rmlist/mv/mkdir/touch/modifytime/wget/edit/upload/
  downloadtoserver/downloadtobrowser/getdownloadper/downloadtooss）、terminal=shell/ws、
  screenshot、install、runner 真插件执行、WebSocket 桥
- **传输层**：tcp / ws / wss / kcp / dns / doh / dot / oss（S3 桩验证）；服务端主动拨号
  反连（tcp/ws/kcp，含 ebpf 标记连接与 proxy）
- **隧道**：tcp / udp / socks5（cmd=1 CONNECT、cmd=2 BIND、cmd=3 UDP ASSOCIATE）/ http 代理
- **稳定性**：真实官方客户端全功能矩阵（arm64/amd64）、多客户端并发、断线重连、服务端重启恢复、
  30 分钟浸泡、`-race` 检测
- **部署**：多阶段 Dockerfile（非 root uid 10001）、compose（server + Go TLS 反代 + 卷 +
  healthcheck + 日志轮转）、systemd、备份/恢复/升级说明

## 30 秒上手

```sh
# 1) 编译（容器内 go 1.26）
CGO_ENABLED=0 go build -trimpath -o rv .
# 2) 启动（默认 web 8083；账号/端口/激活码在 conf/setting.conf）
./rv -conf conf -db db/data.db -plugins plugins

# 3) 登录 → 建监听器 → 下载官方客户端载荷并运行
TOKEN=$(curl -s -X POST http://127.0.0.1:8083/api/login \
  -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"qwe123qwe"}' | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')

curl -s -X POST http://127.0.0.1:8083/api/listener/add \
  -H "token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"Remark":"demo","Mode":"tcp","ListenAddr":"0.0.0.0:19060",
       "ConnectAddr":"127.0.0.1:19060","Vkey":"demoVkey12345678","EncryptSalt":"demosalt"}'
curl -s -X POST http://127.0.0.1:8083/api/listener/start -H "token: $TOKEN" \
  -H 'Content-Type: application/json' -d '{"id":1}'

curl -s -H "token: $TOKEN" \
  'http://127.0.0.1:8083/api/download/stageless?arch=linux_arm64&id=1' -o /tmp/core.bin
chmod +x /tmp/core.bin && /tmp/core.bin &

# 4) 查看上线客户端，然后调数据面接口
curl -s -X POST http://127.0.0.1:8083/api/client/list -H "token: $TOKEN" \
  -H 'Content-Type: application/json' -d '{"page":1,"pageSize":20}'
curl -s -X POST http://127.0.0.1:8083/api/file/ls -H "token: $TOKEN" \
  -H 'Content-Type: application/json' -d '{"id":100,"path":"/"}'
```

> 离线环境（握手时官方会查百度 IP 归属地，5s 超时）可加环境变量 `VSSGEO=0` 启动以加速。
> 首次启动会按默认值生成 `conf/setting.conf`（0600）；上线前务改 `web_password`、
> `license`（激活码算法见 `internal/lic` 与 `docs/ROUNDS.md`）、`web_jwt_secret`。

### Docker Compose 一键部署

```sh
./deploy/gen_cert.sh
docker compose -f deploy/docker-compose.yml up -d --build
# 管理面：http://<host>:8083 ；TLS 反代：https://<host>:18443（HTTP 跳转 :18080）
```

详见 [docs/DEPLOY.md](docs/DEPLOY.md)。

## 文档导航

| 文档 | 内容 |
|---|---|
| [docs/ARCH.md](docs/ARCH.md) | 包结构、协议时序/帧格式、隧道流、传输层、模块逆向依据 |
| [docs/API.md](docs/API.md) | 全部 HTTP 路由清单、参数解析口径、错误文案、客户端字段/删除语义 |
| [docs/DEPLOY.md](docs/DEPLOY.md) | 构建/多架构、compose+Go TLS 反代、systemd、uid 10001、备份恢复升级、环境变量、验证命令 |
| [docs/BASELINE.md](docs/BASELINE.md) | 全回归工具项数与基线数字、已知环境抖动白名单 |
| [docs/ROUNDS.md](docs/ROUNDS.md) | 逐轮逆向/对拍/踩坑记录（6200+ 行，保留所有细节与证据） |

## 目录结构

```
main.go                 装配：配置 → 存储 → 授权 → 模块 → 路由 → 优雅退出
schema.sql              SQLite 4 表 DDL（clients/listeners/tunnels/hosts）
conf/setting.conf       默认配置（与官方同名同键）
internal/
  lic model store config httpx dl stats core
  module/{user,client,listener,tunnel,download,runner,setting,dashboard,remote,webui}
_assets/                载荷模板资产（stage/stageless/shellcode/dll 等）
ui/                     前端静态资源（编译时 embed）
plugins/                插件目录（runplugin 上传/执行）
deploy/                 Dockerfile / Dockerfile.proxy / proxy.go / docker-compose.yml / build.sh / vshell.service
tools/                  对拍/回归/真客户端测试工具（见下）
third_party/kcpgo       本地 fork 的 kcp-go（修复 maxPacketSize 截断）
```

## 验证与回归

```sh
# 对拍环境：官方 8083 + 重建 18084，同一 DB 快照
sh /w/dev/cmp/run.sh
cd /w/rebuild
sh tools/run_all.sh --fast     # 快速回归（跳过慢工具）
sh tools/run_all.sh            # 全量回归（约 25+ 分钟）
make ci                # vet+gofmt → go test -race ./... → build rv

# 真客户端全功能矩阵 / 并发 / 重连与重启 / 浸泡 / race
python3 tools/stage2_matrix.py --arch linux_arm64
python3 tools/stage2_matrix.py --arch linux_amd64 --remote vsx
python3 tools/stage2_matrix.py --restart
python3 tools/stage2_matrix.py --soak 1800
python3 tools/reverse_e2e.py        # listen 模式真客户端 + /api/client/add（tcp/ebpf/ws/kcp）
python3 tools/windows_tailscale_test.py --with-oss   # Tailscale Windows 11 真客户端全流程（需配好 ssh windows）
python3 tools/stage2_five_host.py       # 宿主机：5 个不同 hostname 容器并发

# 部署镜像后 e2e / compose TLS 反代检查
docker build -f deploy/Dockerfile -t vshell:4.9.3 .
VSHELL_WEB=http://127.0.0.1:28083 VSHELL_TUN_PORT=28090 python3 tools/docker_e2e.py
python3 tools/compose_check.py --base https://127.0.0.1:18443 --redirect http://127.0.0.1:18080
```

当前基线（第 135 轮，详见 `docs/BASELINE.md`）：
`compare 168/0`、`fuzz 121/0`、`keyshape 246/0`、`idshape 98/0`、`conf_diff 8/0`、
`listener_fields 195/0`、`tunnel_diff 43/0`、`upload_diff 97/0`、`s5udp_diff 42/0`、
`dashboard_fields 217/0`、`tunnel_state 108/0`、`notify_diff 240/0`、`runner_diff 12/0`、
`client_fields 70/0`、`dial_diff 10/0`、`smoke 76/0`、`e2e 117/0`、`multiclient 12/0`、
`ws_e2e 13/0`、`kcp_e2e 13/0`、`dns_e2e 39/0`、`oss_e2e 13/0`、`udp5_quirk 7/0`、
`query_shape 372/0`、`download_q 240/0`、`reverse_e2e 36/0`、`docker_e2e 18/0`。

阶段 2/3/4 的真客户端矩阵、30min soak、race、5 客户端并发、compose 部署复验结果见
`docs/BASELINE.md` 与 `docs/ROUNDS.md` 第 135 轮，摘要：

| 验证 | 结果 |
|---|---|
| 真客户端全功能矩阵（arm64 本机 / amd64 经 vsx） | `stage2_matrix.py` 40/0（各）、`--restart` 47/0 |
| 5 真客户端并发（不同 hostname 容器） | `stage2_five_host.py` 5/0（每客户端多流） |
| 30 分钟浸泡（每轮 ls/edit/cat/shell/disk） | `--soak 1800`：请求 OK=8670 BAD=0；官方客户端每 5 分钟例行重连 5 次（1.3~4.9s 恢复） |
| `-race` 构建 10 分钟浸泡 | 请求 2900/0，`WARNING: DATA RACE` 0 |
| `docker compose up -d --build` + 容器内真客户端 e2e | `docker_e2e.py` 18/0；反代 `compose_check.py` 5/0 |
| `make vet` / `make test`（`go test -race ./...`）/ 三平台 `build.sh` | 全过 |

## 开发与二开

- 单模块改动先跑对应 `tools/*_diff.py` / `tools/*_e2e.py`，再跑 `sh tools/run_all.sh --fast`；
- 协议细节与帧格式见 `docs/ARCH.md`，接口字段/怪癖见 `docs/API.md`；
- 新增接口/行为请同时补 `docs/API.md`/`docs/ROUNDS.md` 与对拍工具；
- 代码入口：`main.go`（路由装配）→ `internal/module/<模块>` → `internal/core`；
- 环境变量开关表见 `docs/DEPLOY.md` 与 `internal/core` 注释。
