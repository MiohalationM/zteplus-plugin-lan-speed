#!/usr/bin/env bash
set -euo pipefail
umask 077

export GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOTELEMETRY=off

PLUGIN_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="${ZTEPLUS_ROOT:-$(cd "$PLUGIN_DIR/../.." && pwd)}"
GO_ROOT="$REPO_ROOT/src/zteplus"
VERIFY_PY="$REPO_ROOT/tools/verify_rpkg.py"
if [[ ! -f "$VERIFY_PY" ]]; then
  VERIFY_PY="$PLUGIN_DIR/tools/verify_rpkg.py"
fi
SIGN_KEY="${RPKG_KEY:-${RPKG_SIGN_KEY:-}}"
PUB_KEY="${RPKG_PUB:-${RPKG_PUB_KEY:-}}"
PYTHON="$(command -v python3)"
VERSION="$( "$PYTHON" -I -c 'import json,sys; print(json.load(open(sys.argv[1]))["version"])' "$PLUGIN_DIR/manifest.json" )"

MODE="standalone"
OUT_ARG=""
if [[ "${1:-}" == "--shared" ]]; then
  MODE="shared"
  OUT_ARG="${2:-}"
elif [[ "${1:-}" == "--all" ]]; then
  MODE="all"
  OUT_ARG="${2:-$PWD}"
elif [[ -n "${1:-}" ]]; then
  OUT_ARG="$1"
fi

scratch="$(mktemp -d)"
trap 'rm -rf -- "$scratch"' EXIT

(
  cd "$GO_ROOT"
  go build -trimpath -buildvcs=false -o "$scratch/rpkg" ./cmd/rpkg
)

pack_and_verify() {
  local variant="$1"
  local manifest="$2"
  local out_pkg="$3"
  shift 3
  local pack_args=(
    pack
    -manifest "$manifest"
    -format tar
    -asset "bin/run.sh=$PLUGIN_DIR/bin/run.sh"
    -asset "scripts/probe.sh=$PLUGIN_DIR/scripts/probe.sh"
    -asset "README.md=$PLUGIN_DIR/README.md"
    "$@"
    -out "$out_pkg"
  )
  if [[ -n "$SIGN_KEY" ]]; then
    pack_args+=(-key "$SIGN_KEY")
  fi
  "$scratch/rpkg" "${pack_args[@]}" > "$scratch/packed-${variant}.json"

  local verify_args=(verify -in "$out_pkg")
  local py_args=("$VERIFY_PY" --in "$out_pkg")
  if [[ -n "$PUB_KEY" ]]; then
    verify_args+=(-pub "$PUB_KEY")
    py_args+=(--pub "$PUB_KEY")
  fi
  "$scratch/rpkg" "${verify_args[@]}" > "$scratch/verified-${variant}.json"
  cmp "$scratch/packed-${variant}.json" "$scratch/verified-${variant}.json"
  env -i HOME="$scratch" PATH='' "$PYTHON" -I -B -S "${py_args[@]}" > "$scratch/py-verified-${variant}.json"

  local pkg_bytes
  pkg_bytes="$(wc -c < "$out_pkg" | tr -d ' ')"
  echo "Packed [$variant] $out_pkg (${pkg_bytes} B) — Go & Python verified."
}

if [[ "$MODE" == "standalone" || "$MODE" == "all" ]]; then
  command -v xz >/dev/null 2>&1 || { echo "pack.sh: xz is required" >&2; exit 1; }
  (
    cd "$PLUGIN_DIR"
    CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false \
      -ldflags="-s -w -buildid=" -o "$scratch/lan-speed" ./cmd/lan-speed
  )
  xz -T1 -9e --lzma2=dict=2MiB --check=crc32 -c "$scratch/lan-speed" > "$scratch/lan-speed.xz"
  out_standalone="${OUT_ARG:-$PWD/lan-speed-${VERSION}-arm64.rpkg}"
  if [[ "$MODE" == "all" ]]; then
    out_standalone="${OUT_ARG}/lan-speed-${VERSION}-arm64.rpkg"
  fi
  pack_and_verify standalone "$PLUGIN_DIR/manifest.json" "$out_standalone" \
    -asset "bin/lan-speed.xz=$scratch/lan-speed.xz"
  raw_bytes="$(wc -c < "$scratch/lan-speed" | tr -d ' ')"
  xz_bytes="$(wc -c < "$scratch/lan-speed.xz" | tr -d ' ')"
  echo "  payload: raw=${raw_bytes} B, xz=${xz_bytes} B"
fi

if [[ "$MODE" == "shared" || "$MODE" == "all" ]]; then
  out_shared="${OUT_ARG:-$PWD/lan-speed-${VERSION}-arm64-shared.rpkg}"
  if [[ "$MODE" == "all" ]]; then
    out_shared="${OUT_ARG}/lan-speed-${VERSION}-arm64-shared.rpkg"
  fi
  pack_and_verify shared "$PLUGIN_DIR/manifest.shared.json" "$out_shared"
fi
