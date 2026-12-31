# 载荷模板（own_assets/）说明

> **本仓库说明**：本文档与 `agent/` 载荷源码随参考项目 `xiaoliuhua2/vshell` 引入（MIT License，见 `agent/LICENSE` 与 `THIRD_PARTY_NOTICES.md`），用于从源码重建与原版机制兼容的 91 个载荷模板到 `own_assets/`。本仓库服务端默认仍使用 `_assets/` 官方 4.9.3 提取模板（保证逐字节对拍），不会自动覆盖；如存在 `own_assets/stageless/` 会自动优先使用，也可通过 `-assets <dir>` 或环境变量 `VSHELL_ASSETS` 显式指定。

本目录文档说明如何用随仓库附带的 `agent/` **载荷源码**（来自参考项目，MIT）一键生成 VShell 4.9.3 协议的全量载荷模板库（`own_assets/`），以及每类载荷的底层机制。

- 所有模板均由本仓库 `agent/` 源码编译/生成，**不读取、不复制任何原版模板二进制**；
- 模板文件名集合与原版 `_assets/`（原 `assets/embed_fs/`）的 **91 个模板 1:1 完全一致**（见下表），另附 `manifest.json` 记录每个文件的大小、sha256 与构建耗时；
- 生成结果直接适配本重建版服务端：服务端按原版「模板部署 + 运行时填配置」机制工作，**不需要在每次下载载荷时现跑编译器**，也不修改服务端代码（协议填充、XOR、下载路由沿用现有实现）。

---

## 1. 模板清单

| 目录 | 数量 | 内容 |
|---|---|---|
| `stage/` | 16 | 4 个 Windows PIC Stage `.exe` + 8 个 Linux memfd Stage（tcp/ws × linux_{amd64,i386,arm,arm64}）+ 4 个 Darwin 纯 PIC Stage（tcp/ws × darwin_{amd64,arm64}） |
| `shellcode/` | 16 | 4 个双模式 RDI Agent `.exe`（tcp/ws × windows_{amd64,i386}）+ 对应 4 个 `.bin` + 4 个 `.c` + 4 个 `.raw.txt` |
| `stageless/` | 44 | tcp/ws/kcp/dns/oss × 8 平台（linux_{amd64,i386,arm,arm64}、darwin_{amd64,arm64}、windows_{amd64,i386}）共 40 个纯 Go Agent + 4 个 eBPF 正向 XDP 载荷（`ebpf_{tcp,ws}_linux_{amd64,arm64}`） |
| `dll/` | 10 | tcp/ws/kcp/dns/oss × windows_{amd64,i386}（c-shared DLL） |
| `script/` | 4 | `linux.sh` / `windows.bat` / `dllLoader.go` / `go.mod`（与原版格式与占位 token 对齐） |
| `bin/` | 1 | `upx_linux_amd64`（上游开源 UPX，从 apt 包提取，不修改系统安装状态） |
| `manifest.json` | 1 | 全部文件的 path / size / sha256 清单 |

- 58 个二进制模板（stageless + dll + shellcode `.exe`）各含**唯一 1 处** `0x19`×20480B 配置区；
- 16 个 Stage / shellcode 占位模板各含**唯一 1 组** `host_ph` / `port_ph` 占位（编译脚本自动断言）。

---

## 2. 一键构建

构建脚本：`agent/scripts/build_own_assets.py`（在 Linux 构建机上执行，已在 Ubuntu 24.04 x86_64 验证）。

**依赖工具**

- Go 1.22+、Python3、nasm、clang（需支持 `-target bpfel`）
- mingw-w64：`x86_64-w64-mingw32-gcc`、`i686-w64-mingw32-gcc`
- C 交叉编译器（Linux Stage）：本机 `gcc`（amd64）、`i686-linux-gnu-gcc`、`arm-linux-gnueabihf-gcc`、`aarch64-linux-gnu-gcc`
- `apt-get download` 与 `dpkg-deb`（用于提取官方 `upx-ucl` 包内的 UPX 二进制，不修改系统已安装的软件包状态；也可用 `--upx-bin` 指定预置二进制离线构建）

**执行**

```bash
python3 agent/scripts/build_own_assets.py \
  --agent-dir agent \
  --out own_assets \
  --work /tmp/own_assets_work
```

| 参数 | 说明 |
|---|---|
| `--agent-dir` | `agent/` 源码目录（必填） |
| `--out` | 输出目录（必填）；若已存在会先清空重建，只操作该目录 |
| `--work` | 构建中间目录（默认自动创建临时目录） |
| `--go` / `--go-win` | Go 工具链路径（Windows 模板可单独指定低版本 Go，如 1.20.14） |
| `--upx-bin` | 预置 UPX Linux amd64 二进制路径（离线构建） |
| `--no-strcrypt` | 关闭 AST 字符串字面量加密（仅调试用） |

**构建流水线**（脚本内自动完成）

1. 用 `clang -target bpfel` 编译 `agent/ebpf/knock.bpf.c` 为 `knock.bpf.o`，供 `go:embed` 嵌入（该生成文件已加入 `.gitignore`）。
2. 默认先将 `agent/` 复制到临时目录并运行 `agent/scripts/strcrypt`（Go AST 字符串字面量加密），不污染源码树。
3. 按编译标签 `proto_{tcp,ws,kcp,dns,oss}` 分别构建 stageless / DLL，使每个模板只内联对应传输实现。
4. 二进制后处理：擦除 Go buildinfo 魔数、`-trimpath` + `-s -w -buildid=`；`scripts/scrub_symbols.py` 对包路径/类型名字符串做等长随机化；Windows PE 去除空 `.symtab` 节。
5. 构建 Windows Shellcode（NASM + `build_templates.py`）、RDI 加载器（`loader/build_loader.sh`）、双模式 PE（`make_dual_pe.py`）、Linux / Darwin Stage、脚本模板与 UPX。
6. 全部占位唯一性断言通过后生成 `manifest.json`。

实测全量构建约 2 分钟。

---

## 3. 部署与使用

### 方式 A：使用重建版服务端（推荐，免重编）

重建版服务端支持运行时指定模板目录；且默认自动检测：命令行 `-assets` → 环境变量 `VSHELL_ASSETS`（作为默认值）→ 工作目录下存在 `own_assets/stageless/` 时使用 `own_assets/` → 最后回退 `_assets/`。

```bash
./rv -conf conf -db db/data.db -assets /path/to/own_assets -port 8083
```

这样 Web 面板、API、`GET /?` 公开下载、Listener 直连 6B token 下载、`/slt` 等一键脚本路径与原版完全一致。

### 方式 B：放入默认模板目录

将 `own_assets/` 下的 6 个子目录复制到 `_assets/`（建议先备份官方模板，不要把 `manifest.json` 当作模板使用），或启动时用 `-assets` 指向它。

### 可选：doh / dot 模板

`build_own_assets.py` 产出沿用原版模板清单（`tcp/ws/kcp/dns/oss`）。如需 `doh` / `dot` 监听器下载模板，可把对应平台的 `dns_*`（或重新以 `-tags proto_dns` 构建的二进制）复制命名为 `stageless/doh_{platform}`、`stageless/dot_{platform}` 放入模板目录。

---

## 4. 各类载荷的底层机制

### 4.1 配置区与 Stage 占位格式

- **配置区**：20480B（`0x5000`），模板中为连续 `0x19`×20480。服务端替换为 `MD5(vkey)` 原始 16 字节（同时作为 AES-128-CBC 的 key 和 IV）+ 密文 20464B；JSON 键顺序为 `server,type,vkey,proxy,salt,l,e,d,h`，右侧 `\0` 补齐。
- **Stage 占位**：32B 主机占位拆成 8 组 4 字节 `01*4, 09*4, 03*4, 04*4, 05*4, 06*4, 07*4, 08*4`（服务端 `padHost32` 右侧 `\0` 补齐）；端口占位为 `d9 03` 替换为 2 字节大端端口。
- **编码流约定**：服务端下载 shellcode / Stage 下发的 agent 流按原版逐字节 `XOR 0x99`（请求带 `encode=false` 时按服务端原逻辑处理）。

### 4.2 Windows PIC Stage（`agent/shellcode/sc64.asm`、`sc32.asm`）与 Stage `.exe`

- 纯平坦 PIC（NASM `-f bin`），仅导入 `kernel32.dll` 与 `ws2_32.dll`（自解析 PEB 导出的模块/函数地址，不依赖 IAT 表偏移）；Stage 外壳用 `-nostdlib` 自定义入口，避免导入表 hint 字节与端口占位 `d9 03` 碰撞。
- TCP 分支：直接 `VirtualAlloc` RWX 缓冲 → `recv` 接收 XOR 流 → 原地 XOR `0x99` → `call` 页对齐首地址执行。
- WS（HTTP）分支：构造 `GET /?a=w64|w32&h=...&t=ws_&p=... HTTP/1.1` → 解析 `Content-Length` 与 `\r\n\r\n` 头长 → 把 body 前移到 `VirtualAlloc` 页对齐基址 → XOR `0x99` → 调用。
  - 关键点： 双模式 PE 的 `MZ` 跳转桩要求入口基址 16B/页对齐；直接 `call` 到非对齐的 body 偏移会触发 `0xC0000005`。
- Stage 外壳 `.exe`（4608B / 5120B）：将 `.bin` PIC 字节嵌入 `-nostdlib` C 外壳 `.data` 并在入口调用；`shellcode/build_templates.py` 自动枚举 `EXTRA_PAD` 消除 `ret` 后不可达区的意外占位碰撞。
- 实测下载后全程内存执行，不落临时 `.exe` 文件。

### 4.3 双模式 `shellcode/*.exe` 与 RDI 加载器（`agent/loader/`、`agent/scripts/make_dual_pe.py`）

`shellcode/` 下 4 个 `.exe`（tcp/ws × windows_amd64/i386）是**同一文件既可当普通 PE 运行，也可被 Stage 或内存执行代码直接 `call` 首地址加载**的双模式载荷：

1. 纯 Go `CGO_ENABLED=0` 交叉编译的 Windows Agent PE 经 `make_dual_pe.py` 重排节区使 `PointerToRawData == VirtualAddress`，按页对齐扩展出 `SizeOfImage`，在 PE 尾部附加编译好的 PIC RDI loader。
2. 文件头改为  DOS 跳转桩（以 `4D 5A 90 90 E8...` 开头，保持 `MZ` 签名合法且作为 x64 指令解码可获取当前镜像基址）。作为普通 PE 运行时由系统加载器加载；被 `call` 到首地址时进入该桩跳转到尾部 loader。
3. RDI loader（`loader/loader.c` + `prefix_x64.asm` / `prefix_x86.asm`，`-nostdlib` 编成 PIC `.bin`）解析自身 NT 头、映射节区、做重定位、解析导入表、处理 TLS 回调与 `.pdata` 异常表注册（`RtlAddFunctionTable`），最后跳转 Go 入口。
4. 服务端分发路径对应关系：
   - `shellcode/` 下 4 个双模式 `.exe` 用于 `GET /?` 非 stage 分支与直连 6 字节 token loader：服务端填入 20480B 配置区后下发。
   - `shellcode/` 下的 `.bin` / `.c` / `.raw.txt`（面板 `/api/download/shellcode` 使用）对应 4.2 的 PIC 下载 stager 三种输出形态（平坦字节数组 / C 数组 / 十六进制文本），下载执行后进入内存 RDI 流程。

### 4.4 Linux 与 Darwin Stage（`agent/stage/`、`agent/shellcode/stage_darwin_*`）

- **Linux Stage**（8 个，`agent/stage/stage_linux.c` 交叉 gcc 编译）：纯 syscall freestanding，零 glibc 动态依赖（静态 ELF、无 INTERP），支持 IPv4 直连与 UDP DNS A 解析；收流后 `memfd_create` 创建匿名内存文件并 `execveat(AT_EMPTY_PATH)` 直接执行，`argv[0]` 伪装为 `[kworker/0:2]`；memfd 不可用时回退写 `/tmp/.vs<pid>`（失败立即 unlink）。
- **Darwin Stage**（4 个，`stage_darwin_x64.asm`、`stage_darwin_arm64.s` + `build_darwin_pic.py`）：约 1KB 的纯 PIC 机器码，零 libc 直接 macOS BSD syscall 收流、XOR `0x99` 解码、写 `/tmp/.vs<pidhex>`、chmod 0700、fork 子进程 `execve` 后父进程立即退出；外层由纯 Python 封装最小静态 Mach-O（`mach_header_64` + `LC_SEGMENT_64` + `LC_MAIN`，无 dylinker 依赖）。

### 4.5   Agent 通信层（`agent/internal/agent/`）

- **传输与代理**（`transport.go` + `proxy.go`）：`tcp` 走 TCP（或经代理后套加密流）；`ws` / `wss` 走 `dialWS`（HTTP Upgrade，`wss` 跳过自签证书校验）；`kcp`（FEC + 兼容原版 padding 策略）、`dns` / `doh` / `dot`（`dns_transport.go`）、`oss`（`oss_transport.go`）。`proxy` 支持 `http://[user:pass@]host:port`（CONNECT + Basic）与 `socks5://`（RFC1928 / RFC1929）。
- **mux**（`mux.go`）：分块队列流式读取、窗口回执消费、`clse` / `udpc` 控制块消费防流错位；`runner.go` 空闲看门狗超时 `max(d*h, 30s)`；`rpc.go` 承接文件/命令等管理 RPC。
- **正向 listen**（`listen.go` + `tunnel.go`）：`l=true` 时监听 `cfg.Server`，接受服务端 `Client.Add` 拨入并反向完成双握手（`conf` / `main` / `chan`）；`tunnel.go` 承接服务端下发的 TCP/UDP 隧道连接并转发。
- **正向 eBPF**：`cfg.E` 为真时加载 XDP 程序（见 4.6）。

### 4.6 eBPF 正向载荷（`agent/ebpf/knock.bpf.c`、`agent/internal/agent/ebpf_linux.go`）

- 4 个模板：`stageless/ebpf_{tcp,ws}_linux_{amd64,arm64}`（经 `/api/download/listen?...&listen=true&ebpf=true` 下发，服务端写 `l=true, e=true`）。
- BPF 字节码：零系统头依赖的 C 源码，XDP ingress 按字节偏移解析 IPv4/TCP（检查目的端口为 `cfg_map[0]` 配置的保护端口）：
  1. 段首 5 字节匹配敲门魔数 `66 32 87 88 99`：记录源 IPv4 到 `knock_map` 状态 1，返回 `XDP_DROP` 丢弃探测包；
  2. 下一新源端口 SYN：`knock_map` 状态 1→2，记录源端口到 `forward_map`，`XDP_DROP`；
  3. 下一不同源端口 SYN：状态 2→3 并放行；状态 3 后该源 IP 的连接直接放行（适配服务端 `main`/`chan` 多次拨号与重试节奏）。
- 用户态加载器纯 Go（零 CGO、零第三方库）：`debug/elf` 解析 `.symtab` 与 `R_BPF_64_64` 重定位；原生 `bpf()` syscall 创建 map、写 `cfg_map` 端口、加载 XDP 程序（verifier 日志回读）；通过 rtnetlink `RTM_NEWLINK` / `IFLA_XDP` 以 generic（SKB）模式挂载到非回环 UP 网卡。挂载失败仅打调试日志，不影响普通 listen 启动。

### 4.7 DLL、UPX 与一键脚本（`agent/scripts/`、`agent/build_dll.sh`）

- **DLL**：`CGO_ENABLED=1 -buildmode=c-shared` 编译 `cmd/corebin-dll`（`init` 中 `go agent.Run()`），DLL 导入表只依赖系统 `KERNEL32.dll` 与 `msvcrt.dll`。64 位系统加载 64 位 DLL、32 位宿主加载 32 位 DLL。
- **UPX**：`bin/upx_linux_amd64` 为上游开源 UPX 4.2.2（经 `apt-get download upx-ucl` 提取）；服务端 `upx=true` 时用它压缩并做特征擦除。
- **一键脚本**：`script/linux.sh`、`script/windows.bat` 严格包含服务端 `/slt /slw /slk /swt /sww /swk` 分支的全部替换 token（`host.com:55555`、`h=host.com`、`p=55555`、`t=tp`、`stage=true`、`agent`）；`script/dllLoader.go` + `go.mod` 用于加载下载的 DLL 并保活。

---

## 5. 验证矩阵

测试环境：隔离重建服务端 + 隔离原版 4.9.3 对照实例 + Windows / Linux 真机（Linux 含 Ubuntu / Kali 发行版）。判定标准统一为：服务端 `/api/client/list` 显示 `IsConnect=True`，且管理 RPC `/api/file/getdisk` 返回 `code=0`；Stage 额外检查临时目录零 `.exe` 新增或 `memfd` 执行。

| 类别 | 测试项 | 结果 |
|---|---|---|
| Windows stageless 基础与代理 / 公开下载 | tcp/ws × amd64/i386 4 项；HTTP CONNECT 代理、带 Basic 鉴权代理、SOCKS5 代理 3 项；`GET /?a=w64/w32` 公开下载双模式 PE 直接运行 2 项 | **9/9 PASS** |
| Windows Stage | tcp/ws × amd64/i386 4 项，上线 + RPC，`%TEMP%` 零新增 `.exe` | **4/4 PASS** |
| 交叉混用矩阵 | `mixA`：原版 Stage →  双模式 RDI `shellcode/*.exe` 4 项；`mixB`：  Stage → 原版 `shellcode/*.exe` 4 项 | **8/8 PASS** |
| Windows DLL | `windows_amd64.dll` 在 tcp/ws 下经 `LoadLibraryW` 加载上线；`windows_i386.dll` 在 32 位 PowerShell（`SysWOW64`）加载上线 | **3/3 PASS** |
| Windows 其他 stageless 特性 | UPX `upx=true` 实压载荷上线、`kcp` 上线、`dns` 上线、`ws` 走 HTTP CONNECT 代理上线 | **4/4 PASS** |
| Linux（amd64/i386） | stageless tcp/ws/kcp/dns amd64 + tcp i386 共 5 项；Linux Stage tcp/ws 纯内存（`/proc/<pid>/exe` 为 `/memfd:m (deleted)`、无 `/tmp/.vs*`）2 项；UPX 载荷上线 1 项 | **8/8 PASS** |
| 正向 Listen 与 eBPF | 普通正向 `listen=true&ebpf=false` 配合 `/api/client/add` 上线 + RPC；`ebpf_tcp_linux_amd64` 挂载 XDP generic 成功、`/api/client/add (ebpf=true)` 敲门重试后上线 + RPC | **2/2 PASS** |
| 一键脚本 E2E | Linux 从 TCP 监听器拉 `/slt`（`linux.sh`）执行后拉  memfd Stage 上线 + RPC；Windows 拉 `/swt`（`windows.bat`）执行后拉  Stage→  RDI 上线 + RPC | **2/2 PASS** |
| 与原版 4.9.3 双向互通 | 方向一（ 载荷→原版）：  RDI tcp、  Windows Stage 下载原版 shellcode、  Linux stageless tcp/ws 共 4 项；方向二（原版 stageless→重建服务端）：Windows tcp、Linux tcp、Linux ws 共 3 项 | **7/7 PASS** |
| 全平台 / 跨架构（后续补齐） | linux_i386/arm/arm64 经 qemu-user-static 上线；跨架构 Stage 12/12；DLL 补全后 oss/dns × amd64/i386 4 组；屏幕控制注入端到端 | **PASS** |

---

## 6. 已知边界与未测试项

1. **Darwin 模板**（Stage + stageless）：Mach-O 结构、代码与占位唯一性静态验证通过，但无 macOS 真机，未做运行上线测试。
2. **ARM / ARM64 Linux 模板**：交叉编译与配置区/占位唯一性验证通过，经 qemu-user-static 验证上线与 getdisk；未在真实 ARM 设备上与真实服务端对照运行。
3. **Windows 的 doh / dot 模板**：需导入自签根证书或公网 DoH/DoT 拓扑，未做真机验证（Linux 侧 doh/dot 已通过本地自签 TLS 转发器验证）。
4. **`p2p` 隧道**：服务端 `p2pm` / P2P 协调与 `secret` 数据面已实现；客户端侧仅做基础 UDP 探测/隧道转发，未完整复刻原版 NAT 打洞状态机，未声明 P2P 打洞已实测通过。
5. **Windows 服务安装成功路径**：需管理员权限，错误文案已对齐，成功路径未实测。
6. **`.NET` 插件**：走与普通插件相同的 Donut 注入路径，未单独真机验证。
7. 交叉编译生成的 `agent/internal/agent/knock.bpf.o` 与 `own_assets/` 已加入 `.gitignore`，不进入版本库；源码构建前由 `build_own_assets.py` 自动生成 / 编译。