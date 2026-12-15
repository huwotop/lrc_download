#!/usr/bin/env bash
# 一条命令交叉编译全部平台成品到 dist/（在任意系统上运行均可）
set -euo pipefail
cd "$(dirname "$0")"
mkdir -p dist
export CGO_ENABLED=0

# Windows：GUI 版（双击运行；带参数从终端启动时输出打回终端）
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-H windowsgui" -o dist/match_lrc.exe .
# macOS / Linux：命令行版
GOOS=darwin GOARCH=arm64 go build -trimpath -o dist/match_lrc-mac-arm64 .
GOOS=darwin GOARCH=amd64 go build -trimpath -o dist/match_lrc-mac-amd64 .
GOOS=linux  GOARCH=amd64 go build -trimpath -o dist/match_lrc-linux-amd64 .
GOOS=linux  GOARCH=arm64 go build -trimpath -o dist/match_lrc-linux-arm64 .

ls -lh dist/
