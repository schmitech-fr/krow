#!/usr/bin/env bash
#
# The apiserver contract: what krow ships as custom resources, checked against a real apiserver.
#
# ## Why a cluster, when there are already schema tests
#
# `internal/krow/crd/schema_test.go` walks each Go model against its CRD by reflection, and
# `examples_test.go` walks each example against the same schema. Both are worth having and neither
# can answer the question this script asks. They prove the schema **mentions** every field. They do
# not prove the apiserver **accepts the CRD document**, and they cannot: the rules a structural
# schema has to satisfy live in the apiserver, not in the YAML.
#
# This repository has already paid for that gap twice.
#
#   * A shipped `catalog/*.yaml` was not applicable as a CR at all. `kubectl apply -f
#     catalog/python-3.12.yaml` is refused with `unknown field "metadata.displayName"` and four more
#     like it, because Kubernetes owns `metadata` and rejects what a structural schema cannot declare.
#     The promise that a descriptor was "applicable as a CR unchanged" had been in a comment since the
#     first commit and was false. Found on 2026-08-04 by applying a file to a real cluster, which was
#     the only way it was ever going to be found.
#   * A field removed from a schema was **pruned in silence** from every CR still setting it: the
#     object applied, `kubectl` said `configured`, `status.applied` was true, and an Ansible job named
#     no hosts at all — which ansible reports as a success having touched nothing. Twelve hosts in git,
#     zero in the cluster.
#
# `deploy/helm/krow/crds/krow.dev_projects.yaml` shipped on 2026-09-07 and no apiserver had seen it
# until this script existed.
#
# ## What this deliberately does not do
#
# It does not run krow. That needs an image, a volume and a database, the reconcilers are not what
# this is for, and the `e2e` job already drives the whole product through compose. Everything here is
# about the contract with the apiserver: the CRDs install, the examples apply, nothing is pruned, and
# the chart's objects are ones this apiserver would accept.

set -euo pipefail

CRDS=deploy/helm/krow/crds
EXAMPLES=examples
# The namespaces the examples declare. Created rather than rewritten: an example that says
# `namespace: krow` is documentation somebody will copy, so the check has to work on it as written.
NAMESPACES=(krow krow-system)
# Every kind krow ships a CRD for. A kind with no example is a kind nothing has ever applied, which
# is exactly the state `Project` was in until 2026-09-08 — so this list makes that a
# failure rather than a silence.
KINDS=(Inventory Project)

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

echo "==> the cluster"
# Printed because the answer this job gives depends on it: the rules a structural schema must
# satisfy are the apiserver's, so "which apiserver" is the first thing to know from a failure log.
kubectl version
for ns in "${NAMESPACES[@]}"; do
  kubectl create namespace "$ns" --dry-run=client -o yaml | kubectl apply -f -
done

echo
echo "==> installing the CRDs"
# `--validate=strict` on the CRDs themselves: a CustomResourceDefinition is an ordinary object with
# its own schema, and a typo in ours is refused here rather than accepted and ignored.
kubectl apply --validate=strict -f "$CRDS"

# Established, not merely created. The apiserver accepts a CRD before it serves the resource, so a
# `kubectl apply` of a CR issued too early fails with "no matches for kind" — a race that would make
# this job flake and read as a schema problem.
for f in "$CRDS"/*.yaml; do
  name=$(kubectl get -f "$f" -o jsonpath='{.metadata.name}')
  kubectl wait --for=condition=Established --timeout=60s "crd/$name"
done
kubectl get crd -o custom-columns='NAME:.metadata.name,VERSIONS:.spec.versions[*].name' | grep krow.dev

echo
echo "==> applying every example that declares a krow kind"
# Detected rather than listed, so a new example is covered the day it lands — the same reasoning as
# examples_test.go, which walks the directory instead of naming files.
mapfile -t files < <(grep -l "apiVersion: krow.dev/" "$EXAMPLES"/*.yaml "$EXAMPLES"/*.yml 2>/dev/null | sort)
if [ "${#files[@]}" -eq 0 ]; then
  echo "FAIL: no example declares a krow kind, so this job would check nothing"
  exit 1
fi

: > "$work/kinds.txt"
for f in "${files[@]}"; do
  echo
  echo "--- $f"

  # A clean slate per file. Two examples may declare the same object — they are independent
  # demonstrations, and that is not a defect in them — but applying them into one cluster in
  # sequence means the second inherits the first's fields, and then "did the server keep what this
  # file sent" is a question about the previous file. Deleting between files makes each example
  # answer for itself, which is what the job claims to check.
  kubectl delete inventories,projects --all -A --ignore-not-found >/dev/null

  # What the manifest asks for, as the apiserver will receive it. Client-side and local: this is the
  # "sent" half of the pruning comparison, and it must not come from the cluster.
  # What the file says, read from the file — NOT from `kubectl apply --dry-run=client -o json`,
  # which is what this did first and which made the job wrong in a way worth recording.
  #
  # Client-side apply computes a three-way merge, so for an object that ALREADY EXISTS it fetches the
  # live one and prints the *merged* result. Two examples in this directory legitimately declare the
  # same Inventory, so on the second file "sent" came back carrying a field only the first file had
  # set — while the real write below is `--server-side`, where a field the same manager no longer
  # applies is correctly removed. The two apply semantics disagree about field ownership, and the job
  # reported that disagreement as pruning: `spec.description SENT AND NOT STORED`, on a schema that
  # declares it perfectly well.
  #
  # Reading the YAML directly removes the server from the question. "Sent" now means what is written
  # in the file, which is the only thing this check should ever have compared against.
  python3 -c 'import json, sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1], encoding="utf-8")) if d]
json.dump({"kind": "List", "items": docs}, sys.stdout)' "$f" > "$work/sent.json"

  # The apply that matters. `--validate=strict` is the gate that turns an undeclared field into
  # `strict decoding error: unknown field ...` instead of a silent prune — it is what would have
  # caught `metadata.displayName`. `--server-side` so field ownership is the apiserver's, which is
  # how Argo CD and krow's own writer apply.
  kubectl apply --server-side --validate=strict -f "$f"

  # What the apiserver kept. `get -f` reads the identities out of the same file, so the two halves
  # cannot drift apart by a name typed twice.
  kubectl get -f "$f" -o json > "$work/stored.json"

  python3 hack/crd-no-pruning.py "$work/sent.json" "$work/stored.json"

  # The kinds this file applied, for the coverage tally below. Read out of the local JSON rather
  # than with a jsonpath over the cluster's answer: kubectl wraps several objects in a `List` and
  # returns one bare, so a single expression that handles both ends up counting `List` as a kind.
  python3 -c 'import json, sys
doc = json.load(open(sys.argv[1], encoding="utf-8"))
for o in doc.get("items", [doc]):
    print(o["kind"])' "$work/sent.json" >> "$work/kinds.txt"
done

echo
echo "==> every kind krow ships a CRD for has at least one example"
missing=0
for kind in "${KINDS[@]}"; do
  n=$(grep -c "^${kind}$" "$work/kinds.txt" || true)
  printf '  %-12s %s applied\n' "$kind" "$n"
  if [ "$n" -eq 0 ]; then
    echo "  FAIL: no example applies a $kind, so nothing has ever put one in front of an apiserver"
    missing=1
  fi
done
[ "$missing" -eq 0 ] || exit 1

echo
echo "==> the chart's objects, validated by this apiserver"
# A server dry-run and not `helm template`: a client-side render cannot know that a field is
# immutable, that a quantity is unparseable or that a `secretKeyRef` with an empty `key` is refused
# — and that last one is not hypothetical. `helm upgrade --reuse-values` rendered exactly that once,
# because it reuses stored values and applies no new chart defaults, and the Deployment was refused
# by the apiserver with a message about the key rather than about the value that was missing.
#
# Both positions of `crd.authoring`, because the write verbs are a different Role and neither golden
# renders the wider one. See deploy/helm/crd_authoring_test.go, which pins the verbs by value.
for authoring in false true; do
  echo "--- crd.enabled=true crd.authoring=$authoring"
  helm install krow deploy/helm/krow \
    --namespace krow \
    --dry-run=server \
    --set crd.enabled=true \
    --set "crd.authoring=$authoring" \
    > "$work/render-$authoring.yaml"
  echo "    accepted, $(grep -c '^kind:' "$work/render-$authoring.yaml") objects"
done

echo
echo "the apiserver accepted every CRD, every example and the chart, and pruned nothing"
