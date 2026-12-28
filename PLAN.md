# 下一阶段计划：把 VShell 4.9.3 重建版做成可交付、可二开的成品

现状基线（第 127 轮）：管理面/数据面/载荷生成/部署均已与官方对拍；
已有 36 个 Python 工具、15 套回归（compare 168、fuzz 121、fuzzx 294、fuzzall 1274、
smoke 76、keyshape 246、listener_fields 195、idshape 98、tunnel 43、upload 97、
s5udp 48、payloads 174、e2e 117、tunproxy 41、docker_e2e 18、真客户端 soak 120s）。
唯一判据是「官方 8083 vs 重建 18084 逐字节/逐行为对拍」。

---

## 阶段 0：把「可重复验证」钉死（先做，1 轮）✅

1. `tools/run_all.sh`：一条命令跑完全部对拍（每项先 `sh /w/dev/cmp/run.sh` 重置两侧 DB），
   汇总每项 SAME/DIFF、支持 `--only <tool>`、失败非 0 退出；已知抖动（tunproxy http 用例）
   按白名单计数。
2. `Makefile` 增 `regress` / `soak` / `docker-e2e`；README 只留入口命令。
3. 把当前基线数字写进 `docs/BASELINE.md`（每个工具项数/DIFF=0），后续每轮对照。
4. 版本注入：`-ldflags -X main.version=<ver>`，`/api/version` 与启动日志带版本；
   仓库打基线 tag（`v0.1.0-rebuild`）。

**验收**：`sh tools/run_all.sh` 从干净容器起一次通过；`make regress` 等价。

---

## 阶段 1：剩余行为差异收口（每项 = 一个工具 + 修代码 + 回归）✅

| # | 任务 | 对拍做法 | 判据 |
|---|---|---|---|
| 1.1 | `/api/screenshot/get`、`/api/file/downloadtobrowser`、`/api/file/getdownloadper` 的 query/键形状矩阵（键名大小写、值类型、缺省、重复键） | 仿 `keyshape_diff.py` 打成 100+ 条 | 响应逐字节（端口/时间归一） |
| 1.2 | `/api/download/*` 的 query 形状矩阵（`arch`/`id`/`upx`/`vip`/`proxy` 大小写与类型） | 同上 | 响应字节/md5/文件名 |
| 1.3 | `/api/dashboard/info`、`/api/health*`（若有）字段清单；环境值归一化 | 字段集合对比 | 结构一致，只允许环境值差 |
| 1.4 | tunnel 运行态：`health*` 字段、`RunningPort` 计数、`tcpC/udpCount/socks5Count`、启动/停止日志文案 | 抓包 + 日志对比 | 逐行为一致 |
| 1.5 | setting 通知：钉钉/微信的触发点与 HTTP 请求体（本地 stub 收包） | stub 服务 + 抓 body | 请求 URL/JSON 逐字节 |
| 1.6 ✅ | `runner/runplugin` 真实执行（真客户端 + 真插件）与返回值/错误文案 | 真客户端 | 执行结果与文案一致（第 131 轮：runner_diff 12/0；amd64 真客户端真插件成功路径实测） |
| 1.7 ✅ | `client/add|edit` 全字段语义矩阵补完（ebpf/port/rate/限速等）+ 远端控制/删除语义 | 复用 `keyshape_diff.py` | 全一致（第 132 轮：client_fields 70/0；delfile/delprocess/dellist 远端请求与响应逐字节对齐） |
| 1.8 ✅ | socks5 `udp5` 官方 exit 2 quirk：文档化 + 给 rebuild 加 `VSQUIRK` 开关（默认不崩） | 已有 `s5udp_diff.py` | 记录一致（第 127 轮实现，第 133 轮复核：`udp5_quirk` 7/0，`s5udp_diff` 42/0，文档见 `docs/ARCH.md`/`docs/DEPLOY.md`） |
| 1.9 ✅ | `downloadtobrowser`/`screenshot` 的目录差异在工具内归一化（从"跳过"变"断言"） | 工具改造 | 断言 PASS（`query_shape_diff.py` 两面夹具一致后逐字节断言，372/0；见第 129/133 轮） |

**验收**：新增工具全 DIFF=0，旧回归不回退。

---

## 阶段 2：真客户端交付验证（关键里程碑）✅

用官方 vshell 客户端（linux_amd64 / windows_amd64）连 rebuild，全功能矩阵跑一遍：

- **传输模式**：tcp、ws、wss、kcp、dns、doh、dot、oss（S3 桩）。
- **功能**：file（ls/cat/edit/rm/mv/mkdir/touch/wget/upload/download/downloadtobrowser/
  downloadtooss/getdownloadper）、terminal shell、screenshot、tunnel（tcp/udp/socks5
  cmd=1/2/3/http）、plugin（runplugin）、ebpf 标记连接、客户端状态/流量统计。
- **稳定性**：60s → 300s → 30min 浸泡；`-race` 构建跑 10min 无 data race；
  ≥5 客户端并发 + 每客户端多流；断线重连；服务端重启后恢复。
- **验收**：功能矩阵全 PASS；30min soak 0 错；race 0 报告；产物（下载文件/插件输出/
  截图）内容校验一致。
  （第 136 轮：Tailscale 真 Windows 11 实机跑官方 windows_amd64 客户端：tcp/ws/kcp/dns/oss
  上线 + 文件/shell + tcp/socks5 隧道；`tools/windows_tailscale_test.py` 49/0。）
  （第 137 轮：还原并实现 stage loader 服务端下发协议（40B magic 请求 → 模板配置槽 +
  XOR 0x99），与官方响应逐字节一致；Windows 11 实机 stage 上线并通过文件/shell 测试。）
  （第 135 轮：`stage2_matrix 40/0`（arm64/amd64）、`--restart 47/0`、`stage2_five_host 5/0`、
  `reverse_e2e 36/0`；非 TCP 传输 Addr 口径对齐；30min soak / race soak / compose 复验结果见 `docs/BASELINE.md`。）

---

## 阶段 3：二开体验（文档 + 代码质量）✅

1. 文档拆分：
   - `README.md`：入口 + 30 秒上手 + 特性表
   - `docs/ROUNDS.md`：现有 6500 行逐轮日志（原样搬）
   - `docs/API.md`：路由清单 + 字段口径（精确键/gjson 语义/Paging/上传等）
   - `docs/ARCH.md`：包结构、管理面/数据面协议图、chan 帧格式
   - `docs/DEPLOY.md`：docker/compose/systemd/反代 TLS/备份
2. 单元测试补齐：`internal/core`（chan/mux/tunnel/udp/dns/kcp）、`internal/module/*`；
   `go test -race ./...` 纳入回归。
3. 配置/CLI 文档：`conf/setting.conf` 全字段默认值与含义、flags、`VS*` 环境变量。
4. 构建分发：`deploy/build.sh` 支持 linux/amd64|arm64 + windows/amd64；多阶段
   Dockerfile 裁剪体积；`tools/bin` 与 `_assets` 许可说明（third_party/kcpgo、upx）。
5. 日志：级别统一、轮转、错误路径审一遍（panic recover 兜底）。

**验收**：新同学只看 README+ARCH 能跑起来并改代码；`make test` 含 race 全过。
（第 133 轮：新增 udp/dns/oss/socks5/logx/recover 单测；`make test`= `go test -race ./...` 全过；`deploy/build.sh` 三平台产物验证；日志按大小轮转 + HTTP panic recover；许可说明见 `THIRD_PARTY_NOTICES.md`。）
（第 135 轮补：新增 `remoteIPOf`/`dnsConn.RemoteAddr` 单测；真客户端全传输模式 `/client/list` 的 `Addr` 与官方对齐；`tools/reverse_e2e.py` 36 项覆盖 listen 真客户端反向 tcp/tcp+ebpf/ws/kcp；真客户端 e2e 加 `Addr` 断言。）

---

## 阶段 4：部署与运维闭环 ✅

- `deploy/docker-compose.yml`：server + 反代 TLS + 卷 + healthcheck + 日志轮转一键起。
- 备份/恢复 db、升级（schema 兼容）、端口冲突检查。
- systemd unit 实测；容器 uid 10001 写权限。
- 官方客户端容器 ↔ rebuild 容器 端到端。

**验收**：`docker compose up -d --build` 后自带 e2e 全过，官方客户端可连并完成阶段 2 功能。
（第 133 轮：compose server + Go TLS 反代构建/启动健康检查通过；`docker_e2e` 18/0；`compose_check` TLS 登录/dashboard/WS 回显/HTTP 跳转 5/0；uid 10001 bind mount 登录正常；备份/恢复/删表自动重建实测；systemd-analyze verify rc=0。）

---

## Definition of Done（整体）

- 所有对拍工具 DIFF=0（白名单除外），`gofmt/go vet/go test -race` 通过；
- 真客户端全功能矩阵 PASS、30min soak 0 错；
- `docker compose up` 一键起 + 官方客户端可连；文档齐全（上手/部署/API/架构/二开）。

## 执行顺序

阶段 0 → 1.1/1.2/1.3 → 1.4/1.5/1.6 → 1.7~1.9 → 阶段 2 → 阶段 3 → 阶段 4。
每轮收尾流程不变：改代码 → 全回归 → `docker vshell:4.9.3-rN` + docker_e2e → README/ROUNDS 追加。
