#!/usr/bin/env bash
# Package a release into DIST (default dist/): the Linux server bundle, the
# acctl client for each platform, and SHA256SUMS. Expects `make build
# VERSION=...` to have run (bin/acd, bin/acvmm, bin/acctl, bin/acbench, bin/agentd).
#
# Usage: scripts/release/package.sh v0.1.0 [DIST]
set -euo pipefail

TAG="${1:?usage: package.sh TAG [DIST]}"
DIST="${2:-dist}"
REPO="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$REPO"

for b in acd acvmm acctl acbench agentd; do
  [ -x "bin/$b" ] || { echo "missing bin/$b: run make build" >&2; exit 1; }
done
rm -rf "$DIST"
mkdir -p "$DIST"

# Server bundle: the layout deploy/install.sh and images/*.sh expect.
server="agent-comp-$TAG-linux-amd64"
mkdir -p "$DIST/$server/bin" "$DIST/$server/scripts" "$DIST/$server/bench"
cp bin/acd bin/acvmm bin/acctl bin/acbench bin/agentd "$DIST/$server/bin/"
cp -r deploy images "$DIST/$server/"
cp -r scripts/host "$DIST/$server/scripts/"
cp bench/charts.py "$DIST/$server/bench/"
cp LICENSE README.md "$DIST/$server/"
tar -C "$DIST" -czf "$DIST/$server.tar.gz" "$server"
rm -rf "${DIST:?}/$server"

# The client alone, for the machines agents and people work from.
ldflags="-s -w -X github.com/mondeep31/agent-comp/internal/version.Version=$TAG"
for target in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64; do
  os="${target%/*}" arch="${target#*/}"
  name="acctl-$TAG-$os-$arch"
  mkdir -p "$DIST/$name"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "$ldflags" -o "$DIST/$name/acctl" ./cmd/acctl
  cp LICENSE "$DIST/$name/"
  tar -C "$DIST" -czf "$DIST/$name.tar.gz" "$name"
  rm -rf "${DIST:?}/$name"
done

(cd "$DIST" && sha256sum ./*.tar.gz | sed 's| \./| |' >SHA256SUMS)
ls -l "$DIST"
