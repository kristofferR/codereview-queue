#!/usr/bin/env bash
# Builds what install.sh downloads from a release, from the commit that is
# checked out. It publishes nothing.
#
#   scripts/release.sh DIR
set -euo pipefail

out="${1:?usage: scripts/release.sh DIR}"
mkdir -p "$out"
out="$(cd "$out" && pwd)"
[ -z "$(ls -A "$out")" ] || { echo "$out is not empty" >&2; exit 1; }
cd "$(dirname "${BASH_SOURCE[0]}")/.."

# Only what is committed, whatever else lies in this checkout.
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir "$work/src"
git archive HEAD | tar -x -C "$work/src"
cd "$work/src"
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
  os="${target%/*}" arch="${target#*/}"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "-s -w" -o "$work/crq" ./cmd/crq
  tar --owner=0 --group=0 --numeric-owner --mode=u=rwX,go=rX -czf "$out/crq_${os}_${arch}.tar.gz" \
    -C "$work" crq -C src skills/codereview-queue
done
cd "$out" && sha256sum ./*.tar.gz | sed 's|\./||' | tee SHA256SUMS
