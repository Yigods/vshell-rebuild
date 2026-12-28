# 架构与协议（ARCH）

## 1. 总体结构

```
官方/重建客户端 ──(TCP/WS/WSS/KCP/DNS/DoH/DoT/OSS)──▶ 监听器(core)
   conf  登记客户端（自报主机信息，收 VerifyKey）
   main  在线心跳/通道供给（上线通知由第一条 main 触发）
   chan  数据面通道（06 开流 → 03 请求 → 04/03 响应 → 07 关流）
                                                     │
浏览器/API ──HTTP(token)──▶ internal/module/* ──core.Request──▶ chan ──▶ 客户端
                              │                                └─ 隧道端口：socks5/http/udp/tcp
                              ├─ store(SQLite WAL: clients/listeners/tunnels/hosts)
                              ├─ dl(载荷模板改写：_assets)
                              └─ config(setting.conf，兼容 ini 注释)
```

## 2. 包结构

| 包 | 职责 |
|---|---|
| `internal/lic` | 激活码算法校验（machine-id + 版本号 → AES-256-CBC） |
| `internal/model` | 4 张表对应的数据模型与 JSON 字段口径 |
| `internal/store` | SQLite 持久化（WAL、单连接、Reload、Id 计数器） |
| `internal/config` | `conf/setting.conf` 读取与回写（保留注释与顺序） |
| `internal/httpx` | HTTP 响应信封、token 鉴权、gjson 风格参数解析（大小写/类型怪癖） |
| `internal/dl` | 6 类载荷模板加载与配置槽/地址端口改写、UPX 打包 |
| `internal/core` | 监听器运行时：TCP/UDP/WS/WSS/KCP/DNS/DoH/DoT/OSS、握手、角色分派、chan 多路复用、隧道流、反向拨号、运行态表、通知/geo |
| `internal/module/user` | `/api/login` `/api/logout` `/api/getUserInfo` |
| `internal/module/client` | 客户端增删改查、备注、删除（DSELF/EXIT 远端控制） |
| `internal/module/listener` | 监听器增删改查、启停、备注 |
| `internal/module/tunnel` | 隧道增删改查、启停、socks5/http/tcp/udp 代理数据面 |
| `internal/module/download` | `/api/download/*` 各类载荷生成 |
| `internal/module/runner` | 插件上传/列表/执行（runplugin） |
| `internal/module/setting` | 系统设置读写（钉钉/企业微信配置即时生效） |
| `internal/module/dashboard` | `/api/dashboard/info`（CPU/内存/磁盘/连接计数） |
| `internal/module/remote` | 数据面：file/terminal/screenshot/install/oss/upload + WebSocket 桥 |
| `internal/module/batch` | 多主机批量控制（非官方扩展）：目标筛选、并发终端流执行、输出汇总、确认与攻击命令护栏 |
| `internal/module/webui` | 内嵌前端静态资源 + basic auth + `/app.config.js` |
| `internal/stats` | 进程内计数（tcpC/udpCount/socks5Count）、令牌桶 Rate |

## 3. 线协议（core）

见下方第 4 节"逆向依据与协议细节"（从旧 README 原样保留），要点：

- 所有帧：`[u32 LE 密文长度][12B nonce][AES-256-GCM(明文)]`，key = `md5hex(EncryptSalt)`；
- 会话密钥固定 `md5hex("4.9.3")`，版本帧 `[u32 5]"4.9.3"`；
- 角色帧 `conf` / `main` / `chan`；服务器回 `01+VerifyKey`（conf）；
- chan 请求：`06` 开流 → `01` 接受 → `03` 头 + `[u32 len][JSON]`（可多片 4081 字节）→ `05` 窗口回报 → `04/03` 响应切片 → `07` 关流；正文包边 `->|...|<-`；
- 远端请求信封：`ConnType/Host/LocalProxy/RemoteAddr/Req{Pass,Type,File,Z1..Z5}/Option{Timeout}`，Type 含 `A/B/C/D/E/I/J/K/L/M/S/OSS/Upload/Download/PluginRun/DSELF/EXIT` 等；
- 隧道流参数帧 `ConnType=tcp/udp/terminal/screen/udp5` + `Host` 目标，裸数据走 `03/04`；
- 传输层：tcp/ws/wss 裸帧（ws 仅做 HTTP Upgrade 伪装）、kcp（salsa20+FEC）、dns/doh/dot（UDP/TLS）、oss（对象存储轮询频道）；
- 隧道数据面：socks5 cmd=1 CONNECT / cmd=2 BIND（官方不回包保持连接）/ cmd=3 UDP ASSOCIATE（`udp5` 虚连接，
  `VSQUIRK=udp5` 复刻官方 exit 2）/ HTTP 代理（CONNECT + 普通请求）/ tcp / udp；
- 真客户端每 5 分钟自刷新 main/chan 连接（断开约 5s 后重连）；请求跨过剪断瞬间时按官方语义以空响应结束。

## 4. 逆向依据与协议细节（旧 README 保留）

## 每个模块的逆向依据与验证

| 模块 | 逆向依据 | 验证 |
|---|---|---|
| lic | `rework/docs/03-license-format.md`；`Ay6PZq3` 包 | `lic_test.go` 用真实激活码解出 `public/20991201/99/vip`，且启动日志 `License OK` |
| model | `re2src/src/ViCSEicZjjgi`（2059 个具名结构体之一） | `model_test.go` 用 `DisallowUnknownFields` 解线上真实 JSON；`marshal_test.go` 保证可序列化 |
| store | `re2src/schema.sql`（4 张表 22/23/15/25 列） | 与原程序共用同一份 DB 快照读写，列表数据完全一致 |
| httpx | 线上实测：HTTP 恒 200、错误放 `code:-1`、鉴权头 `token:` | 对拍 69 项含 20+ 条错误文案 |
| client | `/api/client/add` **全小写**字段 + 服务端主动拨号；`/delfile` 与 `/file/*` 文案不同 | 对拍（`dial tcp …: connection refused` 逐字一致） |
| listener | `re2src/src/…/Listener` 15 字段；前端 schema 用 `ListenAddr/ConnectAddr/Vkey/EncryptSalt` | 对拍增删改查、启停、备注 12 项 |
| tunnel | 前端表格列 + 接口返回的是**视图对象**（10 字段，`Target` 是字符串） | 对拍；注意 add 后 `RunStatus=true` |
| download | `dev/corecfg.py` + 89 份资产逐份扫描 + 探针实验（换参数下载再逐字节 diff 出规则） | `compare.py` 全矩阵逐字节（4 个 action × 5 种 mode × 8~8 个 arch 取值 + listen/listendll 全模式）+ `dl_test.go`；生成的客户端真能上线 |
| runner | 前端提示原文：plugins 目录即插件、内存加载 | `/runner/list` 与官方同格式 |
| setting | 原程序 `conf/setting.conf`（ini 风格） | `/setting/get|edit` 读写同一文件 |
| dashboard | 线上 `/dashboard/info` 的 41 个键 | 键集合与关键值全部一致 |
| remote | 离线文案实测：`/file/*` → `connection error`；`/terminal/shell` → `client is close` | 对拍 |
| geo/notify | 握手时百度 IP 归属地查询；conf 登记置 pending，第一条 main 触发钉钉→微信串行通知（不校验证书） | `notify_diff` 240/0 |

## 关键接口怪癖（踩过的坑，改代码别改回去）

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

## core 协议（已还原，`internal/core`）

抓包工具：`tools/probe/mitm.py`（中间人，按帧切分）+ `tools/hsprobe`（解帧、密钥探测）。
客户端 payload 本身就是一个 Go 程序，直接跑起来连到监听器上就能抓。

### 一条连接的完整流程（官方服务端 strace 实录）

时间轴是**官方服务端**自己 syscall 的实测值（不是从客户端反推的），一条 conf 连接
全长约 130ms、四笔 write 一发一帧：

```
t=0        accept
+0.9ms     read 82 字节            ← 客户端的两帧版本帧（一次读全）
+1.4ms     write 4 字节          ← 密钥帧的长度头（=60：12 nonce + 32 密文 + 16 tag）
+1.5ms     write 60 字节        会话密钥 "a89a…"(32 字节明文)
+1.6ms     read 60 字节          ← 客户端密钥 md5(它的身份)
+1.6ms     read 82 字节          ← 客户端接着发 4 字节 role："conf"
+1.7ms     write 4+29 字节        → 给 role 的 01 应答
+1.9ms     read 328 字节         ← 客户端发 conf JSON（"conf"+u32 长度+JSON）
+112ms     write 4+29 字节        → 01
+112ms     write 4+44 字节        → 16 字节 VerifyKey
+113ms     read 0                 ← 客户端关连接
```

* **每一帧都是两次 write**（先 4 字节长度头、再载荷），帧内间隔 ~150µs。合成一次写
  时客户端约一半的连接读完密钥就哑掉。
* 客户端**先发两帧版本帧**，两帧之间没有间隔；服务端读一次性拿到 82 字节。
* 密钥帧在收到版本帧之后 0.45ms 才写（我们的实现留 3ms，实测采纳率最高）。
* `sucs` 距密钥 **110ms**——那 110ms 官方在查 IP 归属地（`GET
  opendata.baidu.com/api.php?query=<ip>`），不是 sleep；这也是 `conf` 里
  `Location` 字段的来源。
* conf 的应答距 JSON 约 20ms（落库耗时），不是 2ms。

### `main` / `chan` 的存活方式

* `main`：客户端拿到 role 之后**一句话都不说**，服务端也不发（官方 25 秒的实录里
  这条连接之后一帧都没有）。
* `chan`：拿到 role 之后客户端**立刻做一次延迟探测**（`00` + 30 字节 RFC3339Nano
  时间戳，两次 write 一帧），服务端按下面的两帧回。探测完这条连接就静着等请求。
* 客户端每个周期**新开一条连接**、role 在 `main`/`chan` 之间轮换（官方实录
  40 秒 9 条：conf → main → chan → main → chan …，间隔 5~7 秒）。
* 客户端是"短连接轮询"，而且是**旧连接关掉才发新连接**：官方那边它自己 5~7 秒
  把 main/chan 换一轮。我们一开始把 role 连接一直挂着不放，结果客户端 14 分钟
  没再发过一条连接（`main` 就活 14 分钟）；改成 role 连接 3 秒后自己关，握手里
  程从 7 条/2 分钟涨到 240 条/2.5 分钟。
* 客户端开哪种 role 是它自己决定的，`main` 远多于 `chan`（实测 11 main / 0 chan
  的窗口也有）。所以请求能不能发出去，取决于恰好抓到一个 `chan` 窗口。
* **ping 应答是两帧，缺一不可**：客户端 `00+时间戳`（syscall 实录是 `W35 W58` 两笔
  写）→ 服务端回 `00+服务端时间` 再回 `08+客户端时间` → 客户端会再 `W35 W58` 把服务端
  时间回显一次。只回 00 时客户端的 syscall 序列停在读完我们两帧之后就没了。
  再回一帧 `08+服务端时间`）。但我们照抄过去客户端 **75ms 就关 chan**，只回 `00`
  反而抓到过 5 秒的 chan。三种变体（只 00 / 官方两帧 / 两帧都回显）实测都是
  75~82ms，所以默认用只回 00（`VSPING` 可切 0/1/2/3）。客户端偶发地会给一条
  长寿 chan（5s），请求只有在那种 chan 上才能跑完。
  `08 + 客户端那串时间`（原样回显，客户端据此算时差），之后客户端回一帧
  `08 + 服务端时间`，不用再理。少了后面那帧 08，chan 就活不长。
* **`VerifyKey` 必须稳定**：客户端每次 conf 的 JSON 里 `VerifyKey` 都是空串，它的
  身份放在握手的"客户端密钥"里（= md5(VerifyKey)）。所以服务端要按这个密钥（或
  HostName）认出老客户端、把**同一个** key 发回去。每轮都新发一个 key 的话客户端
  永远停在"刚登记"，只会反复发 conf，进不到 main/chan。

### 帧格式

```
[u32 LE 长度 N][payload]
payload = [12 字节 nonce][AES-256-GCM 密文 + 16 字节 tag]
key     = []byte(md5hex(salt))    ← 32 个 ascii 十六进制字符当 32 字节密钥（AES-256）
```

- `salt` 取监听器的 `EncryptSalt`；`/client/add` 手工拨号时没有监听器上下文，salt 取空串。
- 判定过程：S>C 第一条 60 字节帧用 `md5hex(salt)` 能过 GCM 认证、明文是 32 个十六进制字符；
  换任何别的派生（`md5(vkey)`、`sha256(...)`）都过不了认证。`salt` 不同就解不开（有单测钉住）。

### 握手

客户端先发版本帧，服务端收齐两帧、隔 1ms 再回会话密钥：

```
C>S  [u32 5]"4.9.3"        ← 版本帧，每条连接连发两次
S>C  [u32] 会话密钥        = md5hex("4.9.3")  ← 不是随机数，客户端会校验；整条连接只回一次
C>S  32 位十六进制          ← 客户端密钥 = md5hex(它手里的身份)，见下
S>C  "sucs"
```

几个实测细节，错一个客户端就不往下走：

* **会话密钥要等客户端的版本帧收齐了再发，并且隔 1ms**。连上就抢发、或者和第二帧
  版本帧同一毫秒写出，客户端多数连接都不解这一帧：strace 实录能看到它把 60 字节
  读走、然后既不回自己的密钥也不发 role，把连接挂到 5 秒超时。空等 1ms 之后
  "收到客户端密钥"的成功率从 ~10% 变成 100%。
* **客户端密钥 = md5hex(它手里的身份)**：第一次是 `md5hex(payload 里的 vkey)`，
  服务端回过 VerifyKey 之后就变成 `md5hex(VerifyKey)`。也就是说"客户端认了密钥"
  的判据是：下一条连接的客户端密钥从 `md5hex(vkey)` 变成了新的值。
* **`sucs` 要在客户端密钥之后停 68ms 再回**（官方抓包 17 条样本落在 65~79ms，
  一条 119ms，一条 3.1s）。
* **`01` 和 VerifyKey 这两帧必须连着发、落在同一个 TCP 段**，且距 conf JSON 约
  2.5ms（官方 2.3ms）。判据很直接——下一条连接的客户端密钥从 `md5hex(vkey)` 变成
  `md5hex(下发的 key)` 就是认了。
* **VerifyKey 必须是 `[0-9a-zA-Z]` 混排**（`randKey` 的字符集）。发纯小写十六进制
  时客户端照样读走、照样回下一帧，但就是不认这个 key；换回随机混排后立刻被采纳。
* **conf 回完不要主动关连接**：抢关会让客户端认不下 key，连带它后面的 chan 只活 100ms。
  交回读循环，客户端自己会关。
* 版本帧每连接连发两次，读的时候要跳过重复帧。

### 三种连接角色

握手之后客户端发一个 4 字节角色：

| 角色 | 用途 | 后续 |
|---|---|---|
| `conf` | 取配置 / 登记 | `S>C \x01` → `C>S "conf"+[u32 len]+Client JSON` → `S>C \x01` → `S>C 16 位 VerifyKey` |
| `main` | 主通道 | 保持长连接 |
| `chan` | 数据/延迟通道 | 每 10 秒一次探测 |

角色帧是对 `sucs` 的应答，不是自己定时发的——strace 实录：客户端读完 32 字节的
`sucs` 之后 200µs 内就写出角色帧；`sucs` 没到之前它一条 role 都不发。

客户端是**短连接**式的：`main`/`chan` 每组只活几秒就换一轮，`conf` 偶尔重开，
所以"在线"要留宽限（`offlineGrace = 90s`，最后一个连接断掉后再判离线）。

远端请求（`/api/file/*` 等）**只能走 `chan` 连接**：客户端在 `main` 上不回任何东西
（实测只有 io timeout）。`chan` 是客户端自己周期性开的，出现得稀疏，所以
`core.Request` 在 45 秒里循环 `waitChan`（2ms 轮询，chan 只活一百来毫秒，轮询一粗
就全错过）。

### 延迟探测（7 字节控制头）

```
[1B 类型][4B 流号 LE=0xffffffff][2B 长度 LE]   然后紧跟一帧 payload
类型 0x00：客户端带自己的时间戳；服务端**只回一条** 0x00 带服务端时间
类型 0x08：客户端把服务端时间回显回来，服务端不用再回
```

这条是个坑：抓包里官方除了 0x00 还会补一条 0x08（payload 是客户端自己的时间），
但照抄过去客户端**一收到 0x08 就把这条 chan 关掉**（实测存活 70~80ms）；只回 0x00
它能活 5s（实测 5.009s，多次复现）。远端请求要的就是这个窗口，所以实现里只回 0x00。

### 上传 / OSS / 终端 / 屏幕的线上格式（官方抓包实录）

| 接口 | 线上内容 |
|---|---|
| `/file/upload` | `Type:"Upload"`，`File:"<base64 文件内容>"`，`Z1:"<path/文件名>"`；HTTP 回 `{"code":0,"message":"success","url":"<Z1>"}`（**没有 type 字段**） |
| `/file/downloadtooss` | `Type:"OSS"`，**`Z1`~`Z4` 是四个 OSS 参数、`Z5` 是对象路径**（`"/"+target`）；没配 OSS 时客户端回 `bucket name  len is between [3-63],now is 0`，原样透传（槽位映射见第 10 轮） |
| `/terminal/shell` | `Type:"M"`（不是截图），在线回 `{"code":0,"message":"ok","result":""}`；离线文案是 `client is close` |
| `/terminal/ws` | WebSocket 桥：`06/01` 开流 → 参数帧 `{"ConnType":"terminal","Host":"v","Req":{"Pass":"v","Type":"terminal","Z1":"terminal"}}` → 之后两边都是**裸数据帧**（PTY 输出原样，客户端回显 `id\r\n` 也在里面） |
| `/screen/ws` | 同上，参数帧 `{"ConnType":"screen","Host":"","Req":{"Pass":"v","Type":"screen","Z1":"screen"}}`（注意 `Host` 是空串） |
| `/screenshot/get` | 类型码 **`S`**（`(*ScreenshotController).Get` 里 `ADRL X7, unk_143A9BA` + 长度 1）。不校验 id，直接发；返回 `{"image": base64}`。`M` 是终端/`terminal/shell` 的码，别混 |

WebSocket 的 token 官方三种都认：`?token=`、`token:` 头、`Sec-WebSocket-Protocol`（浏览器设不了自定义头，
前端用 query）。`internal/httpx/ws.go` 是一个零依赖的最小 WebSocket 实现（握手 + 分片 + ping/pong）。

### 隧道数据面的线上格式（官方抓包实录）

隧道端口接进来一条用户连接后，服务端在 `chan` 上开一条流，然后先发一帧**隧道参数**，
之后全是**裸数据帧**（没有 u32 长度、没有 `->|`）：

```text
S>C 06 <流号>                         开流
C>S 01 <流号>                         接受
S>C 03 <流号> <u16 204> + [u32 len][JSON]
     JSON = {"ConnType":"tcp","Host":"<目标>","LocalProxy":false,
             "RemoteAddr":"<用户地址>","Req":{"Pass":"","Type":"",...},
             "Option":{"Timeout":5000000000}}
S>C 03 <流号> <u16 17> + "hello-tunnel-data"     ← 裸字节
C>S 05 <流号> <已收> <窗口>                        ← 流控（每片回一次）
```

`ConnType` 就是隧道模式（tcp/udp/socks5/http），`Host` 是 `Target`，`RemoteAddr` 是用户
那一侧的地址。实现见 `internal/core/tunnel.go`（`ServeTunnel`）：开流 → 发参数帧 →
用户↔客户端双向泵数据（4081 一片），读到 EOF 就发 `07` 关流。

### /file/* 的类型码表（官方服务端抓包实录）

`Req.Type` 一个字母一个动作，`Z1/Z2` 是仅有的两个位置参数（Z3~Z5 恒空）：

| Type | 接口 | Z1 | Z2 |
|---|---|---|---|
| `A` | getdisk | `""` | `""` |
| `B` | ls | `path` | `""` |
| `C` | cat | `path+"/"+target` | `""` |
| `D` | touch | `path+"/"+target` | `""` |
| `D` | edit | `path+"/"+target` | `content` |
| `E` | rm / rmlist | `path+"/"+name`（rmlist 每个 name 一条） | `""` |
| `I` | mv | `path+"/"+target` | `path+"/"+to` |
| `J` | mkdir | `path+"/"+target` | `""` |
| `K` | modifytime | `path+"/"+target` | `time` |
| `L` | wget | `target`（客户端当 **URL** 用） | `path+"/"+target`（落盘路径） |
| `M` | terminal/shell | `command` | `""` |
| `S` | screenshot/get | `""` | `""` |
| `VI` | install/install | `""` | `""` |
| `VR` | install/remove | `""` | `""` |
| `Download` | downloadtoserver | `target`（绝对路径原样） | `"0"` |

几个反直觉的点，改代码别改回去：

* 路径一律用 `path+"/"+x` 直接拼、**不做 Clean**：`path=/tmp/vsd`、`to=/opt/dst`
  拼出来就是 `/tmp/vsd//opt/dst`（客户端的 `mv` 会照这个路径报
  `rename ...: no such file or directory`，官方原样透传）。
* `mv` 的 `to` 是**相对 path 的名字**，不是绝对路径（`to=vf2.txt` → `/tmp/vf2.txt`）。
* `wget` 的 URL 走 `target` 字段，客户端拿 Z1 当 URL、Z2 当落盘路径。
* 响应体是 `u32 长度 + "->|" + 内容 + "|<-"`；失败时内容是 `ERROR://<原文>`，
  官方把 `<原文>` 原样塞进 `message`（例如 `mkdir /tmp/x: file exists`）。
* 改型动作成功时内容就是单个 `1`，HTTP 层回 `{"code":0,"message":"success"}`。

### 开流前必须让客户端做完 ping 交换（实测）

`role` 一到，客户端会立刻发 `00 + 时间戳`；服务端必须回 `00（服务端时间）` 和
`08（把它的时间原样送回）`，它再回一帧 `08` 表示交换结束。**这期间不能干睡**——
我们的请求路径原来独占连接后 `sleep 3ms` 再开流，恰好把 ping 应答拖后，客户端等不到
回复就把 chan 关掉（表现：`06` 写不出去 / 写完只回一帧 ping 就 EOF）。

现在的做法：请求路径拿到连接后**持续读帧并应答 ping**，直到看见客户端的 `08`
（或 `VSPOSTOPEN` 毫秒超时）才发 `06`；`VSOPENWAIT` 控制等 `01` 的时长。

### 客户端连接的存活模型（strace 实测，决定了所有时序）

| 连接类型 | 存活时间 | 由此决定的做法 |
|---|---|---|
| 没拿到 role | 1.5s（我们主动收） | 及时关掉，客户端才会继续拨号 |
| `main` | role 之后 **75ms**（总 148ms） | 不用管 |
| `chan` | role 之后 **~1.5ms**（总 75ms） | `06`+请求必须**立刻、合成一次 write** 发出去 |

所以数据面的正确姿势是：`06 开流` 和请求首片拼成一次 `write` 在 role 之后立刻发出，
不等 `01`（等一趟往返就被关掉了）。`VSPIPE`/`VSONEWRITE` 默认开，`VSPOSTOPEN` 默认 0。

### 远端请求 / 应答（`/file/*` 走的就是这条）

一帧的载荷是 5 或 7 字节控制头 + 一帧密文；控制头里流号 u32 小端，请求从 1 递增。
官方抓包实录（一次成功的 `/file/ls`）：

```text
S>C  06 <流号>                       ← 服务端请求开流（5 字节）★ 不是 05
C>S  01 <流号>                       ← 客户端接受（5 字节）
S>C  03 <流号> <u16 长度> + 一帧      ← 请求片（03 = 最后一片）
        载荷 = [u32 长度][JSON]       ← 请求**没有** "->|" 前缀
C>S  05 <流号> <已收> <窗口>          ← 客户端报窗口（窗口恒 191996），收到请求后再报一次
C>S  04 <流号> <u16 长度> + 一帧      ← 应答分片（04 = 后面还有）
C>S  03 <流号> <u16 长度> + 一帧      ← 应答最后一片
        载荷 = [u32 长度]["->|"]数据["|<-"]   ← 应答才有标记
C>S  07 <流号>                       ← 客户端关流
```

两个曾把流程卡死的细节（都已修，别改回去）：

* **开流是 `06`**，`05` 只是"已收字节 + 窗口"的流控回报。发 05 等 01 会永远等不到，
  表现为 `流 N 等开流确认失败`。
* **`06` 要等 role 之后约 3ms 再发**：role 一到就发，客户端一律不理（`等开流确认失败`
  100%）；等它把 ping 交换（`00`/`08` 两轮）做完再发，`01` 立刻就回（实测 6/6 通过）。
  实现里是 `VSPOSTOPEN`，默认 3ms。
* **conf 回包的 `01` 和 `key` 之间要留 ~150µs**：间隔缩到 20µs 或把两帧并成一次
  write，客户端采纳率从 ~75% 掉到 ~5%。客户端是"一帧两次 write"地收的，节奏必须对上。
  表现为 `流 N 等开流确认失败`。
* **请求载荷不带 `->|` / `|<-`**，只有应答带。带上标记时客户端按 `[u32 长度]` 取 JSON，
  多出来的 3 字节会让它解析失败、直接关连接（表现为 `读取失败`）。

### 客户端登记

`conf` 里的 JSON 就是 `model.Client`（22 个字段，`ProsessName` 是伪装后的进程名）：

```json
{"Id":0,"IsConnect":false,"VerifyKey":"","Tp":"tcp","Addr":"","Remark":"","Status":false,
 "LocalIP":"172.17.0.3","UserName":"root","HostName":"782190b8c9f7","Location":"",
 "OsName":"linux_arm64","ProcessName":"core.bin","PingCheckTime":0,
 "NoStore":false,"NoDisplay":false,"MaxConn":0,"NowConn":0}
```

服务端补 `Addr`（对端 IP）、`Location`（离线环境是 `Unknown`）、`IsConnect=true`、`Status=true`，
`VerifyKey` 为空就新发一个 16 位随机串并插新行，非空就按它更新已有行（客户端第二次起会带上）。

## 客户端生成：接口矩阵与改写规则

前端一共 8 个生成页面，只有 6 个真对应服务端 action（`ebpf`/`script`/`diystage`/`index`
只是 SPA 页面路由，GET 掉进静态处理器回 404 空 body）。

| action | 参数（全部大小写敏感） | 说明 |
|---|---|---|
| `GET /api/download/stage?arch=&id=` | arch, id | loader，只支持 tcp/ws，其余模式回 `Stage support TCP/WS only` |
| `GET /api/download/stageless?arch=&id=&proxy=&upx=&vip=` | arch, id, proxy, upx | 完整核心 |
| `GET /api/download/shellcode?arch=&id=` | arch 带 `.bin/.c/.raw.txt/.exe` | 只支持 tcp/ws |
| `GET /api/download/dll?arch=&id=&upx=&proxy=` | arch 必须是 `windows_*.dll` | |
| `GET /api/download/listen?host=&port=&tp=&vkey=&salt=&arch=&upx=&ebpf=&listen=` | 不查监听器 | `ebpf=true` → `stageless/ebpf_<tp>_<arch>` 且配置槽 `e=true` |
| `GET /api/download/listendll?...同上` | 同上 | `ebpf` 被忽略 |
| `GET /api/download/dll\|listendll?arch=loader` | 无 id | 直接发 `script/dllLoader.go`（前端"下载 Loader"按钮） |

`arch` 就是资产文件名的一部分，**没有默认值**：漏写会得到
`open stage/tcp_windows_amd64: file does not exist` 这种与官方一致的回显；
id 缺失/非数字回 `id is null`，id 不存在回 `not found`。

### 资产与命名

`tools/extract_assets.py` 从官方二进制里把 go:embed 的 89 个模板 + 整套前端抽出来（440MB），
命名规则 `<kind>/<mode>_<arch>`。kind 与可用 mode：

| kind | mode | arch |
|---|---|---|
| stage | tcp / ws | 8 个平台（windows 带 `.exe`） |
| stageless | tcp/ws/kcp/dns/oss + `ebpf_tcp`/`ebpf_ws` | 同上（ebpf 只有 linux_arm64/amd64） |
| shellcode | tcp / ws | `windows_amd64`/`windows_i386` × `.bin/.c/.exe/.raw.txt` |
| dll | tcp/ws/kcp/dns/oss | `windows_amd64.dll`/`windows_i386.dll` |
| script | dllLoader.go / linux.sh / windows.bat | — |

### 两种改写规则

1. **小载荷（stage、shellcode 的 .bin/.c/.raw.txt）**：模板里有一组 4 字节地址占位
   `\x01\x01\x01\x01`…`\x08\x08\x08\x08`（注意第 2 组是 `\x09` 不是 `\x02`）
   和 2 字节端口占位 `\xD9\x03`。地址按「host 字符串 NUL 补齐 32 字节后按 4 字节切块」写入，
   端口写大端 2 字节；ws 模式的 host 从 `ws://host:port/path` 里取。地址非法时先回 net 的
   原始文案（`missing port in address`），**不会**先去找模板。
2. **带配置槽的载荷（stageless、dll、shellcode.exe、listen、listendll）**：
   每份模板里恰好有一处 `0x5000` 个 `0x19` 的填充区，就写这里：

```
[16B key = md5(vkey)][0x4FF0 AES-128-CBC(json + 0x00 填充)]   iv = key
json: {server, type, vkey, proxy, salt, l, e, d, h}
```

字段来源：`server/type/vkey/salt/d/h` 取自监听器（`listen` 路径取显式参数，`d/h` 固定 30/10、
`l=true`，`e=ebpf`）；`dns/doh/dot` 特殊——`server` 写 `PublicDNS`、`proxy` 写 `DNSDomain`。

`.c` / `.raw.txt` 由打完补丁的 `.bin` 现场生成（C++ 壳 + `\xNN` 转义 / 小写 hex 串）。
下发方式也分两种：≤1MB 手写响应，>1MB 走 `http.ServeContent`（因此带 `Accept-Ranges`、
`Last-Modified`，官方分界点落在 35KB~4.6MB 之间，89 份资产里没有这段的样本）。

**端到端验证**：用重建版生成的 `stageless`(7.4MB, arm64) 与 `stage`(10.7KB) 在容器里执行，
都在原程序侧上线：

```
11 gen_core  online=true   12 [kworker/0:2] online=true   ← stage loader 的伪装进程名
```

### 服务端 stage loader 下发协议（第 137 轮，`internal/core/stage.go`）

stage 载荷（`/api/download/stage?arch=&id=` 下发的 3.5KB Windows PE / 9.8KB Linux ELF 等）本身不带配置槽，只把 `ConnectAddr` 写进地址/端口占位；运行后连上监听端口，先发 **40 字节**：

```text
magic[6]   平台/架构 magic，如 "w64   " / "w32   " / "l64   " / "l32   " / "a64   " / "a32   " / "d64   " / "m64   "
port[2]    大端端口（服务端不校验，忽略）
host[32]   NUL 填充地址（服务端不校验，忽略）
```

官方 4.9.3 服务端在每个 TCP/WS 监听接入时先识别这 6 字节 magic（不可能与正常 VShell 帧头 `u32 小端长度` 碰撞），命中后按 magic 选模板并写入监听器配置槽（**固定 `d=30,h=10`**，`server=ConnectAddr`、`type=监听器模式`、`vkey`、`proxy=""`、`salt`、`l=false`、`e=false`）：

| magic | 模板 |
|---|---|
| `w64   ` | `shellcode/<mode>_windows_amd64.exe`（反射加载器，带配置槽） |
| `w32   ` | `shellcode/<mode>_windows_i386.exe` |
| `l64   ` / `l32   ` | `stageless/<mode>_linux_amd64` / `_linux_i386` |
| `a64   ` / `a32   ` | `stageless/<mode>_linux_arm64` / `_linux_arm` |
| `d64   ` / `m64   ` | `stageless/<mode>_darwin_amd64` / `_darwin_arm64` |

模板整体逐字节 **XOR `0x99`** 后原样写回连接并关闭；stage loader 收完、XOR `0x99` 还原、映射执行，即得到完整客户端（进程名保持 loader 自身）。未知 magic 直接关连接；host/port 字段即使与监听器不一致也照样按 magic 下发（与原程序实测一致）。

重建版实现要点：`serve()` 在创建 `session` 前用 `bufio.Reader.Peek(4)` 分流（前 4 字节匹配 `w64 `/`l64 ` 等前缀才接管，否则原样交给正常握手，不消费任何字节）；`internal/core/stage_test.go` 覆盖请求解析、模板、配置槽与 XOR；同一监听器配置下与官方 4.9.3 服务端响应 **5,105,152 字节逐字节一致**。

## 高延迟链路（Tailscale DERP / 跨地域转发）

协议对 RTT 敏感：客户端连接密钥可能在 `sucs` 后一个 RTT 才到，服务端在 `dispatch`
里异步补收；开流确认默认等 10s（`VSOPENWAIT`），失败不换流号重试（`VSOPENTRY`），
避免迟到的旧 `01` 错配新流。main 连接读空闲默认 1h（`VSDIE`），chan 仍 700s。
请求等待可用 chan 默认 20s（`VSWAIT`）；响应阶段空闲超时 90s（`VSRESPTIMEOUT`）。
`ServeStream` 的加密连接不做明文 coalesce；每条流只发一帧 07；读循环必须先读完
已读帧头的载荷再交还读权。屏幕 WS 服务端→浏览器发 binary 帧（gzip JPEG）。

