#!/usr/bin/env bash
# Fetches the Tailwind CSS standalone CLI that hack/css.sh runs, pinned by version and sha256.
#
# The standalone binary rather than the npm package: krow has no node toolchain and must not grow
# one for a stylesheet. It is a build tool only — the generated CSS is committed and embedded, so
# neither a cluster nor `go build` ever needs it. Idempotent: an existing binary whose checksum
# matches is kept; one that does not match is replaced, never trusted.
#
# Bumping the version: change VERSION and the sums below to the release's sha256sums.txt, then
# run hack/css.sh and commit the regenerated assets/next.css with the bump.
set -euo pipefail

VERSION=4.3.3
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64)  ASSET=tailwindcss-linux-x64;   SUM=dc61b3ac6b8c9ca874c0cc4c57b2409791a64c5540404ca5f5367360babc313a ;;
  Linux-aarch64) ASSET=tailwindcss-linux-arm64; SUM=55fd0b241214eff3de1e8ee4f22796662f2d2e7a49bcfca7477cfd0bac398195 ;;
  Darwin-arm64)  ASSET=tailwindcss-macos-arm64; SUM=cdf646702987a743464dff4d9c60fd4480d1c1e73dd819a9a67f1078815dce9d ;;
  Darwin-x86_64) ASSET=tailwindcss-macos-x64;   SUM=7922e0953f2110c05976e3bf58f14e643d90427575e766b7d433f5f80cbee7e1 ;;
  *) echo "tailwind.sh: no pinned binary for $(uname -s)-$(uname -m)" >&2; exit 1 ;;
esac

root="$(cd "$(dirname "$0")/.." && pwd)"
dest="$root/bin/tailwindcss-$VERSION"

sha() { if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1; }

if [[ -x "$dest" && "$(sha "$dest")" == "$SUM" ]]; then
  echo "tailwind.sh: $dest already present and verified"
  exit 0
fi

mkdir -p "$root/bin"
tmp="$(mktemp "$root/bin/.tailwindcss.XXXXXX")"
trap 'rm -f "$tmp"' EXIT
curl -fsSL --retry 3 -o "$tmp" \
  "https://github.com/tailwindlabs/tailwindcss/releases/download/v$VERSION/$ASSET"
got="$(sha "$tmp")"
if [[ "$got" != "$SUM" ]]; then
  echo "tailwind.sh: checksum mismatch for $ASSET v$VERSION (got $got, want $SUM); refusing it" >&2
  exit 1
fi
chmod +x "$tmp"
mv "$tmp" "$dest"
echo "tailwind.sh: installed $dest (sha256 verified)"
