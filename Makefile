# vshell-rebuild 常用目标
GO      ?= $(shell command -v go 2>/dev/null || echo /usr/local/go/bin/go)
GOFMT   ?= $(shell command -v gofmt 2>/dev/null || echo /usr/local/go/bin/gofmt)
VERSION := 4.9.3
# 构建版本（-ldflags 注入到 main.buildVersion；只影响 `-version` 输出，不改接口）
BUILD   ?= git-$(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
LDFLAGS ?= -s -w -X main.buildVersion=$(BUILD)
IMG     ?= vshell:$(VERSION)

.PHONY: all build test race vet fmt ci docker docker-e2e compose-up compose-check e2e regress regress-fast soak stage2 clean

all: ci                ## 别名：等同于 ci

ci: vet test build    ## 本地/CI 一键：fmt+vet → race 单测 → 构建 rv

race:                  ## 仅 race 单测（不跑构建）
	CGO_ENABLED=1 $(GO) test -race -count=1 ./...

build:            ## 编译本机二进制 rv
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o rv .

test:             ## 单元测试（含 race）
	CGO_ENABLED=1 $(GO) test -race -count=1 ./...

vet:
	$(GO) vet ./...
	test -z "$$($(GOFMT) -l internal/ tools/ main.go)" || (echo "gofmt 需要格式化"; exit 1)

fmt:
	$(GOFMT) -w internal/ tools/ main.go

docker:           ## 构建部署镜像（deploy/Dockerfile）
	docker build -f deploy/Dockerfile -t $(IMG) .

docker-e2e:       ## 部署后 e2e（默认 http://127.0.0.1:8083, 隧道 28090）
	VSHELL_WEB=$${VSHELL_WEB:-http://127.0.0.1:8083} VSHELL_TUN_PORT=$${VSHELL_TUN_PORT:-28090} python3 tools/docker_e2e.py

compose-up:       ## 一键 compose 构建启动（先 gen_cert）
	./deploy/gen_cert.sh
	docker compose -f deploy/docker-compose.yml up -d --build

compose-check:    ## 验证 TLS 反代
	python3 tools/compose_check.py --base $${VSHELL_TLS_URL:-https://127.0.0.1:18443}

e2e:              ## 端到端（需要官方 8083 与重建 18084 都在跑，见 dev/cmp/run.sh）
	python3 tools/e2e.py
	python3 tools/smoke.py
	python3 tools/fuzz.py
	python3 tools/routes_diff.py
	python3 tools/payloads.py

regress:          ## 全量对拍回归（容器内：docker exec vs sh -c "cd /w/rebuild && make regress"）
	sh tools/run_all.sh

regress-fast:     ## 快速回归（跳过慢工具与真客户端 e2e）
	sh tools/run_all.sh --fast

soak:             ## 30 分钟真客户端浸泡
	python3 -u tools/stage2_matrix.py --soak 1800

stage2:           ## 真客户端全功能矩阵（arm64 本机 + amd64 经 vsx）+ 重启恢复
	python3 -u tools/stage2_matrix.py --arch linux_arm64
	python3 -u tools/stage2_matrix.py --arch linux_amd64 --remote vsx
	python3 -u tools/stage2_matrix.py --restart
	python3 -u tools/stage2_five_host.py

clean:
	rm -f rv rv-race
