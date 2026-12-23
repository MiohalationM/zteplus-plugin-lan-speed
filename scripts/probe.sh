#!/bin/sh
set -eu

BIN="${RPKG_RUNTIME_DIR:-/tmp/lan-speed}/lan-speed"
if [ ! -x "$BIN" ]; then
  echo "lan-speed: 服务尚未运行，请先启动插件" >&2
  exit 1
fi
exec "$BIN" --probe --listen 127.0.0.1:9110
