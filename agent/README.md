# vshell-agent（载荷源码）

> **本仓库说明**：`agent/` 源码与文档来自参考项目 `xiaoliuhua2/vshell`（MIT License，见 `agent/LICENSE`），作为可选的载荷模板重建源码随仓库附带；服务端默认仍使用 `_assets/` 官方提取模板，自建产物说明见根目录 `OWN_PAYLOAD.md`。


`agent/` 是 VShell 4.9.3 重建项目的载荷（客户端）源码：**独立 Go 模块（`module core`，Go 1.20，零第三方依赖）**，用于生成与重建版服务端（并与原版 4.9.3 协议兼容）的各类载荷模板。

- 源码即模板生成器：编译产物内嵌一处 20480 字节的 `0x19` 配置占位区，服务端下载/Stage 时填入配置后下发；
- 模板形态：stageless、Stage（Linux memfd / Windows PIC / Darwin PIC）、Windows Shellcode、Windows DLL、双模式 RDI `.exe`、eBPF 正向载荷；
- 支持平台：`linux_{amd64,i386,arm,arm64}`、`darwin_{amd64,arm64}`、`windows_{amd64,i386}`；
- 传输：`tcp` / `ws`（wss）/ `kcp` / `dns` / `doh` / `dot` / `oss`，以及正向 listen 模式与 eBPF XDP 敲门；
- 全量模板一键构建见 [../OWN_PAYLOAD.md](../OWN_PAYLOAD.md)。

---

## 目录结构

```
agent/
├── cmd/
│   ├── vshell-agent/        # 统一 agent 入口（包含全部传输；Makefile 默认使用）
│   ├── vshell-agent-dll/    # c-shared DLL 入口（init 中启动）
│   ├── corebin/             # 按 proto_* 标签裁剪传输的入口（build_own_assets.py 使用）
│   └── corebin-dll/         # 按 proto_* 标签裁剪传输的 DLL 入口
├── internal/agent/          # 核心实现（见下表）
├── stage/                   # C 语言 Stage 小体积加载器（stage_linux.c / stage.c + build.sh）
├── shellcode/               # NASM PIC 加载器（sc64.asm / sc32.asm）与模板生成脚本
│   ├── build.sh             # 构建 .bin（nasm）
│   ├── gen_shellcode.py     # 由 .bin 派生 .raw.txt 与 .c
│   ├── build_templates.py   # 构建 Windows shellcode + Stage .exe（自动枚举占位碰撞）
│   └── build_darwin_pic.py  # 构建 Darwin 纯 PIC Stage（最小静态 Mach-O）
├── loader/                  # RDI 反射加载器（loader.c + prefix_x64/x86.asm + build_loader.sh）
├── ebpf/knock.bpf.c         # XDP 敲门 BPF 源码（零系统头依赖）
├── scripts/
│   ├── build_own_assets.py  # 一键构建 91 个全量模板 + manifest.json
│   ├── make_dual_pe.py      # 双模式反射加载 PE 封装
│   ├── scrub_symbols.py     # 包路径/类型名字符串等长随机化
│   └── strcrypt/            # Go AST 字符串字面量加密工具
├── tools/
│   ├── checktmpl/           # 校验模板恰好内含 1 处 20480B 配置占位区
│   └── fillcfg/             # 开发用：按 JSON 配置填充模板生成可运行载荷
├── Makefile
├── build_dll.sh
└── go.mod                   # module core, go 1.20
```

`internal/agent/` 主要文件：

| 文件 | 作用 |
|---|---|
| `config.go` | 配置区解密（`MD5(vkey)` + AES-128-CBC），字段与协议一致 |
| `transport*.go` | 各传输的拨号/监听实现（按 `proto_{tcp,ws,kcp,dns,oss}` 标签裁剪），`proxy.go` 支持 HTTP CONNECT / SOCKS5 |
| `kcp_core.go` / `kcp_fec.go` / `kcp_rs.go` / `kcp_session.go` / `kcp_autotune.go` / `kcp_compat.go` | KCP + FEC 客户端实现（编码器保持原版不清 padding，解码器清零 padding） |
| `dns_transport.go` / `oss_transport.go` | KCP over DNS（dns/doh/dot）、对象存储轮询隧道 |
| `encstream.go` / `proto.go` | AES-256-GCM 加密流与协议编码 |
| `mux.go` / `rpc.go` | chan mux 多路复用与 RPC 分发 |
| `runner.go` / `listen.go` / `listen_loop_*.go` | 主流程：反向接入与正向 listen 模式状态机 |
| `tunnel.go` / `p2p_provider.go` | 隧道数据面与 P2P 提供者 |
| `fileops.go` / `terminal.go` / `pty_*.go` | 文件 RPC、Shell、交互式终端（Linux/macOS PTY，Windows ConPTY） |
| `capture_*.go` / `screen.go` / `screen_control.go` / `input_*.go` | 截图（Windows GDI / Linux X11 / macOS screencapture）、屏幕流与键鼠控制注入 |
| `plugin_*.go` / `service_*.go` / `oss_upload.go` | 插件运行、服务安装/卸载、对象存储上传 |
| `ebpf_linux.go` / `sysinfo.go` / `util.go` | eBPF XDP 加载、系统信息采集 |

---

## 构建

### 使用 Makefile

```bash
cd agent
make linux-amd64          # dist/stageless/{tcp,ws,kcp,dns,doh,dot,oss}_linux_amd64
make linux-amd64-install  # 同上并覆盖到 ../assets/embed_fs/stageless（先备份）
make windows-amd64        # dist/stageless/*_windows_amd64.exe
make windows-386          # dist/stageless/*_windows_i386.exe
make stage                # 需 gcc + mingw-w64，产物 dist/stage/*
make dll                  # 需 CGO + mingw-w64，产物 dist/dll/*
make shellcode            # 需 nasm + python3，产物 dist/shellcode/*
make test
```

> Makefile 默认构建统一入口 `./cmd/vshell-agent`（含全部传输），产物按模式名复制为多个模板文件；`build_own_assets.py` 则用 `./cmd/corebin` 按 `-tags proto_<mode>` 分别裁剪构建，体积更小、单个模板只含一种传输实现。

### 使用构建脚本（全量 91 个模板）

见 [../OWN_PAYLOAD.md](../OWN_PAYLOAD.md) 第 2 节：

```bash
python3 agent/scripts/build_own_assets.py --agent-dir agent --out own_assets --work /tmp/own_assets_work
```

### 编译标签与平台约束

- 传输裁剪标签：`proto_tcp`、`proto_ws`、`proto_kcp`、`proto_dns`（含 doh/dot）、`proto_oss`；不带标签时为统一全传输版本（`transport_dial_all.go` / `listen_loop_all.go`）。
- eBPF 加载器：`linux && proto_ebpf`（仅 `ebpf_{tcp,ws}_linux_{amd64,arm64}` 模板使用 `-tags "proto_<tp> proto_ebpf"`）。
- Windows 模板默认加 `-H windowsgui`（GUI 子系统，无控制台窗口），与原件 PE subsystem 一致。
- Stage / DLL / Shellcode / Darwin 模板的交叉工具链要求见 OWN_PAYLOAD.md 第 2 节。

### 开发辅助工具

```bash
# 校验模板中恰好有 1 处 20480B 的 0x19 配置占位区
go run ./tools/checktmpl dist/stageless/tcp_linux_amd64

# 按 JSON 配置直接填充模板，生成可运行的调试载荷
go run ./tools/fillcfg \
  -in dist/stageless/tcp_linux_amd64 \
  -out /tmp/agent-debug \
  -config '{"server":"127.0.0.1:9999","type":"tcp","vkey":"...","salt":"...","d":30,"h":10}'
```

---

## 模板与配置机制

- 模板文件名与服务端约定一致：`stageless/{mode}_{platform}`（Windows 带 `.exe`，32 位用 `windows_i386`）、`dll/{mode}_{platform}`、`stage/{mode}_{platform}`、`shellcode/{mode}_{platform}{.bin,.c,.raw.txt,.exe}`。
- 配置区：模板中连续 `0x19`×20480；服务端替换为 `16B MD5(vkey) + AES-128-CBC(JSON)`，`MD5(vkey)` 同时作为 key 与 IV，JSON 右侧 `\0` 补齐：

```json
{"server":"host:port","type":"tcp|ws|kcp|dns|oss","vkey":"...","proxy":"","salt":"...","l":false,"e":false,"d":30,"h":10}
```

| 字段 | 说明 |
|---|---|
| `server` | 服务端地址（`host:port`；`ws` 可为 `ws://host:port/path` 或裸 `host:port`） |
| `type` | 传输类型：`tcp` / `ws` / `kcp` / `dns`（含 doh/dot）/ `oss` |
| `vkey` | 认证密钥（服务端注册后下发新 `VerifyKey`，agent 保存用于重连） |
| `proxy` | 代理：`http://[user:pass@]host:port`（CONNECT）或 `socks5://[user:pass@]host:port` |
| `salt` | 传输加密盐（`md5hex(salt)` 为 AES-256 密钥；KCP 另用于 Salsa20/AES 派生） |
| `l` | 正向 listen 模式（agent 监听 `server`，等待服务端 `Client.Add` 拨入） |
| `e` | 正向模式启用 eBPF XDP 敲门 |
| `d` / `h` | 断开超时（秒）/ 心跳间隔（秒），空闲看门狗超时 `max(d*h, 30s)` |

---

## 协议与能力

### 连接与注册

- 反向模式：连接 `server` → `4.9.3` 握手帧 → 32B MD5 回显 → `MD5-hex(vkey)` 认证 → `conf` 注册（保存服务端下发的 16B 新 `VerifyKey`）→ 建立 `main`（心跳）与 `chan`（mux）会话；断线自动重连，遇 `vkey` 拒绝自动重新 `conf`。
- 正向 listen 模式（`l=true`）：监听 `cfg.Server`（tcp 加密流 / ws HTTP Upgrade 后加密流 / kcp Salsa20+FEC 10/3），接受服务端 `Client.Add` 拨入并反向完成双握手；按状态选择 `conf` / `main` / `chan`。
- `main` 会话：握手后不发送业务数据（按协议仅维持连接）；`chan` 会话：mux 多路复用，心跳立即发一次 + 每 5s，payload 为 UTC RFC3339Nano；识别 4 字节 `clse` 优雅关闭并重连。

### 传输

| 类型 | 说明 |
|---|---|
| `tcp` | TCP + AES-256-GCM 加密流（key=`md5hex(salt)`） |
| `ws` / `wss` | 标准 WebSocket Upgrade 后走加密流；`wss` 跳过自签证书校验 |
| `kcp` | UDP + KCP（150/3 FEC）+ AES/Salsa20；编码器保持原版不清 padding，解码器清零 padding 以兼容服务端修复 |
| `dns` / `doh` / `dot` | KCP over DNS：QNAME base32 编码 + TXT 应答，投递方式分别为 UDP / HTTPS POST `application/dns-message` / TLS 2B 长度前缀；`server`=PublicDNS、`proxy`=DNSDomain |
| `oss` | 对象存储轮询虚拟 PacketConn + KCP（AES(md5(salt))、无 FEC）；`logo` 握手后以 `<md5(key)>w.jpg` / `r.jpg` 逐帧 PUT/轮询 |

### 管理 RPC

| 指令 | 功能 |
|---|---|
| `A` | `getdisk`（Windows `GetLogicalDrives` → `C:D:...`，Linux `/`） |
| `B` / `C` / `D` | `ls` / `cat` / 写文件（edit、touch） |
| `E` / `I` / `J` / `K` | `rm` / `mv` / `mkdir` / `modifytime` |
| `L` | `wget` |
| `Upload` / `Download` | 文件上传（base64 追加）/ 下载（1MB 原始块，`<--end` 结束） |
| `M` | 非交互 Shell（Linux `/bin/sh -c`；Windows `cmd /c`，原始 GBK 由服务端转 UTF-8） |
| `Terminal.Ws` | 交互式终端：Linux/macOS PTY、Windows ConPTY（UTF-8 + ANSI，不可用时回退管道 cmd） |
| `S` | 截图，返回 base64 JPEG（quality：`big`=90 / `normal`=75 / `small`=55） |
| `screen` raw 流 | 持续抓屏 → JPEG → 每帧独立 gzip member；同时解析前端鼠标/键盘控制 JSON（移动/点击/按键/滚轮/组合键/离开）并注入 |
| `OSS` | `File.DownloadToOSS`：按 aliyun-sdk-go v3.0.2 行为 PUT 上传（V1 HMAC-SHA1 签名） |
| `PluginRun` | Linux：ELF 临时文件执行；`.so` 走 memfd + `LD_PRELOAD`；Windows：Donut 载荷注入挂起宿主进程（`QueueUserAPC`） |
| `VI` / `VR` | 安装/卸载系统服务（Linux systemd / Windows 服务 / macOS launchd） |
| `DSELF` / `EXIT` | 删除自身 / 退出 |

### 平台实现要点

- **Windows**：GDI 抓屏（`SetProcessDPIAware` + `BitBlt` + `GetDIBits`）、`GetLogicalDrives`、ConPTY 交互式终端、`SetCursorPos` / `mouse_event` / `keybd_event` 注入、advapi32 服务管理、Donut 插件注入。
- **Linux**：X11 原生协议截图（`GetImage ZPixmap`，支持 32/16/24bpp、LSB/MSB）与键鼠注入（`XWarpPointer` + XTEST FakeInput + `GetKeyboardMapping`）、PTY 终端、systemd 服务、插件 ELF/`.so` 预加载。
- **macOS**：`screencapture` 截图、`osascript` 键鼠注入、PTY 终端、launchd 服务、`DYLD_INSERT_LIBRARIES` 插件加载（已实现，未真机验证）。
- **eBPF**：`ebpf/knock.bpf.c` XDP ingress 解析 IPv4/TCP，识别 5 字节敲门魔数 `66 32 87 88 99` 并按状态机放行源 IP；用户态纯 Go 加载（原生 `bpf()` syscall + rtnetlink 挂载 generic XDP）。

---

## 验证情况

- **Windows（Win11 x64 真机，含 WOW64 运行 i386）**：stageless（tcp/ws/kcp/dns/oss）上线、getdisk、文件全套 RPC、1.1MB upload、shell（ASCII + 中文）、截图、screen 流、键盘/鼠标控制、交互式终端（ConPTY，严格 UTF-8 客户端）、PluginRun（返回插件输出并收到参数）、listen 正向模式（tcp/ws/kcp）全部 PASS。
- **Linux（amd64 真机 + i386/arm/arm64 经 qemu-user-static，Xvfb 无头环境）**：tcp/ws/kcp/dns/doh/dot/oss 上线、getdisk、shell、截图、screen 流、屏幕控制注入、PluginRun（ELF / `.so`）、listen 正向模式、eBPF 敲门后 `Client.Add` 上线全部 PASS。
- **Stage / Shellcode / DLL / 双模式 PE**：Linux memfd Stage、Windows Stage（tcp/ws × amd64/i386）、Shellcode `.bin/.c/.raw.txt`、DLL（stageless 与 listenDll）、双模式 RDI `.exe` 经公开下载 / 直连 loader 均验证上线；与原版 4.9.3 双向互通PASS。
- **单元测试**：`go test ./...` 覆盖配置解密、mux、DNS/OSS 传输、listen 状态机、PTY、键鼠映射/坐标缩放、隧道等。

### 已知限制

1. **Darwin 载荷**（stageless / Stage / DLL 类）：交叉编译与结构校验通过，无 macOS 真机，未做运行验证。
2. **Windows doh/dot 模板**：需信任自签根证书或公网 DoH/DoT，未真机验证。
3. **`.NET` 插件**：与普通插件同一 Donut 注入路径，未单独验证；Windows 服务安装成功路径需管理员权限，未实测。
4. **P2P 打洞**：仅做基础 UDP 探测/隧道转发，未完整复刻原版 NAT 状态机。
5. **eBPF**：仅 `linux_{amd64,arm64}`；挂载失败时自动退化为普通 listen。
6. **Windows 交互式终端**：依赖 ConPTY（Win10 1809+），更旧系统回退为管道 cmd（GBK 由服务端适配）。
7. `TestWindowsInputCursor` 依赖显示器 DPI：100% 缩放下通过；非 100% 缩放下测试先取逻辑分辨率而实现会切 DPI-aware，会误报（功能本身正常）。

---

## 相关文档

- [../README.md](../README.md)：项目总览、服务端构建与运行、配置说明
- [../OWN_PAYLOAD.md](../OWN_PAYLOAD.md)：全量模板构建、各载荷机制还原与验证矩阵

> 本项目仅用于已获授权的安全研究、靶场复现与防御检测。
