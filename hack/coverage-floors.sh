#!/usr/bin/env bash
#
# Coverage floors — one global, and one per package that carries an invariant.
#
# A *floor*, not a target (audit TEST-2). It exists to catch a collapse, not to be climbed: raise a
# number when it is comfortably beaten, never chase one with filler assertions.
#
# ## Why the global floor was not enough (audit TEST-11)
#
# One number over `./...` averages a new package away. `internal/krow/crd` shipped two library
# reconcilers with **zero** reconciler tests and the global figure did not move enough to notice —
# which is the condition that hid the `managed_by` defect for a month: a marker written on the way in
# and read back empty for ever, so the reconciler refused its own work on every resync while the
# suite stayed green.
#
# So the packages where a silent regression costs the most get their own floor. They are the ones
# whose tests *are* the invariants in the design notes' table: the compiler, the store, the screens, the
# custom-resource doors, the archiving watcher, and the model every one of them projects.
#
# ## The floors are a ratchet
#
# Each is set a little below what the package measured when it was added, so this cannot fail on the
# day it lands. They are meant to be **raised** as coverage improves, and never lowered to make a
# change fit — a floor lowered to admit a commit is a floor that has stopped being a gate. If one is
# in the way, the answer is a test.
#
# ## Generated code is excluded before this runs
#
# The caller strips `_templ.go`, and that is what makes the numbers mean anything: templ emits an
# enormous amount of straight-line writing code from a small .templ file — 49% of every statement in
# this repository — so measuring it doubled the denominator with code nobody writes and nobody can
# sensibly test. The whole figure was dragged from 54.6% to 41.5% by generated output, which is how a
# floor of 45 came to fail while the hand-written code was comfortably over it.
#
# Usage: hack/coverage-floors.sh cover.out

set -euo pipefail

profile="${1:?usage: coverage-floors.sh cover.out}"

# The global floor, over authored code. Strictly stronger than the 45-over-everything it replaced.
GLOBAL_FLOOR=50.0

# Per-package floors, measured 2026-09-08 and set with about two points of headroom.
#
#   package                    measured   floor
#   internal/krow/crd            62.1%      60
#   internal/krow/store          54.5%      52
#   internal/krow/ui             58.3%      56
#   internal/krow/emit           87.7%      85
#   internal/krow/watch          83.7%      80
#   internal/krow/model          58.6%      56
#
# `emit` and `watch` sit high because their tests are goldens and archiving assertions rather than
# unit tests around helpers, and they should stay there: the emitter's output is what reaches a
# cluster, and the watcher's is the archive.
PACKAGE_FLOORS="\
krow/internal/krow/crd 60.0
krow/internal/krow/store 52.0
krow/internal/krow/ui 56.0
krow/internal/krow/emit 85.0
krow/internal/krow/watch 80.0
krow/internal/krow/model 56.0"

# Per-package coverage, weighted by statement exactly as `go tool cover` weights the total.
#
# Computed from the profile rather than by running `go test` once per package: a second run would
# double the most expensive step in this pipeline, and the profile already holds every line needed.
# Each record is `file.go:from.col,to.col numStatements timesExecuted`, so the package is the
# directory of field one and the coverage is covered-statements over total-statements.
measured() {
  awk 'NR > 1 {
    split($1, f, ":"); path = f[1]; sub(/\/[^\/]*$/, "", path);
    stmts = $(NF - 1); count = $NF;
    total[path] += stmts;
    if (count + 0 > 0) { covered[path] += stmts }
  }
  END { for (p in total) if (total[p] > 0) printf "%s %.1f\n", p, 100 * covered[p] / total[p] }' "$profile"
}

total=$(go tool cover -func="$profile" | tail -1 | awk '{ print substr($3, 1, length($3) - 1) }')
echo "coverage of hand-written code: ${total}% (floor ${GLOBAL_FLOOR}%)"

failed=0
if awk -v t="$total" -v f="$GLOBAL_FLOOR" 'BEGIN { exit !(t + 0 < f + 0) }'; then
  echo "FAIL: overall coverage ${total}% is below the ${GLOBAL_FLOOR}% floor"
  failed=1
fi

# Read the measurements once into a lookup, so a package that vanished from the profile is
# distinguishable from one that scored zero. A package with no records at all is the shape this
# whole file exists to catch — a new package with no tests — and it must fail rather than be skipped.
all=$(measured)

echo
printf '%-34s %8s %8s\n' 'package' 'covered' 'floor'
while read -r pkg floor; do
  [ -n "$pkg" ] || continue
  got=$(awk -v p="$pkg" '$1 == p { print $2 }' <<<"$all")
  if [ -z "$got" ]; then
    printf '%-34s %8s %8s   FAIL: not in the profile at all\n' "$pkg" '—' "$floor"
    failed=1
    continue
  fi
  if awk -v g="$got" -v f="$floor" 'BEGIN { exit !(g + 0 < f + 0) }'; then
    printf '%-34s %7s%% %7s%%   FAIL\n' "$pkg" "$got" "$floor"
    failed=1
  else
    printf '%-34s %7s%% %7s%%   ok\n' "$pkg" "$got" "$floor"
  fi
done <<<"$PACKAGE_FLOORS"

if [ "$failed" -ne 0 ]; then
  echo
  echo "A floor is a ratchet: it is raised when coverage improves and never lowered to admit a"
  echo "change. If one of these is in the way, the answer is a test — see the header of this file."
  exit 1
fi
