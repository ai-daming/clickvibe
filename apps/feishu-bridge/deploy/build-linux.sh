#!/usr/bin/env bash
# Cross-build static Linux binaries for clickvibe-feishu into ./dist.
set -euo pipefail

cd "$(dirname "$0")/.."

mkdir -p dist
for arch in amd64 arm64; do
  echo "building dist/clickvibe-feishu-linux-${arch}"
  CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" \
    go build -trimpath -o "dist/clickvibe-feishu-linux-${arch}" \
    ./cmd/clickvibe-feishu
done

echo "done:"
ls -l dist
