# 部署与运维（DEPLOY）

## 1. 构建

```sh
# 本机（Go 1.26+）
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o rv .
make ci          # 一键：gofmt+vet → go test -race ./... → build rv
# 交叉编译多架构 / 打包 dist/
./deploy/build.sh linux/amd64 linux/arm64 darwin/arm64 windows/amd64
PACK=1 ./deploy/build.sh linux/amd64 linux/arm64
# 回归二进制（race）
CGO_ENABLED=1 go build -race -o rv-race .
```

产物只依赖 `conf/setting.conf`、`db/data.db`、`_assets/`（载荷模板，必须存在）、`plugins/`；前端已内嵌。
`_assets` 约 440MB，镜像体积主要来自它；只用反连时可按命名规则裁剪 `stage/`、`stageless/` 等模板。

## 2. Docker Compose（推荐）

`deploy/docker-compose.yml` 提供：`vshell` 服务 + 轻量 Go TLS 反向代理（`deploy/proxy.go` /
`deploy/Dockerfile.proxy`，只用标准库，保留 `token` 头与 WebSocket Upgrade）+ 命名卷 +
healthcheck + 日志轮转（json-file）。

```sh
./deploy/gen_cert.sh                 # 生成自签证书 deploy/tls/server.crt|key（或换成正式证书）
docker compose -f deploy/docker-compose.yml up -d --build
docker compose -f deploy/docker-compose.yml ps
```

- 管理面 HTTP：`http://<host>:8083`（`VSHELL_PORT` 可改宿主端口）；
  TLS 反代：`https://<host>:18443`（`VSHELL_TLS_PORT`）；HTTP→HTTPS 跳转：`:18080`
  （`VSHELL_REDIRECT_PORT`）；示例隧道端口 `28090:28090`（`VSHELL_TUN_PORT`，宿主/容器同号，
  按需增删）。容器内 web 端口固定 8083，pprof 9998 只 expose 不映射宿主。
- 卷：`vshell-db`→`/app/db`，`vshell-conf`→`/app/conf`，`vshell-plugins`→`/app/plugins`；
  首次启动自动执行 `schema.sql`（4 张表 `IF NOT EXISTS`）、生成 `conf/setting.conf`（0600）与默认
  管理员 admin/qwe123qwe。上线前改 `web_password`、`license`、`web_jwt_secret`（清空卷内
  `conf/setting.conf` 或直接编辑卷内配置后重启）。
- 容器以 uid 10001 运行；`docker compose exec vshell id` 验证。Linux 宿主机 bind mount 时确保
  目录属主 10001（`chown -R 10001:10001 db conf plugins`）；named volume 会自动继承镜像属主。
- healthcheck：vshell 探测配置里的 `web_port`（`nc -z`）；proxy 探测 `https://127.0.0.1/healthz`，
  `depends_on: service_healthy`。
- 日志：应用 `log_path` 按大小轮转（默认 50MB×3，环境变量 `VSLOGROTATE_MB`/`VSLOGROTATE_KEEP`），
  `log_level=0..7`；容器 stdout 由 compose `logging.options.max-size=10m/max-file=5` 轮转。
- TLS 反代验证：`python3 tools/compose_check.py --base https://127.0.0.1:18443 --redirect http://127.0.0.1:18080`
  （跳过自签证书校验登录 + dashboard + 在线客户端 + 走反代 WebSocket 终端回显 + HTTP 跳转）。
- 管理面 + 真客户端 e2e（先按 `tools/docker_e2e.py` 头部准备一个在线客户端与监听器；socks5 用例的
  `LocalPort` 要在 compose 里发布成宿主/容器同号端口）：`VSHELL_WEB=http://127.0.0.1:8083
  VSHELL_TUN_PORT=28090 python3 tools/docker_e2e.py`。已实测 18/0（compose 起服务端 + 容器内
  arm64 真客户端），TLS 反代 5/0，bind mount/uid 10001 登录正常。

## 3. 手工 Docker / systemd

```sh
docker build -f deploy/Dockerfile -t vshell:4.9.3 .
docker run -d --name vshell --restart unless-stopped \
  -p 8083:8083 -p 9998:9998 \
  -v $PWD/db:/app/db -v $PWD/conf:/app/conf -v $PWD/plugins:/app/plugins \
  vshell:4.9.3
```

systemd（`/opt/vshell/{vshell,_assets,conf,db,plugins}`，用户 `vshell` uid 10001）：

```sh
sudo install -m644 deploy/vshell.service /etc/systemd/system/vshell.service
sudo systemctl daemon-reload && sudo systemctl enable --now vshell
```

## 4. 配置与开关

`conf/setting.conf` 全字段：`license`、`master_type`、`web_title/web_port/web_ip/web_basic_auth/web_jwt_secret/web_username/web_password`、`web_open_ssl/web_cert_file/web_key_file`、`dingding_access_token/dingding_key_word/wx_key`、`log_level/log_path`、`pprof_ip/pprof_port`。上线前必改：`web_password`、`license`、`web_jwt_secret`；pprof 不建议公网暴露。

环境变量（测试/调优开关，默认值即生产行为）：
- `VSSGEO=0`：关闭每条握手的百度 IP 归属地查询（离线部署加速；官方在线会查，离线默认 5s 超时拖慢握手）；
- `VSWAIT`（默认 20s）：无 chan 时请求等待；`VSOPENWAIT`（10s）、`VSRESPTIMEOUT`（90s）、`VSTUNWAITBUSY`（8s）：高延迟链路超时；`VSROLEWAIT`（1.5s）；`VSCONFD`（10ms）；`VSPING/VSPINGGAP/VSCONFONE/VSCONFCLOSE/VSSUCS/VSOPENACK/VSOPENWAIT/...`：协议时序实验档，细节见 `internal/core` 注释与 `docs/ROUNDS.md`；
- `VSQUIRK=udp5`：复刻官方 socks5 udp5 越界 exit 2（默认安全防御，不崩）；
- `VSHELL_ASSETS`：自定义载荷资产目录（命令行 `-assets <dir>` 优先级更高；存在 `own_assets/stageless/` 时自动使用 `own_assets/`，默认 `_assets/`）；`VSKCPLOG`/`VSKCPHDRACK`/`SESSDUMP`/`VSFRAMEDUMP` 调试用。

## 5. 备份 / 恢复 / 升级

- 备份（SQLite WAL 模式，推荐停服一致性备份）：`docker compose -f deploy/docker-compose.yml stop vshell`
  → `docker cp vshell:/app/db/data.db ./data.db`（及存在的 `data.db-wal`/`data.db-shm`；容器内未装
  sqlite3 CLI，拿到宿主后用 `sqlite3 data.db ".backup out.db"` 或直接归档这三个文件）；同时备份
  `conf/`、`plugins/`。裸机部署可直接 `sqlite3 db/data.db ".backup out.db"`。
- 恢复：停服 → 清掉 `/app/db/data.db*`，把备份写回 `/app/db/`（保持 uid 10001 可写）→ 启服。
- 升级：替换二进制 + `_assets/`（+ `schema.sql`），启动时 `CREATE TABLE IF NOT EXISTS` 自动补表
  （已实测删掉 `clients`/`tunnels` 表后重启自动重建，API 正常）；升级前先备份。
- 端口冲突：日志 `web 退出: ... address already in use` 或监听器 `listener <id> start error addr ... open failed`；
  用 `ss -lntp`/`/proc/net/tcp` 排查；compose 变更宿主端口用
  `VSHELL_PORT`/`VSHELL_TUN_PORT`/`VSHELL_TLS_PORT`/`VSHELL_REDIRECT_PORT` 并注意
  `docker compose up -d` 重建容器。

## 6. 验证与回归

```sh
# 容器内：对拍环境（官方 8083 + 重建 18084，同一 DB 快照）
sh /w/dev/cmp/run.sh
cd /w/rebuild && sh tools/run_all.sh --fast     # 快速回归
sh tools/run_all.sh                             # 全量（约 25+ 分钟，含慢工具/真客户端 e2e）

# 真客户端全功能矩阵 / 并发 / 重连重启 / 浸泡
python3 tools/stage2_matrix.py --arch linux_arm64
python3 tools/stage2_matrix.py --arch linux_amd64 --remote vsx
python3 tools/stage2_matrix.py --restart
python3 tools/stage2_matrix.py --soak 1800
# 宿主机：5 个不同 hostname 容器并发
python3 tools/stage2_five_host.py

# 部署后 e2e（先起 compose；见 tools/docker_e2e.py）
VSHELL_WEB=http://127.0.0.1:28083 VSHELL_TUN_PORT=28090 python3 tools/docker_e2e.py
```

`--remote vsx` 需要 vsx 容器（linux/amd64 模拟，共享 vs 网络与 `/w`）里的轮询守护：
`docker exec -d vsx sh -c 'mkdir -p /w/stage2_amd64; while true; do if [ -f /w/stage2_amd64/run ]; then mv /w/stage2_amd64/run /w/stage2_amd64/exec; sh /w/stage2_amd64/exec; rm -f /w/stage2_amd64/exec; fi; sleep 0.1; done'`。

## 7. 已知限制

- 截图在无 X11 的容器里官方客户端返回 `ERROR, null data`（协议链路已由 fakeclient e2e 覆盖）；
- 官方 linux_arm64 客户端 `memfd_create` syscall 号硬编码 x86_64（319），插件执行透传 `ERROR://open /proc/<pid>/fd/18446744073709551615: ...`；linux_amd64 插件执行成功；
- socks5 cmd=2 BIND 官方不回包保持连接；cmd=3 UDP ASSOCIATE 数据面协议见 `docs/ROUNDS.md` 第 127 轮；
- `notify_diff` 依赖容器内 `/tmp/nrawlog.py` 抓包桩 + `/etc/hosts` 映射；跑前清理旧真客户端进程（如 `/tmp/cp-ce*.bin`），否则会重连触发额外 geo/通知。


## 8. CLI / setting.conf / 环境变量全表

### 8.1 命令行参数（`vshell -h`）

| flag | 默认值 | 说明 |
|---|---|---|
| `-conf` | `conf` | 配置目录（读 `setting.conf`；不存在则按默认值生成 0600） |
| `-db` | `db/data.db` | SQLite 数据文件路径（启动执行 `schema.sql` 的 `CREATE TABLE IF NOT EXISTS`） |
| `-port` | 空 | 覆盖 `setting.conf` 的 `web_port` |
| `-ip` | 空 | 覆盖 `setting.conf` 的 `web_ip` |
| `-plugins` | `./plugins` | 插件目录（`runner/upload` 落盘与 `runplugin` 使用） |
| `-ui` | 空 | 静态前端目录（空=使用编译内嵌 UI） |
| `-dev` | `false` | 开发模式：日志只写 stderr，忽略 `log_path` |
| `-version` | `false` | 打印版本后退出（`-ldflags -X main.buildVersion=...` 可注入） |

### 8.2 `conf/setting.conf`（首次启动默认值，`internal/config`）

| 键 | 默认 | 含义 |
|---|---|---|
| `license` | 空 | 激活码（原版算法，见 `internal/lic`）；无效只告警降级，不退出 |
| `master_type` | `web` | 控制端模式：`web` / `gui` / `all` |
| `web_title` | `管理平台` | 登录页/标题 |
| `web_port` | `8083` | 管理面 HTTP(S) 端口（仓库开发用 `conf/` 覆盖为 18084） |
| `web_ip` | `0.0.0.0` | 管理面监听地址 |
| `web_basic_auth` | `true` | HTTP Basic 二次认证开关 |
| `web_jwt_secret` | 空 | JWT 密钥；空=每次启动随机（重启旧 token 失效） |
| `web_username` | `admin` | 管理员账号 |
| `web_password` | `qwe123qwe` | 管理员密码（上线前必改；启动会告警默认密码） |
| `web_open_ssl` | `false` | 管理面直接开 TLS（与反代二选一） |
| `web_cert_file` | `conf/server.pem` | 证书（`web_open_ssl=true` 时必须存在） |
| `web_key_file` | `conf/server.key` | 私钥 |
| `dingding_access_token` | 空 | 钉钉机器人 token（空=不通知） |
| `dingding_key_word` | 空 | 钉钉关键字 |
| `wx_key` | 空 | 企业微信机器人 key（空=不通知） |
| `log_level` | `7` | 0~7（3=Error, 6=Info, 7=Debug） |
| `log_path` | 空 | 日志文件；空=仅 stderr；按大小轮转（默认 50MB×3） |
| `pprof_ip` | `0.0.0.0` | pprof 监听地址 |
| `pprof_port` | `9998` | pprof 端口（建议只内网/不映射宿主） |

### 8.3 环境变量

**运维/用户向**

| 变量 | 默认 | 说明 |
|---|---|---|
| `VSSGEO` | 开启 | `0` 关闭握手时百度 IP 归属地查询（离线/内网加速） |
| `VSWAIT` | `20` | 无可用 chan 时请求等待秒数（`0` 表示只扫一遍立即返回 connection error）；高延迟链路默认给重连留足时间 |
| `VSOPENWAIT` | `10000` | 等客户端 `01` 开流确认的毫秒数（高延迟/转发链路适当加大） |
| `VSOPENTRY` | `1` | `06` 重试次数；默认只发一次，避免换流号后迟到的旧 `01` 错配新流 |
| `VSRESPTIMEOUT` | `90` | 响应阶段每帧空闲超时秒数；超时释放被卡住的 chan |
| `VSTUNWAIT` / `VSTUNWAITBUSY` | `300` / `8000` | 隧道/终端/屏幕无 chan 快失败毫秒 / chan 被占用时最长等待毫秒 |
| `VSDIE` | `3600` | main 连接读空闲超时秒数（chan 仍为 700s） |
| `VSPREOPEN` | 沿用实现默认 | 预开流档位（`always`/`1`/`2`/`post`；默认不预开额外流，按官方 06→01 流程） |
| `VSROLEWAIT` | `1500` | 等客户端 role 帧毫秒数 |
| `VSREQTIMEOUT` | 不额外限制 | 流请求 socket 读超时秒数 |
| `VSQUIRK` | 空 | `udp5`/`all`/`1`：复刻官方 socks5 udp5 越界 exit 2；默认安全截断不崩 |
| `VSHELL_ASSETS` | `_assets` | 自定义载荷资产目录 |
| `VSLOGROTATE_MB` | `50` | 应用日志单文件轮转大小（MB） |
| `VSLOGROTATE_KEEP` | `3` | 保留历史日志个数（0=轮转时截断） |

**协议对拍/时序实验档**（默认值即已对齐官方实测的生产行为；改动仅用于复现/回归定位，逐项语义见 `internal/core/*.go` 注释与 `docs/ROUNDS.md`）

| 变量 | 默认 | 作用 |
|---|---|---|
| `VSCONFD` | `10` | conf 收到到回 `01+key` 的毫秒时点 |
| `VSCONFONE` | `1` | `01` 与 key 是否合并一次 write（`0` 分开写） |
| `VSCONFCLOSE` / `VSCONFCLOSED` | 关 / `2` | 是否在回 key 后主动关 conf 连接 / 延迟 ms |
| `VSCONFGAP` | 生产值 | conf 多发帧间隔微秒 |
| `VSFRESHKEY` | 关 | `1` 强制生成新 VerifyKey |
| `VSDUPKEY` | 关 | `1` 重复发送一次 `01+key` |
| `VSSUCS` | `0` | sucs 前额外等待毫秒 |
| `VSSUCSSTR` | `sucs` | 覆盖 sucs 字符串（实验用） |
| `VSROLE...`/`VSOPENACK`/`VSOPENWAIT`/`VSPREUSE`/`VSPREACK` | 开 / 内部值 | 开流 06→05→01 顺序与控制帧开关 |
| `VSPING` / `VSPINGGAP` / `VSPINGTICK` / `VSPINGPROBE` | 官方档 / 内部值 / `1500ms` | chan ping-pong 顺序、间隔、ticker、探测时长（`VSPINGPROBE` 以微秒覆盖，默认 1500ms） |
| `VSPIPE` / `VSSHOT` / `VSDOUBLE` / `VSREQSPLIT` | 关 | 合并写、连发 06、补发 03、请求拆包等实验档 |
| `VSFRAMESPLIT` / `VSSEGGAP` | 关 / `0` | 帧头载荷拆写 / 间隔微秒 |
| `VSNONCEDIR` | `1` | `0` 时关闭 nonce 方向位 |
| `VSNOACK` / `VSSTREAMCLOSE` / `VSSTREAM` | 关 / 开 / 默认 | 响应 ack、07 关流、流号策略开关 |
| `VSKCPSPLIT` / `VSKCPHDRACK` / `VSKCPLOG` | 开 / 开 / 关 | kcp 拆包、头 ack、调试日志 |
| `VSNAGLE` | 关 | `1` 打开 TCP Nagle（复现代理合包） |
| `VSONMAIN` | 关 | `1` 远端请求走 main 连接（实验） |
| `VSDIALSUCS` | `1000` | 主动拨号握手等 sucs 毫秒 |
| `VSTUNBUSY` / `VSTUNWAIT` / `VSTUNWAITBUSY` / `VSTUNDELAY` / `VSTUNPING` / `VSTICK` / `VSTICKGAP` / `VSWLAT` / `VSCOALESCE` / `VSRESPTIMEOUT` | 内部生产值 | 隧道流等待/延迟/合包等时序实验档（加密连接不做明文 coalesce） |
| `VSBATSTART` / `VSBATSTEP` / `VSBATN` / `VSBATWAIT` | `320` / `12` / `16` / 内部 | `VSSHOT=2` 连发 06 的起始/步长/数量/等待 |
| `VSEchoVkey` | 关 | `1` conf 密钥等于 `md5(listener.Vkey)` 时回显 listener vkey |
| `SESSDUMP` / `VSFRAMEDUMP` / `VSKCPLOG` | 空/关 | 抓包/帧明文调试输出（勿在生产开启） |

> 所有 `VS*` 未设置时走 `internal/core` 中已与官方 4.9.3 对拍的生产默认值；
> 回归工具（`tools/*_diff.py`）在需要复现历史实验时会显式设置对应变量。

### 8.4 pprof 端口冲突

`pprof_port`（默认 9998）被占用时只打 `[W] pprof 退出: ... address already in use`，**不会**导致主服务或 web 退出；多实例/宿主机已有 pprof 占用时可把 `pprof_port` 改掉或设为不可路由地址。

## Docker 镜像与拉取（镜像源）

本机 Docker Desktop 出站代理访问 `registry-1.docker.io` 可能超时，但国内镜像源可用。
已在本机 `~/.docker/daemon.json` 增加：

```json
{
  "registry-mirrors": [
    "https://dockerproxy.net",
    "https://docker.m.daocloud.io",
    "https://docker.1ms.run"
  ]
}
```

改完需重启 Docker Desktop 使 `docker info` 的 `Registry Mirrors` 生效（当前环境已实测
`docker pull dockerproxy.net/library/nginx:1.27-alpine` 成功；不改 daemon 时也可临时用镜像源
前缀拉取，如 `docker pull dockerproxy.net/library/alpine:3.21`）。

说明：`deploy/Dockerfile` 基础镜像为公开镜像 `golang:1.26-alpine`、`alpine:3.21`，
`deploy/Dockerfile.proxy` 同样只用 Go 标准库构建；镜像源可正常拉取后
`docker compose -f deploy/docker-compose.yml up -d --build` 即可在无本地缓存的新机器上重建。
