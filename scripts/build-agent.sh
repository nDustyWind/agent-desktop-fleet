#!/bin/sh
# Build adf-agent for the Linux guests and put compressed copies where adf embeds them.
# Run before `go build ./cmd/adf`; scripts/build-release.sh runs it for you.
set -eu
root="$(cd "$(dirname "$0")/.." && pwd)"
out="$root/internal/agentbin/payload"
mkdir -p "$out"
for arch in amd64 arm64; do
  (cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags "-s -w" \
    -o "$out/adf-agent-linux-$arch" ./cmd/adf-agent)
  gzip -9 -f "$out/adf-agent-linux-$arch"
done
ls -l "$out"
