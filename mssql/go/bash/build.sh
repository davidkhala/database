#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
cd "$SCRIPT_DIR/.."

if [ -z "${GOOS:-}" ]; then
  case "$(uname -s)" in
    Darwin) GOOS="darwin" ;;
    Linux)  GOOS="linux" ;;
    *)      GOOS="$(go env GOHOSTOS)" ;;
  esac
fi

if [ -z "${GOARCH:-}" ]; then
  case "$(uname -m)" in
    x86_64|amd64)  GOARCH="amd64" ;;
    arm64|aarch64) GOARCH="arm64" ;;
    i386|i686)     GOARCH="386" ;;
    armv7l|armv6l) GOARCH="arm" ;;
    *)             GOARCH="$(go env GOHOSTARCH)" ;;
  esac
fi
OUTPUT="${OUTPUT:-dist/mssql-bench}"

if [ ! -f go.sum ]; then
  go mod tidy
fi

mkdir -p "$(dirname "$OUTPUT")"
CGO_ENABLED=0 GOOS="$GOOS" GOARCH="$GOARCH" go build -ldflags="-s -w" -o "$OUTPUT" .
