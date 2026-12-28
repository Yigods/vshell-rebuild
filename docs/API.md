# HTTP API 参考（API）

## 约定

- 所有接口返回 HTTP 200（除少数官方 HTTP 500 空 body / 301 重定向 / 404 页面）；响应统一 JSON 信封：
  `{"code":0,"message":"ok","result":...,"type":"success"}` 或 `{"code":-1,"message":"...","result":null,"type":"error"}`。
- 响应体由 `json.Marshal` 输出，**末尾无换行**；列表/对象结果的键按字典序排序。
- 鉴权：`/api/login` 外，请求头 `token: <jwt>`（大小写不敏感头名）；未登录/失效返回 401 空 body 或 `{"code":401}`（按官方路由差异）。
- 参数解析：大多数接口只认精确 JSON 字段名（大小写敏感）；多数 `id` 走 Int 口径（数字/数字字符串/浮点/bool），部分接口有特殊口径，见每节说明与下方"怪癖"。
- 分页：`page`/`pageSize`（默认 1/10 左右，按模块），列表返回 `result: {items,total,...}`。

## 路由清单

| 模块 | 路由 |
|---|---|
| client | `/api/client/list` |
| client | `/api/client/get` |
| client | `/api/client/add` |
| client | `/api/client/editremark` |
| client | `/api/client/dellist` |
| client | `/api/client/delfile` |
| client | `/api/client/delprocess` |
| dashboard | `/api/dashboard/info` |
| download | `/api/download/` |
| listener | `/api/listener/list` |
| listener | `/api/listener/add` |
| listener | `/api/listener/edit` |
| listener | `/api/listener/del` |
| listener | `/api/listener/dellist` |
| listener | `/api/listener/editremark` |
| listener | `/api/listener/start` |
| listener | `/api/listener/stop` |
| remote | `/api/file/ls` |
| remote | `/api/file/getdisk` |
| remote | `/api/file/cat` |
| remote | `/api/file/rm` |
| remote | `/api/file/rmlist` |
| remote | `/api/file/mv` |
| remote | `/api/file/mkdir` |
| remote | `/api/file/touch` |
| remote | `/api/file/modifytime` |
| remote | `/api/file/wget` |
| remote | `/api/file/edit` |
| remote | `/api/install/install` |
| remote | `/api/install/remove` |
| remote | `/api/screenshot/get` |
| remote | `/api/file/downloadtoserver` |
| remote | `/api/file/downloadtobrowser` |
| remote | `/api/file/downloadtobrowser/` |
| remote | `/api/file/getdownloadper` |
| remote | `/api/file/downloadtooss` |
| remote | `/api/file/upload` |
| remote | `/api/terminal/shell` |
| remote | `/api/terminal/ws` |
| remote | `/api/screen/ws` |
| batch | `/api/batch/clients` |
| batch | `/api/batch/exec` |
| runner | `/api/runner/list` |
| runner | `/api/runner/upload` |
| runner | `/api/runner/runplugin` |
| setting | `/api/setting/get` |
| setting | `/api/setting/edit` |
| tunnel | `/api/tunnel/list` |
| tunnel | `/api/tunnel/add` |
| tunnel | `/api/tunnel/edit` |
| tunnel | `/api/tunnel/del` |
| tunnel | `/api/tunnel/dellist` |
| tunnel | `/api/tunnel/editremark` |
| tunnel | `/api/tunnel/start` |
| tunnel | `/api/tunnel/stop` |
| user | `/api/login` |
| user | `/api/logout` |
| user | `/api/getUserInfo` |
| download | `/api/download/{kind}  (stage, stageless, shellcode, dll, listen, listendll)` |

## 关键接口怪癖与参数口径（踩过的坑，改代码别改回去）

1. **参数大小写不统一**
   - `/listener/add|edit`：body 用 Go 字段名 `Mode/ListenAddr/ConnectAddr/Vkey/EncryptSalt/…`
     （用小写 `listen`/`connect` 或 `Listen`/`Connect` 都会落空）
   - `/client/add`：body 用**全小写** `ip/port/tp/verifykey/salt/remark`；缺 `tp` 直接 500
   - `/tunnel/add|edit`：`ClientId/Mode/Port/Target/Username/Password/Remark`
   - `/listener/start|stop|del`、`/client/dellist`：`id`（单值）
2. **add 不校验地址格式**：只给 `Mode` 也能成功（绑在通配随机端口），新建即 `Status=true`
   （隧道是 `RunStatus=true`）
3. **listener 的地址字段分模式**
   - `tcp`/`kcp`：`ConnectAddr`，照抄
   - `ws`：`WsConnectAddr`（必须 `ws://` 或 `wss://` 开头），校验失败回 `not websocket url`，
     通过后**存进 `ConnectAddr` 列**；列表返回里 ws 行会额外带一个同值的 `WsConnectAddr`
   - `dns`/`doh`/`dot`：`DNSDomain` + `PublicDNS`
   - `oss`：`OssUrl`（`ListenAddr` 不用填）
   - `MaxDNSsize` 传什么都固定存 512；`edit` 是**整行覆盖**（没传的字段被清空，Status 保留）
4. **add / start 会真的绑端口**：绑不上回 `listener <id> start error addr <addr> open failed`
   （tcp/ws 绑 TCP，kcp/dns/doh/dot 绑 UDP，oss 不绑）；失败的那次 add 不落库但**吃掉一个 Id**
5. **Id 由进程内计数器分配**（启动时取 `max(Id)+1`），删除过的号不复用，所以列表里会有空号
6. **文案表**（前端会直接展示，别改）
   | 场景 | 文案 |
   |---|---|
   | 客户端离线（file/install/disk） | `connection error` |
   | 终端离线 | `client is close` |
   | 客户端不存在（delfile） | `client id not found` |
   | 监听器不存在（start/edit） | `not found` |
   | 监听器备注 | `listener ID not found` |
   | 隧道不存在（start） | `start error` |
   | 隧道备注 | `tunnel ID not found` |
   | 客户端备注 | `client ID not found` |
   | 下载缺 id / id 非数字 | `id is null` |
   | 下载的 id 不存在 | `not found` |
   | 下载 arch 命中不到模板 | `open <kind>/<mode>_<arch>: file does not exist` |
   | stage/shellcode 用了非 tcp/ws | `Stage support TCP/WS only` |
   | 监听器 ws 地址不是 ws(s):// | `not websocket url` |
   | 监听器绑不上端口 | `listener <id> start error addr <addr> open failed` |
   | 监听器 start/stop 重复 | `already start` / `already stop` |
   | 上传非 multipart | `request Content-Type isn't multipart/form-data` |
   | 删除不存在的 id | 仍回 `delete success` |
7. **响应体不带结尾换行**（用 `json.Marshal` 而不是 `Encoder`，否则差 1 字节）
8. **`Rate` 结构体**只有 `PyZh_GL` 会出现在 JSON 里；逆向出的其余字段是内部计数器/chan，
   照抄会让 `encoding/json` 直接失败（表现为 200 + 空 body）
9. **内嵌 struct 在 JSON 里是嵌套对象**（`"Flow":{…}`），所以内嵌字段要带 `json` tag
10. **列表 JSON 的键是字典序**（原程序是 map 序列化），`httpx.OK` 统一做一次
    `结构体 → map`（`json.Number` 保精度），否则字段顺序就是结构体声明顺序
11. **启动会重置运行态**：监听 `Status`、隧道 `Status/RunStatus`、客户端 `IsConnect/NowConn`
   全部清零（原程序重启后都显示"未启动/离线"），重建版在 `store.ResetRuntimeState` 里照做
12. **machine-id 缺失时用固定机器码**：容器里没有 `/etc/machine-id`，原程序照样验签通过，
   所以 `lic.MachineID` 在找不到文件时回退到常量 `6h2pVOuJc0L12oVwYqDqQfBJuzrBZ8iV`
   （官方激活码只在这个机器码下能解出明文，两者互相印证）

## 客户端字段与删除语义（第 132 轮补）

- `/api/client/editremark`：精确键 `id`/`remark`，成功 `save success`；备注不存在 id → `client ID not found`。
- `/api/client/add`：**全小写** `ip/port/tp/host/wsaddr/vkey/salt/proxy/ebpf`；`tp` 缺失 HTTP 500 空 body；仅支持 tcp/kcp/ws，其余 500；`ebpf=true` 在 tcp/ws 拨号前先走标记连接（5 字节 `66 32 87 88 99` / ws 路径 `/WhO9`）；拨号失败文案透传 net 错误；conf 报文字段全量落库（NoStore/Display 在 add 路径保留原值 / 普通接入强制 false，见 client_fields 工具）。
- `/api/client/delfile`：不删库；在线下发远端 `DSELF`；仅当客户端正文严格以 `ERROR://` 开头时返回 `code=-1,message=<去前缀>`；否则 `delete success`；离线已存在 `connection error`；不存在 `client id not found`。
- `/api/client/delprocess`：id!=0 先删库；在线只下发 `EXIT`（忽略回应）；恒 `delete success`。
- `/api/client/dellist`：逐个 id 先删库（不存在也成功）；在线依次下发 `DSELF`、`EXIT`（忽略错误），随后停反向并关闭该 id 的 chan；恒 `delete success`。
- 远端控制信封：`{"ConnType":"v","Host":"v","LocalProxy":false,"RemoteAddr":"v","Req":{"Pass":"v","Type":"DSELF|EXIT","File":null,"Z1":"","Z2":"","Z3":"","Z4":"","Z5":""},"Option":{"Timeout":5000000000}}`。

## 运行态与统计口径

- `client/list` 的 `IsConnect` 实时计算（断线约 1s 变 false）；`client/get` 返回 DB 原值（官方怪癖：`IsConnect` 恒 false）。`Addr`/`Location` 来自运行态表（conf 密钥匹配或 main/chan 挂上时写），不落库；`Addr` 对 tcp/ws/kcp/oss 是对端 IP（如 `127.0.0.1`），对 dns/doh/dot 是 16 位小写 hex 会话 id（官方如此，第 135 轮对齐）。
- `Flow.InletFlow/ExportFlow` 在 `/client/list` 与 `/client/get` JSON 里恒为 0；`FlowLimit` 正常返回。
- `Rate.PyZh_GL`：客户端令牌桶余量，新客户端满值 `(RateLimit?:16384)*1024`，被服务过一次后为 0 不再回填。
- `dashboard/info`：`virtual_mem = round((Total-Free-Buffers-Cached-SReclaimable)/Total*100)`（**不加 Shmem**）；`cpu` 非阻塞采样首次 0；`disk` 取工作目录文件系统；`tcp` = `/proc/net/tcp{,6}` ESTABLISHED 行数；`tcpC/udpCount/socks5Count` 为进程内累计。
- 通知：conf 登记置 pending，第一条 main 挂上消费并异步发送（先钉钉后微信，串行）；通知客户端**不校验 TLS 证书**；正文模板见 `internal/core/notify.go`，不转义。


## 多主机批量控制（batch，扩展接口）

> 这是重建版新增的非官方扩展接口，仅面向已授权的受控主机与实验环境。
> 它只基于已接入的客户端执行命令，**不提供任何 DDoS/流量攻击能力**，并在入口拦截明显的
> 攻击/泛洪类命令；批量执行必须显式传 `confirm:true`，默认并发 8、每台超时 60s、最多 128 台。

- `POST /api/batch/clients`：返回主机清单（实时在线与 chan 状态）。
  请求 JSON 可选 `{"search":"","os":"windows|linux|darwin"}`；`result.items[]` 字段为
  `id/hostname/os/remark/addr/location/username/online/has_chan`，另有 `total`、`online_count`。
- `POST /api/batch/exec`：在选中主机上并发执行一条命令。

```json
{
  "ids": [3, 5],
  "filter": {"os": "linux", "remark": "lab", "host": "", "search": "", "includeOffline": false},
  "command": "hostname",
  "timeout": 60,
  "concurrency": 8,
  "confirm": true,
  "shell": "auto"
}
```

- `ids` 与 `filter` 二选一（`ids` 优先）；`shell` 可为 `auto`（按 `OsName` 自动选择 Windows cmd / POSIX sh）、
  `windows`、`posix`。`confirm` 必须显式为 `true`。
- 执行方式：对每台在线主机开一条终端流，发送开始/结束哨兵标记命令并读取退出码与输出；
  单机超时或流关闭会关闭该流，不阻塞其它主机。
- `result` 包含 `task_id/command/started_at/finished_at/elapsed_ms/total/success/failed/timeout/offline/results[]`；
  每条结果字段：`client_id/hostname/os/remark/status/exit_code/output/error/elapsed_ms/truncated`。
  `status` 取值：`success`、`failed`、`timeout`、`offline`、`no_chan`、`not_found`。
  输出超过 64KB 会截断并置 `truncated=true`；命令与成功/失败/超时/离线计数会写入服务端日志。
- 安全护栏：拒绝包含 `ddos`、`hping3`、`slowloris`、`loic`、`--flood`、`flood` 等流量攻击/泛洪特征
  以及 fork bomb 的命令；该护栏用于防误用，不能替代受控实验环境的网络隔离与授权流程。
- 独立的静态控制台页面：`<base>/batch.html`（需先通过现有 Web 登录拿到 JWT；若开启 Basic Auth 会先弹出 Basic 认证）。
- 命令行工具：`tools/batch_ctl.py list` / `tools/batch_ctl.py exec --id 3 --id 5 --command "hostname" --yes`。
