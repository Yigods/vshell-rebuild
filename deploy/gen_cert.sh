#!/bin/sh
# 生成 compose 用的自签 TLS 证书（生产请换成正式证书）
set -e
cd "$(dirname "$0")"
mkdir -p tls
if [ -f tls/server.crt ] && [ -f tls/server.key ]; then
  echo "deploy/tls 已存在，跳过（删除后重跑可重新生成）"
  exit 0
fi
openssl req -x509 -nodes -newkey rsa:2048 -days 365 \
  -keyout tls/server.key -out tls/server.crt \
  -subj "/CN=${TLS_CN:-localhost}" \
  -addext "subjectAltName=DNS:${TLS_CN:-localhost},DNS:localhost,IP:127.0.0.1"
chmod 600 tls/server.key
echo "已生成 deploy/tls/server.crt / server.key"
