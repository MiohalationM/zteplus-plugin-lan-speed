#!/usr/bin/env bash
set -euo pipefail
umask 077

export GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOTELEMETRY=off

PLUGIN_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "$PLUGIN_DIR/../.." && pwd)"
GO_ROOT="$REPO_ROOT/src/zteplus"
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

"$scratch/rpkg" keygen -key "$scratch/test.key" -pub "$scratch/test.pub" >/dev/null

RPKG_KEY="$scratch/test.key" RPKG_PUB="$scratch/test.pub" \
  bash "$PLUGIN_DIR/pack.sh" "$scratch/build-1.rpkg"
RPKG_KEY="$scratch/test.key" RPKG_PUB="$scratch/test.pub" \
  bash "$PLUGIN_DIR/pack.sh" "$scratch/build-2.rpkg"

cmp "$scratch/build-1.rpkg" "$scratch/build-2.rpkg"
echo "Reproducible .rpkg check passed."

"$scratch/rpkg" verify -in "$scratch/build-1.rpkg" -pub "$scratch/test.pub" > "$scratch/go-verify.json"
env -i HOME="$scratch" PATH='' "$PYTHON" -I -B -S \
  "$REPO_ROOT/tools/verify_rpkg.py" --pub "$scratch/test.pub" --in "$scratch/build-1.rpkg" \
  > "$scratch/py-verify.json"

"$PYTHON" -I -B -S - "$scratch" <<'PY'
import hashlib
import json
from pathlib import Path
import sys

root = Path(sys.argv[1])
pkg = root / "build-1.rpkg"
digest = hashlib.sha256(pkg.read_bytes()).hexdigest()
go_rep = json.loads((root / "go-verify.json").read_bytes())
py_rep = json.loads((root / "py-verify.json").read_bytes())
if (go_rep["manifest"]["id"], go_rep["manifest"]["arch"], go_rep["package_sha256"], go_rep["signature_status"]) != (
    "lan-speed", "arm64", digest, "verified"
):
    raise SystemExit("Go verify mismatch")
if (py_rep["id"], py_rep["arch"], py_rep["package_sha256"], py_rep["signature_status"]) != (
    "lan-speed", "arm64", digest, "verified"
):
    raise SystemExit("Python verify mismatch")
print(f"Verified lan-speed.rpkg: {pkg.stat().st_size} B, SHA-256 {digest}")
PY
