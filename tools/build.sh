#!/usr/bin/env bash
# 构建 UFS Node 宿主（GUI windows + headless）与全部插件
set -euo pipefail

VERSION="${VERSION:-dev}"
LDFLAGS="-s -w -X main.version=$VERSION"
PLUGIN_DIR="plugins"
mkdir -p "$PLUGIN_DIR"

echo "==> 构建宿主 (headless)"
CGO_ENABLED=0 go build -trimpath -tags headless -ldflags "$LDFLAGS" -o "go-daemon-headless" .

echo "==> 构建宿主 (GUI, windows)"
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 \
  go build -trimpath -ldflags "-H=windowsgui $LDFLAGS" -o "go-daemon.exe" .

if [ -d plugin ]; then
  for d in plugin/*/; do
    [ -d "$d" ] || continue
    name=$(basename "$d")
    out="$PLUGIN_DIR/$name.exe"
    echo "==> 构建插件 $name -> $out"
    CGO_ENABLED=0 GOOS=windows GOARCH=amd64 \
      go build -trimpath -ldflags "$LDFLAGS" -o "$out" "./plugin/$name"
  done
else
  echo "（无 plugin/ 目录，跳过插件构建）"
fi

echo "构建完成"
