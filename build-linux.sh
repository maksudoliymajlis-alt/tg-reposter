#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")"
mkdir -p build

export GOMAXPROCS="${GOMAXPROCS:-2}"
export GOMEMLIMIT="${GOMEMLIMIT:-2200MiB}"

echo "Building linux/amd64..."
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -p 1 -trimpath -ldflags="-s -w" -o ./build/tg-reposter-linux-amd64 ./cmd/tg-reposter

echo "Building linux/arm64..."
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -p 1 -trimpath -ldflags="-s -w" -o ./build/tg-reposter-linux-arm64 ./cmd/tg-reposter

echo "Готово:"
ls -lh ./build/tg-reposter-linux-*
