#!/bin/sh
set -eu

LISTEN_ADDR="127.0.0.1:${RPKG_ADMIN_PORT:-9110}"

if [ -n "${RPKG_DEP_BIN:-}" ] && [ -x "$RPKG_DEP_BIN" ] && "$RPKG_DEP_BIN" --has lan-speed >/dev/null 2>&1; then
  exec "$RPKG_DEP_BIN" lan-speed --probe --listen "$LISTEN_ADDR"
fi
if [ -n "${RPKG_BUILTIN_BOX:-}" ] && [ -x "$RPKG_BUILTIN_BOX" ] && "$RPKG_BUILTIN_BOX" --applet --has lan-speed >/dev/null 2>&1; then
  exec "$RPKG_BUILTIN_BOX" --applet lan-speed --probe --listen "$LISTEN_ADDR"
fi
if [ -n "${RPKG_SHARED_BOX:-}" ] && [ -x "$RPKG_SHARED_BOX" ] && "$RPKG_SHARED_BOX" --has lan-speed >/dev/null 2>&1; then
  exec "$RPKG_SHARED_BOX" lan-speed --probe --listen "$LISTEN_ADDR"
fi

BIN="${RPKG_RUNTIME_DIR:-/tmp/lan-speed}/lan-speed"
if [ ! -x "$BIN" ]; then
  echo "lan-speed: 服务尚未运行，请先启动插件" >&2
  exit 1
fi
exec "$BIN" --probe --listen "$LISTEN_ADDR"
