#!/usr/bin/env bash
# login.sh — CodeArts Agent（华为云账号）登录：浏览器 OAuth2 + PKCE → auths/codearts-{user_id}.json
#
# 用法:
#   ./login.sh              本机有浏览器：自动打开浏览器，回调 + ticket 轮询双通道
#   ./login.sh -print-only  服务器：打印登录链接，任意机器浏览器打开，ticket 轮询下发
set -euo pipefail
cd "$(dirname "$0")"

AUTH_DIR="./auths"
ARGS=("$@")
i=0
while [ $i -lt $# ]; do
    arg="${ARGS[$i]}"
    if [ "$arg" = "-auth-dir" ] && [ $((i+1)) -lt $# ]; then
        AUTH_DIR="${ARGS[$((i+1))]}"
        break
    fi
    i=$((i+1))
done
mkdir -p "$AUTH_DIR"

BIN=./bin/codearts2api-login
if [ ! -x "$BIN" ]; then
    echo "build login binary ..."
    mkdir -p ./bin
    go build -o "$BIN" ./cmd/login
fi

exec "$BIN" "$@"
