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
PYTHON="$(command -v python3)"

scratch="$(mktemp -d)"
trap 'rm -rf -- "$scratch"' EXIT

echo "Checking shell syntax..."
for script in "${PLUGIN_DIR}/bin/run.sh" "${PLUGIN_DIR}"/scripts/*.sh; do
  sh -n "$script"
done
for script in "${PLUGIN_DIR}/pack.sh" "${PLUGIN_DIR}/verify.sh"; do
  bash -n "$script"
done

node --test "$PLUGIN_DIR/upload.test.js"

(
  cd "$PLUGIN_DIR"
  test -z "$(gofmt -l .)"
  go vet ./...
  CGO_ENABLED=1 go test -race -count=1 ./...
)
(
  cd "$GO_ROOT"
  go build -trimpath -buildvcs=false -o "$scratch/rpkg" ./cmd/rpkg
)

# Thin-shell guard: without box env vars or bin/lan-speed.xz, run.sh must fail cleanly.
mkdir -p "$scratch/thin/bin" "$scratch/thin-data" "$scratch/thin-run"
cp "$PLUGIN_DIR/bin/run.sh" "$scratch/thin/bin/"
if RPKG_PKG_DIR="$scratch/thin" RPKG_DATA_DIR="$scratch/thin-data" RPKG_RUNTIME_DIR="$scratch/thin-run" \
  sh "$scratch/thin/bin/run.sh" >/dev/null 2>&1; then
  echo "run.sh unexpectedly succeeded without payload or shared box" >&2
  exit 1
fi

"$scratch/rpkg" keygen -key "$scratch/test.key" -pub "$scratch/test.pub" >/dev/null

mkdir -p "$scratch/out-1" "$scratch/out-2"
RPKG_KEY="$scratch/test.key" RPKG_PUB="$scratch/test.pub" \
  ZTEPLUS_ROOT="$REPO_ROOT" bash "$PLUGIN_DIR/pack.sh" --all "$scratch/out-1"
RPKG_KEY="$scratch/test.key" RPKG_PUB="$scratch/test.pub" \
  ZTEPLUS_ROOT="$REPO_ROOT" bash "$PLUGIN_DIR/pack.sh" --all "$scratch/out-2"

VERSION="$( "$PYTHON" -I -c 'import json,sys; print(json.load(open(sys.argv[1]))["version"])' "$PLUGIN_DIR/manifest.json" )"
for name in "lan-speed-${VERSION}-arm64.rpkg" "lan-speed-${VERSION}-arm64-shared.rpkg"; do
  cmp "$scratch/out-1/$name" "$scratch/out-2/$name"
  "$scratch/rpkg" verify -in "$scratch/out-1/$name" -pub "$scratch/test.pub" > "$scratch/go-${name}.json"
  env -i HOME="$scratch" PATH='' "$PYTHON" -I -B -S \
    "$VERIFY_PY" --pub "$scratch/test.pub" --in "$scratch/out-1/$name" \
    > "$scratch/py-${name}.json"
done

"$PYTHON" -I -B -S - "$scratch" "$VERSION" <<'PY'
import hashlib
import json
from pathlib import Path
import sys

root = Path(sys.argv[1])
ver = sys.argv[2]
for name, want_optional in (
    (f"lan-speed-{ver}-arm64.rpkg", True),
    (f"lan-speed-{ver}-arm64-shared.rpkg", False),
):
    pkg = root / "out-1" / name
    digest = hashlib.sha256(pkg.read_bytes()).hexdigest()
    go_rep = json.loads((root / f"go-{name}.json").read_bytes())
    py_rep = json.loads((root / f"py-{name}.json").read_bytes())
    if (go_rep["manifest"]["id"], go_rep["manifest"]["arch"], go_rep["package_sha256"], go_rep["signature_status"]) != (
        "lan-speed", "arm64", digest, "verified"
    ):
        raise SystemExit(f"Go verify mismatch for {name}")
    if (py_rep["id"], py_rep["arch"], py_rep["package_sha256"], py_rep["signature_status"]) != (
        "lan-speed", "arm64", digest, "verified"
    ):
        raise SystemExit(f"Python verify mismatch for {name}")
    req = go_rep["manifest"].get("requires_pkg") or {}
    if req.get("id") != "zteplus-box" or bool(req.get("optional")) != want_optional:
        raise SystemExit(f"Unexpected requires_pkg in {name}: {req}")
    print(f"Verified {name}: {pkg.stat().st_size} B, SHA-256 {digest}")
PY
echo "Reproducible dual-variant .rpkg checks passed."
