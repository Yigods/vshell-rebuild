# 第三方组件与许可提示

- `third_party/kcpgo/`：基于 xtaci/kcp-go v5 的本地 fork（`maxPacketSize` 调整），MIT License，见 `third_party/kcpgo/LICENSE`。
- `tools/bin/upx-linux-*`：UPX 可执行文件（用于 `upx=1` 载荷打包），UPX 采用 GPL v2+ 许可；分发时请遵守其许可要求或替换/移除该目录。
- Go 依赖：`golang.org/x/sys`（BSD-3-Clause）、`modernc.org/sqlite`（BSD-3-Clause）等，见 `go.mod`/`go.sum` 及模块内 LICENSE。
- `agent/` 载荷源码与构建脚本、`OWN_PAYLOAD.md`：来自参考项目 `xiaoliuhua2/vshell`（MIT License，Copyright (c) 2026 xiaoliuhua2），许可证原文见 `agent/LICENSE`；仅作为可选的模板源码/重建工具引入，服务端默认仍使用 `_assets/`。
- `internal/module/runner/donut.go`（Windows 插件 Donut 载荷生成）参考自 `xiaoliuhua2/vshell` 与 `Binject/go-donut`（BSD-3-Clause）；`internal/module/runner/plugin_loader_{amd64,386}.bin` 与 `internal/module/runner/testdata/wincap/` 为原版 4.9.3 插件加载器/抓包测试样本（原权利人所有，仅兼容性研究引用）。
- `_assets/`、`ui/`：从 VShell 4.9.3 发行包抽取的前端/载荷模板资产，仅用于兼容性重建与自有授权环境；对外分发前请确认你对原始厂商素材的授权。

## 关于 TLS 反代

`deploy/proxy.go` 只用 Go 标准库（`net/http/httputil`），不引入 nginx/traefik 等外部镜像或二进制；
自签证书由 `deploy/gen_cert.sh` 调用系统 `openssl` 生成，生产请替换为正式证书。
