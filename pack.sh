#!/usr/bin/env bash
set -euo pipefail
umask 077

export GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOTELEMETRY=off

PLUGIN_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "$PLUGIN_DIR/../.." && pwd)"
GO_ROOT="$REPO_ROOT/src/zteplus"
OUT_PKG="${1:-$PWD/lan-speed-1.0.0-arm64.rpkg}"
PYTHON="$(command -v python3)"

scratch="$(mktemp -d)"
trap 'rm -rf -- "$scratch"' EXIT

(
  cd "$GO_ROOT"
  go build -trimpath -buildvcs=false -o "$scratch/rpkg" ./cmd/rpkg
)
(
  cd "$PLUGIN_DIR"
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false \
    -ldflags="-s -w" -o "$scratch/lan-speed" ./cmd/lan-speed
)

xz -9e --lzma2=dict=2MiB --check=crc32 -c "$scratch/lan-speed" > "$scratch/lan-speed.xz"

pack_args=(
  pack
  -manifest "$PLUGIN_DIR/manifest.json"
  -format tar
  -asset "bin/run.sh=$PLUGIN_DIR/bin/run.sh"
  -asset "bin/lan-speed.xz=$scratch/lan-speed.xz"
  -asset "scripts/probe.sh=$PLUGIN_DIR/scripts/probe.sh"
  -asset "README.md=$PLUGIN_DIR/README.md"
  -out "$OUT_PKG"
)
if [[ -n "${RPKG_KEY:-}" ]]; then
  pack_args+=(-key "$RPKG_KEY")
fi

"$scratch/rpkg" "${pack_args[@]}" > "$scratch/packed.json"

verify_args=(verify -in "$OUT_PKG")
py_args=("$REPO_ROOT/tools/verify_rpkg.py" --in "$OUT_PKG")
if [[ -n "${RPKG_PUB:-}" ]]; then
  verify_args+=(-pub "$RPKG_PUB")
  py_args+=(--pub "$RPKG_PUB")
fi

"$scratch/rpkg" "${verify_args[@]}" > "$scratch/verified.json"
cmp "$scratch/packed.json" "$scratch/verified.json"
env -i HOME="$scratch" PATH='' "$PYTHON" -I -B -S "${py_args[@]}" > "$scratch/py-verified.json"

pkg_bytes="$(wc -c < "$OUT_PKG" | tr -d ' ')"
xz_bytes="$(wc -c < "$scratch/lan-speed.xz" | tr -d ' ')"
raw_bytes="$(wc -c < "$scratch/lan-speed" | tr -d ' ')"
echo "Packed $OUT_PKG (${pkg_bytes} B; raw=${raw_bytes} B, xz=${xz_bytes} B) — Go & Python verified."
