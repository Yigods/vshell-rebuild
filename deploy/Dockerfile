# vshell-rebuild 生产镜像
#
#   docker build -f deploy/Dockerfile -t vshell:4.9.3 .
#   docker run -d -p 8083:8083 -v $PWD/db:/app/db -v $PWD/conf:/app/conf vshell:4.9.3
#
# 说明：载荷资产（_assets，约 440MB）必须一起进镜像，否则下载接口会报
# "open stage/...: file does not exist"。只做反连的话可以只保留需要的那几个模板。
FROM golang:1.26-alpine AS build
# 网络拉不动模块时用 --build-arg GOPROXY=https://goproxy.cn,direct
ARG GOPROXY=
ENV GOPROXY=${GOPROXY}
WORKDIR /src
COPY go.mod go.sum ./
# third_party/kcpgo 是 fork 的 kcp-go（maxPacketSize 2048，见 README 第 80 轮），
# go.mod 里 replace 到本地目录，必须在 go mod download 之前就位。
COPY third_party ./third_party
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/vshell .

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata \
 && addgroup -g 10001 vshell && adduser -D -u 10001 -G vshell vshell
WORKDIR /app
COPY --from=build /out/vshell ./vshell
COPY _assets ./_assets
# 自带 upx（upx=1 打包载荷要用；镜像里没有系统 upx，靠这份 vendored 的）
COPY --from=build /src/tools/bin ./tools/bin
RUN chmod +x ./tools/bin/* || true
COPY --from=build /src/schema.sql .
RUN mkdir -p db plugins conf && chown -R vshell:vshell /app
USER vshell
EXPOSE 8083 9998
VOLUME ["/app/db", "/app/conf"]
# 探配置里的 web_port（没有就用 8083），改端口不用改镜像
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
  CMD p=$(sed -n "s/^web_port=//p" /app/conf/setting.conf); [ -n "$p" ] || p=8083; nc -z 127.0.0.1 "$p" || exit 1
ENTRYPOINT ["./vshell"]
CMD ["-conf", "conf", "-db", "db/data.db", "-plugins", "plugins"]
