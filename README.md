# vshell-rebuild

**VShell 4.9.3 服务端完整逆向重建版（Go，可二次开发）**

[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](go.mod)
[![Docker](https://img.shields.io/badge/Docker-Compose-2496ED?logo=docker&logoColor=white)](deploy/docker-compose.yml)
[![Tests](https://img.shields.io/badge/regression-DIFF%3D0-2ea44f)](docs/BASELINE.md)
[![Windows](https://img.shields.io/badge/Windows%2011%20client-49%2F0-0078D4?logo=windows&logoColor=white)](docs/ROUNDS.md)

> **仅限合法授权使用**：本项目用于安全研究、协议逆向学习及已获授权的自有系统测试。请勿用于任何未授权的访问或攻击行为；使用前请确认你拥有 VShell 原厂软件及相关素材的合法授权。详情见 [合法使用与第三方素材说明](#合法使用与第三方素材说明)。

**English** — A Go rebuild of the VShell 4.9.3 server, compatible with the official release at the wire-protocol, HTTP API, configuration and payload-generation levels. It ships with a complete transport matrix (TCP/WS/WSS/KCP/DNS/DoH/DoT/OSS), real official-client regression suites, Docker Compose deployment, reverse-engineering documentation and Windows 11 / Linux validation.

---

## 项目简介

`vshell-rebuild` 按业务模块完整重建了 VShell 4.9.3 服务端：与官方 4.9.3 二进制进行**逐接口、逐字节、逐行为对拍**，沿用同一套 SQLite schema、同一份 `conf/setting.conf` 配置模型，客户端生成产物与官方一致；并补齐了真客户端传输矩阵、文件/终端/隧道/插件、并发重连、长时间浸泡、`-race` 检测以及 Docker 部署闭环。

它适合以下场景：

- 学习一个真实 C2/远程管理平台的**协议设计、传输层封装与前后端交互**；
- 在自有授权环境中复现、研究或审计 VShell 4.9.3 服务端行为；
- 基于清晰分层的 Go 源码做协议兼容性二次开发；
- 用现成的对拍工具与真客户端回归套件验证改动。

## 核心特性

| 模块 | 能力 |
|---|---|
| **管理面** | 登录鉴权（JWT + Basic Auth）、用户、客户端、监听器、隧道、插件、系统设置、仪表盘、内嵌 Web UI |
| **数据面** | 文件管理（ls/disk/cat/rm/rmlist/mv/mkdir/touch/modifytime/wget/edit/upload/download/OSS 中转）、终端（shell / ws）、截图、安装、插件上传与执行（runner）、WebSocket 桥 |
| **传输层** | `tcp` / `ws` / `wss` / `kcp` / `dns` / `doh` / `dot` / `oss`；支持服务端主动拨号反连（tcp/ws/kcp，含 ebpf 标记连接与 proxy） |
| **隧道** | `tcp` / `udp` / `socks5`（CONNECT / BIND / UDP ASSOCIATE）/ HTTP 代理 |
| **载荷生成** | 基于 `_assets` 模板生成 stage / stageless / shellcode / DLL 等载荷，按 arch 与配置改写，产物与官方对齐；支持 stage/shellcode 地址校验（host/port 格式、32B 上限）、shellcode `.c/.raw.txt` 文本模板替换、dns/doh/dot 配置槽映射、UPX 压缩与完整指纹擦除（魔数/节名/横幅）、OSS VIP 门槛；插件运行支持 Windows Donut 内存加载载荷（exe/dll/net、amd64/i386）；服务端支持 stage loader 下发协议（magic 请求 → shellcode/stageless 模板 + 配置槽 + XOR 0x99）以及 tcp/ws 监听器端口上的 `GET /?a=&h=&t=&p=&encode=&stage=`、`GET /?key=`、`/slt /slw /slk /swt /sww /swk` 下载/脚本分支 |
| **部署** | 多阶段 Dockerfile（非 root uid 10001）、Compose（服务端 + Go TLS 反代 + 健康检查 + 日志轮转 + 命名卷）、systemd、备份/恢复/升级 |
| **质量保障** | 30+ 差分对拍/回归工具、真官方客户端全功能矩阵、多客户端并发、断线重连、重启恢复、30 分钟浸泡、`-race` 检测、Windows 11 实机测试 |

### 架构一览

```mermaid
flowchart LR
    UI["Web UI / 运维 API"] --> HTTP["HTTP API + WebSocket"]
    C["官方客户端<br/>tcp / ws / kcp / dns / doh / dot / oss"] --> CORE["协议与传输核心<br/>internal/core"]
    HTTP --> MOD["业务模块<br/>client / listener / tunnel / file / runner / ..."]
    MOD --> DB[("SQLite<br/>schema.sql")]
    CORE --> DB
    MOD --> ASSETS["_assets / own_assets 载荷模板"]
    MOD --> PLUG["plugins 插件目录"]
    MOD -- "反连 / 隧道流量" --> C
```

协议帧格式、握手流程、角色模型、开流时序和模块逆向依据见 [docs/ARCH.md](docs/ARCH.md)；全部 HTTP 路由与参数口径见 [docs/API.md](docs/API.md)。

## 快速开始

### 前置条件

- **Go 1.26+**（`go.mod` 要求 1.26.2）；`CGO_ENABLED=0` 即可构建（SQLite 使用纯 Go 驱动）
- 仓库中的 `_assets/` 载荷模板目录（约 440 MB，**默认必须保留**；也可改用 `own_assets/` 或 `-assets` 指定目录，但至少要有一份模板，否则载荷下载接口会报模板缺失）
- 可选：Docker 24+ / Docker Compose v2；Python 3（运行回归与测试工具）

### 方式一：本机编译运行

```sh
# 1) 编译（等价于 make build，会注入版本号）
make build            # 产物：./rv

# 2) 启动。仓库自带的 conf/setting.conf 开发端口为 18084，
#    这里用 -port 8083 覆盖；去掉 -port 则访问 http://127.0.0.1:18084
./rv -conf conf -db db/data.db -plugins plugins -port 8083 &

# 3) 登录并获取 token（默认账号 admin / qwe123qwe，上线前务必修改）
BASE=http://127.0.0.1:8083
TOKEN=$(curl -s -X POST "$BASE/api/login" \
  -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"qwe123qwe"}' \
  | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')

# 4) 新建并启动一个 TCP 监听器（对外地址填客户端可达的地址）
curl -s -X POST "$BASE/api/listener/add" \
  -H "token: $TOKEN" -H 'Content-Type: application/json' \
  -d '{"Remark":"demo","Mode":"tcp","ListenAddr":"0.0.0.0:19060",
       "ConnectAddr":"127.0.0.1:19060","Vkey":"demoVkey12345678","EncryptSalt":"demosalt"}'
curl -s -X POST "$BASE/api/listener/start" \
  -H "token: $TOKEN" -H 'Content-Type: application/json' -d '{"id":1}'

# 5) 下载对应平台的官方格式载荷并运行（arch 示例：linux_amd64 / linux_arm64 / windows_amd64.exe）
curl -s -H "token: $TOKEN" \
  "$BASE/api/download/stageless?arch=linux_amd64&id=1" -o /tmp/core.bin
chmod +x /tmp/core.bin && /tmp/core.bin &

# 6) 查看上线客户端并调用数据面接口
curl -s -X POST "$BASE/api/client/list" \
  -H "token: $TOKEN" -H 'Content-Type: application/json' -d '{"page":1,"pageSize":20}'
curl -s -X POST "$BASE/api/file/ls" \
  -H "token: $TOKEN" -H 'Content-Type: application/json' -d '{"id":1,"path":"/"}'
```

> **提示**
> - 离线/内网环境可加 `VSSGEO=0` 关闭握手时的公网 IP 归属地查询（否则每次握手会等 5 秒超时）。
> - 首次启动若配置文件不存在，会按默认值生成 `conf/setting.conf`（权限 0600），默认端口 `8083`、账号 `admin/qwe123qwe`。
> - **上线前必须修改** `web_password`、`web_jwt_secret`、`license` 以及默认监听端口；`pprof`（默认 `0.0.0.0:9998`）不要暴露到公网。
> - 仓库里的 [conf/setting.conf](conf/setting.conf) 是开发/演示配置（`web_port=18084`），请勿直接用于生产。

### 方式二：Docker Compose 一键部署（推荐）

```sh
# 生成自签证书（生产请替换为正式证书）
./deploy/gen_cert.sh

# 构建并启动 vshell + Go TLS 反向代理（含 healthcheck/日志轮转/命名卷）
docker compose -f deploy/docker-compose.yml up -d --build
docker compose -f deploy/docker-compose.yml ps
```

- 管理面 HTTP：`http://<host>:8083`（`VSHELL_PORT` 可修改宿主机端口）
- TLS 反代：`https://<host>:18443`（`VSHELL_TLS_PORT`）
- HTTP→HTTPS 跳转：`:18080`（`VSHELL_REDIRECT_PORT`）
- 首次启动在命名卷 `vshell-conf` 中生成默认配置（`8083`、`admin/qwe123qwe`）；**请立即修改** `web_password`、`web_jwt_secret`、`license`
- 容器以 uid `10001` 运行；`_assets` 已打入镜像；pprof 仅在容器网络 `expose`，不映射宿主

也可手工构建/运行：

```sh
docker build -f deploy/Dockerfile -t vshell:4.9.3 .
docker run -d --name vshell -p 8083:8083 \
  -v vshell-db:/app/db -v vshell-conf:/app/conf \
  -e VSSGEO=0 -e TZ=Asia/Shanghai vshell:4.9.3
```

更多构建参数、多架构打包、systemd、备份恢复升级、环境变量与镜像源说明请见 [docs/DEPLOY.md](docs/DEPLOY.md)。

## 目录结构

```text
.
├── main.go                  # 程序装配：配置 → 存储 → 授权 → 模块 → 路由 → 优雅退出
├── schema.sql               # SQLite 表结构（clients / listeners / tunnels / hosts）
├── conf/setting.conf        # 配置样例（与官方同名同键；开发端口 18084）
├── internal/
│   ├── config lic model store httpx dl stats core   # 基础设施、协议与传输核心
│   └── module/              # 业务模块：user client listener tunnel download runner setting dashboard remote webui ...
├── _assets/                 # 官方 4.9.3 载荷模板资产（stage/stageless/shellcode/dll 等，默认）
├── agent/                   # 可选载荷模板源码与构建脚本（MIT，可重建 own_assets/，见 OWN_PAYLOAD.md）
├── ui/                      # 内嵌前端静态资源（编译时 embed）
├── plugins/                 # 插件上传/执行目录
├── deploy/                  # Dockerfile、Go TLS 反代、docker-compose.yml、build.sh、systemd 服务
├── tools/                   # 差分对拍、回归、真客户端/Windows 实机测试与调试工具
├── third_party/kcpgo/       # 本地 fork 的 kcp-go（修正 maxPacketSize 截断）
└── docs/                    # 架构/协议、API、部署、回归基线、逐轮开发记录
```

## 文档导航

| 文档 | 内容 |
|---|---|
| [docs/ARCH.md](docs/ARCH.md) | 包结构、协议帧格式、握手/角色/开流时序、隧道与文件协议线上格式、模块逆向依据 |
| [docs/API.md](docs/API.md) | 全部 HTTP 路由清单、参数解析口径、错误文案、客户端字段与删除语义 |
| [docs/DEPLOY.md](docs/DEPLOY.md) | 构建与多架构、Compose + TLS 反代、systemd、uid 10001、备份恢复升级、配置/环境变量全表、镜像源 |
| [docs/BASELINE.md](docs/BASELINE.md) | 全回归工具项数与基线、已知环境抖动白名单、真客户端/浸泡/race 结果 |
| [docs/ROUNDS.md](docs/ROUNDS.md) | 逐轮逆向、对拍、踩坑与证据记录（6400+ 行） |
| [OWN_PAYLOAD.md](OWN_PAYLOAD.md) | 用 `agent/` 源码重建 91 个载荷模板（`own_assets/`）及各载荷底层机制 |
| [agent/README.md](agent/README.md) | 载荷源码（Go agent / Stage / RDI loader / Shellcode / 构建脚本）说明 |
| [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) | 第三方组件、UPX、原厂素材与许可提示 |

## 验证与回归

项目保留了从逆向阶段沉淀下来的完整回归体系，工具位于 `tools/`。

### 差分对拍与回归

```sh
# 方式 A：已有对拍环境（官方 8083 + 重建 18084，同一 DB 快照）
sh tools/run_all.sh --fast     # 快速回归
sh tools/run_all.sh            # 全量回归（约 25+ 分钟）

# 方式 B：本机检查
make ci                        # gofmt+vet → go test -race ./... → build rv
```

> 多数对拍工具默认面向容器内 `/w/dev/cmp/run.sh` 对拍环境，可通过环境变量覆盖路径；没有官方二进制时，可参考 `tools/docker_e2e.py`、`tools/stage2_matrix.py`、`tools/windows_tailscale_test.py` 等独立测试脚本。

当前基线（第 135/136 轮，完整数字见 [docs/BASELINE.md](docs/BASELINE.md)）：

| 验证项 | 结果 |
|---|---|
| 快速回归（30+ 工具，接口/字段/序列化/配置/仪表盘等多维对拍） | 全部 `DIFF=0 / FAIL=0`（`tunproxy_diff` 允许环境抖动 ≤2） |
| 真官方客户端全功能矩阵（Linux arm64 / amd64） | `stage2_matrix.py` 40/0（各）；`--restart` 47/0；五容器并发 5/0 |
| 30 分钟真客户端浸泡 | 请求 OK=8670 / BAD=0；官方客户端每 5 分钟例行重连可自动恢复 |
| 10 分钟 `-race` 浸泡 | 请求 OK=2900 / BAD=0；`DATA RACE` 0 |
| Docker Compose 部署 + 真客户端 e2e | `docker_e2e.py` 18/0；TLS 反代 `compose_check.py` 5/0 |
| Windows 11 真客户端（Tailscale 远程实机，官方 windows_amd64） | `windows_tailscale_test.py` 49/0：tcp/ws/kcp/dns 四传输 + 文件/shell + tcp/socks5 隧道；OSS 已用本地 S3 桩验证上线 |

### 常用专项测试

```sh
# 真客户端全功能矩阵 / 重连重启 / 浸泡
python3 tools/stage2_matrix.py --arch linux_arm64
python3 tools/stage2_matrix.py --arch linux_amd64 --remote vsx
python3 tools/stage2_matrix.py --restart
python3 tools/stage2_matrix.py --soak 1800

# 服务端主动反连（listen 模式 + /api/client/add：tcp/ebpf/ws/kcp）
python3 tools/reverse_e2e.py

# 协议传输 e2e（ws / kcp / dns / oss / udp5 等）
python3 tools/ws_e2e.py
python3 tools/kcp_e2e.py
python3 tools/dns_e2e.py
python3 tools/oss_e2e.py

# Windows 11 真客户端（通过 Tailscale + ssh windows；支持 --with-oss / --skip-tunnels）
python3 tools/windows_tailscale_test.py --with-oss

# 部署后验证（先按 docs/DEPLOY.md 启动 compose 或容器）
VSHELL_WEB=http://127.0.0.1:28083 VSHELL_TUN_PORT=28090 python3 tools/docker_e2e.py
python3 tools/compose_check.py --base https://127.0.0.1:18443 --redirect http://127.0.0.1:18080
```

### Windows 11 实机测试

`tools/windows_tailscale_test.py` 会通过 Tailscale（默认 SSH 别名 `windows`）在真实 Windows 11 x64 上运行官方 `windows_amd64` 客户端，覆盖：

- 传输上线：`tcp` / `ws` / `kcp` / `dns`（可选 `oss`）
- 文件操作：`C:\` 列目录、mkdir / touch / edit / cat（含中文）/ mv / modifytime / rmlist
- 终端命令、`/api/client/dellist` 清理
- 隧道：TCP 端口转发回显、SOCKS5 CONNECT 回显
- 配套脚本：`tools/windows_echo.py`（Windows 侧回显服务）、`tools/windows_oss_stub.py`（本地 S3 桩）

运行前请确认目标 Windows 主机已加入同一 Tailscale tailnet、配置好 SSH 免密，且系统代理不会拦截对服务端的直连（必要时清空 `HTTP_PROXY/HTTPS_PROXY` 或加 `--noproxy`）。参数见脚本 `--help`。

## 二次开发指南

- **改动流程**：单模块改动 → 跑对应 `tools/*_diff.py` / `tools/*_e2e.py` → 跑 `sh tools/run_all.sh --fast` → 必要时全量回归 + 真客户端矩阵。
- **代码入口**：`main.go`（启动/路由装配）→ `internal/module/<模块>` → `internal/core`（协议与传输）。
- **协议细节**：帧格式、握手、`main/chan` 存活模型、开流时序都在 [docs/ARCH.md](docs/ARCH.md)，字段怪癖在 [docs/API.md](docs/API.md)；改代码前建议先读对应章节。
- **新增行为**：同时补充 `docs/API.md` / `docs/ROUNDS.md` 和对拍工具，避免偏离官方行为。
- **运行时开关**：`VSSGEO`、`VSWAIT`、`VSOPENWAIT`、`VSRESPTIMEOUT`、`VSTUNWAITBUSY`、`VSPREOPEN`、`VSREQTIMEOUT`、`VSQUIRK`、`VSHELL_ASSETS`、`VSLOGROTATE_MB` 等见 [docs/DEPLOY.md](docs/DEPLOY.md)。高延迟/转发链路（如 Tailscale DERP）已默认放宽握手、开流、请求与 chan 复用超时。
- **载荷模板目录**：`-assets <dir>`（命令行）→ `VSHELL_ASSETS`（环境变量，初始化默认值）→ `own_assets/`（存在 `stageless/` 时自动识别）→ `_assets/`（默认官方提取模板）。`agent/` 源码可按 [OWN_PAYLOAD.md](OWN_PAYLOAD.md) 生成 `own_assets/`；注意服务端与测试默认使用官方 `_assets/`，自建模板未改变对拍基线。

## 已知限制

- 截图功能在无 X11 的容器中，官方客户端会返回 `ERROR, null data`（协议链路已由 fakeclient e2e 覆盖）。
- 官方 `linux_arm64` 客户端自身存在 `memfd_create` syscall 号硬编码（x86_64 的 319），导致插件执行透传失败；`linux_amd64` 正常。
- eBPF 传输/反连依赖内核 `CAP_BPF` 与足够的 `MEMLOCK`；普通 Docker 容器可能报 `map create: operation not permitted`，需在特权/宿主机环境运行。
- DoH/DoT 需要可用的 HTTPS/DNS-over-TLS 中继或公网域名解析环境；回归环境使用本地中继桩验证。
- 官方 SOCKS5 `cmd=2 BIND` 不回包并保持连接；`cmd=3 UDP ASSOCIATE` 数据面协议见 `docs/ROUNDS.md` 第 127 轮。
- 对拍工具中的部分路径默认为容器内约定（如 `/w/dev/cmp/run.sh`、`/w/rebuild`），可按 `docs/BASELINE.md` 与环境变量调整。

## 合法使用与第三方素材说明

- 本项目仅面向**合法授权的安全研究、协议逆向学习与自有系统运维测试**；使用者应自行确保对目标系统拥有明确授权，并遵守所在地法律法规。
- 本仓库**未附带独立开源许可证**；代码与文档的对外使用范围请以仓库所有者说明为准。
- `third_party/kcpgo/` 基于 MIT 许可的 kcp-go 修改；`tools/bin/upx-*` 遵循 UPX 的 GPL v2+ 许可；Go 依赖见 `go.mod`/`go.sum`。
- `agent/` 与 `OWN_PAYLOAD.md` 来自 `xiaoliuhua2/vshell`（MIT，见 `agent/LICENSE`）；Windows 插件 Donut 生成参考 `Binject/go-donut`（BSD-3-Clause），详见 `THIRD_PARTY_NOTICES.md`。
- `_assets/` 与 `ui/` 来自 VShell 4.9.3 发行包，仅用于兼容性重建与已授权环境；**对外分发或商用前请自行确认对原厂素材的合法授权**。详见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。

## 致谢

- `xtaci/kcp-go`、`modernc.org/sqlite`、`golang.org/x/net`、`golang.org/x/sys` 等开源项目
- 所有参与协议分析、对拍测试与实机验证的工具与文档记录
