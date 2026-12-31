GO ?= go
OUT ?= dist
GOFLAGS ?=
LDFLAGS ?= -s -w
# 原版 Windows exe 均为 GUI 子系统（PE subsystem=2，无控制台窗口），构建时保持一致
WINLDFLAGS ?= -s -w -H windowsgui

.PHONY: all linux-amd64 linux-amd64-install windows-amd64 windows-386 stage dll shellcode test clean

all: linux-amd64 windows-amd64 windows-386

# 构建 linux/amd64 反向 agent，并生成服务端同名模板（配置占位区保留 20480B 0x19）
linux-amd64:
	@mkdir -p $(OUT)/stageless
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build $(GOFLAGS) -trimpath -ldflags "$(LDFLAGS)" -o $(OUT)/vshell-agent-linux-amd64 ./cmd/vshell-agent
	@for m in tcp ws kcp dns doh dot oss; do cp $(OUT)/vshell-agent-linux-amd64 $(OUT)/stageless/$${m}_linux_amd64; done
	$(GO) run ./tools/checktmpl $(OUT)/stageless/tcp_linux_amd64 $(OUT)/stageless/ws_linux_amd64 $(OUT)/stageless/kcp_linux_amd64 $(OUT)/stageless/dns_linux_amd64 $(OUT)/stageless/doh_linux_amd64 $(OUT)/stageless/dot_linux_amd64 $(OUT)/stageless/oss_linux_amd64

# 覆盖到 assets/embed_fs/stageless（原版模板建议先备份）
linux-amd64-install: linux-amd64
	@mkdir -p ../assets/embed_fs/stageless
	@for m in tcp ws kcp dns doh dot oss; do cp $(OUT)/stageless/$${m}_linux_amd64 ../assets/embed_fs/stageless/$${m}_linux_amd64; done
	@echo "installed linux_amd64 templates into ../assets/embed_fs/stageless"

# Windows amd64（GDI 截屏/屏幕监控、GBK cmd、磁盘列表）
windows-amd64:
	@mkdir -p $(OUT)/stageless
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(GO) build $(GOFLAGS) -trimpath -ldflags "$(WINLDFLAGS)" -o $(OUT)/vshell-agent-windows-amd64.exe ./cmd/vshell-agent
	@for m in tcp ws kcp dns oss; do cp $(OUT)/vshell-agent-windows-amd64.exe $(OUT)/stageless/$${m}_windows_amd64.exe; done
	$(GO) run ./tools/checktmpl $(OUT)/stageless/tcp_windows_amd64.exe $(OUT)/stageless/ws_windows_amd64.exe $(OUT)/stageless/kcp_windows_amd64.exe $(OUT)/stageless/dns_windows_amd64.exe $(OUT)/stageless/oss_windows_amd64.exe

# Windows 386（OsName=windows_386，服务端识别的 32 位平台名）
windows-386:
	@mkdir -p $(OUT)/stageless
	CGO_ENABLED=0 GOOS=windows GOARCH=386 $(GO) build $(GOFLAGS) -trimpath -ldflags "$(WINLDFLAGS)" -o $(OUT)/vshell-agent-windows-386.exe ./cmd/vshell-agent
	@for m in tcp ws kcp dns oss; do cp $(OUT)/vshell-agent-windows-386.exe $(OUT)/stageless/$${m}_windows_i386.exe; done
	$(GO) run ./tools/checktmpl $(OUT)/stageless/tcp_windows_i386.exe $(OUT)/stageless/ws_windows_i386.exe $(OUT)/stageless/kcp_windows_i386.exe $(OUT)/stageless/dns_windows_i386.exe $(OUT)/stageless/oss_windows_i386.exe

# 构建 Stage 小体积加载器（需 gcc + mingw-w64；源码 stage/）
stage:
	sh ./stage/build.sh $(OUT)/stage

# 构建 Windows DLL 模板（需 Go + mingw-w64 且 CGO_ENABLED=1；源码 cmd/vshell-agent-dll）
dll:
	sh ./build_dll.sh $(OUT)/dll

# 构建 Windows Shellcode 模板（tcp/ws × amd64/i386，.bin/.c/.raw.txt；需 nasm + python3）
shellcode:
	sh ./shellcode/build.sh $(OUT)/shellcode

test:
	$(GO) test ./...

clean:
	rm -rf $(OUT)
