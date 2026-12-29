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

VERSION=4.3.5
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64)  ASSET=tailwindcss-linux-x64;   SUM=e47695cee3f0d90623a91f3939b08bdee610eb5ad99340adff9d4145b284d6cc ;;
  Linux-aarch64) ASSET=tailwindcss-linux-arm64; SUM=ffcd0d21dbd7c605dc12743ff0c0b47debc963c86b399674084c1c8f2c96ecad ;;
  Darwin-arm64)  ASSET=tailwindcss-macos-arm64; SUM=f3f4f5d1727e2b693b8f1c9a1492b5dd87008c86ea286bee1589cb458e6235fc ;;
  Darwin-x86_64) ASSET=tailwindcss-macos-x64;   SUM=a63702686a3ed048b3135d84a73be49ea9d47f880c9b20e54b3ef60934ad8cdf ;;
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
