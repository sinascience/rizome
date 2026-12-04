#!/bin/bash
# Build static rizome binaries for every platform into dist/release/<version>/.
#   bash scripts/release.sh v0.1.0
set -eu
VERSION=${1:?usage: scripts/release.sh <version>}
ROOT=$(cd "$(dirname "$0")/.." && pwd)
OUT=$ROOT/dist/release/$VERSION
rm -rf "$OUT"; mkdir -p "$OUT"
cd "$ROOT"
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
  os=${target%/*}; arch=${target#*/}
  ext=""; [ "$os" = windows ] && ext=".exe"
  name="rizome_${VERSION}_${os}_${arch}${ext}"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
    -ldflags "-s -w -X github.com/sinascience/rizome/internal/cli.Version=$VERSION" \
    -o "$OUT/$name" ./cmd/rizome
  echo "built $name"
done
(cd "$OUT" && sha256sum rizome_* > SHA256SUMS)
echo "wrote $OUT"
