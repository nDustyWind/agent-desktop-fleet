#!/bin/sh
# Build release archives for every supported platform into dist/.
# Usage: scripts/build-release.sh VERSION   (for example 0.1.0, without the v)
set -eu
version="$1"
root="$(cd "$(dirname "$0")/.." && pwd)"
dist="$root/dist"
rm -rf "$dist" && mkdir -p "$dist"
# Every adf build embeds the guest agent for both Linux guest architectures.
sh "$root/scripts/build-agent.sh"
# Windows is the primary platform; smolvm supports it on x86_64 only. Intel Macs are left
# out: smolvm runs on Apple silicon only on macOS.
for target in windows/amd64 darwin/arm64 linux/amd64 linux/arm64; do
  os="${target%/*}"
  arch="${target#*/}"
  name="adf_${version}_${os}_${arch}"
  exe="adf"
  [ "$os" = windows ] && exe="adf.exe"
  mkdir -p "$dist/$name"
  (cd "$root" && CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath \
    -ldflags "-s -w -X main.version=${version}" -o "$dist/$name/$exe" ./cmd/adf)
  cp "$root/LICENSE" "$root/README.md" "$dist/$name/"
  if [ "$os" = windows ]; then
    (cd "$dist" && zip -qr "$name.zip" "$name")
  else
    tar -C "$dist" -czf "$dist/$name.tar.gz" "$name"
  fi
  rm -rf "$dist/$name"
done
if command -v sha256sum >/dev/null 2>&1; then
  sums() { sha256sum ./*.tar.gz ./*.zip; }
else
  sums() { shasum -a 256 ./*.tar.gz ./*.zip; }
fi
# One tool, no silent fallback if it fails; "hash  name" lines whichever mode it printed.
(cd "$dist" && sums > checksums.raw && sed -E 's# [ *]\./#  #' checksums.raw > checksums.txt && rm checksums.raw)
cat "$dist/checksums.txt"
