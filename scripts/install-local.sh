#!/usr/bin/env sh
# Build this fork for the current Mac inside a golang container (no local Go
# needed) and install it to ~/.local/bin, which comes before Homebrew on PATH.
set -eu
cd "$(dirname "$0")/.."
arch=$(uname -m); [ "$arch" = "x86_64" ] && arch=amd64
commit=$(git rev-parse --short HEAD)
docker run --rm -v "$PWD":/src -w /src -v lazydocker-gocache:/root/.cache/go-build \
  -e GOFLAGS=-mod=vendor -e CGO_ENABLED=0 -e GOOS=darwin -e GOARCH="$arch" golang:1.23 \
  go build -ldflags "-X main.version=0.25.0-netmap -X main.commit=$commit -X main.buildSource=diabhey-fork" -o dist/lazydocker .
mkdir -p "$HOME/.local/bin"
install -m 0755 dist/lazydocker "$HOME/.local/bin/lazydocker"
echo "installed: $(command -v lazydocker) ($("$HOME/.local/bin/lazydocker" --version | head -1))"
