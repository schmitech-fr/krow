#!/usr/bin/env bash
# Regenerates internal/krow/ui/assets/next.css from theme/theme.css and the classes used in the
# .templ and .go files of internal/krow/ui. Run it after changing a class, like `templ generate`
# after changing a .templ: the output is committed, and CI fails when it is stale.
#
# Tailwind finds classes by scanning the source as text, so a class name assembled at runtime
# ("bg-" + tone) is a class that is never generated. Write every class out in full.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
bin="$root/bin/tailwindcss-4.3.3"
[[ -x "$bin" ]] || { echo "css.sh: $bin missing; run hack/tailwind.sh first" >&2; exit 1; }
cd "$root/internal/krow/ui"
"$bin" --input theme/theme.css --output assets/next.css --minify
