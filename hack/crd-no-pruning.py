#!/usr/bin/env python3
"""Assert that an apiserver stored every field a manifest sent.

A structural schema **prunes a field it does not declare, silently**. The object applies, `kubectl`
says `configured`, and the value is gone: no warning, no deprecation window, and no way to notice by
reading the result. This repository has paid for that once already — a Definition carrying the
pre-2026-08-10 `spec.inventory` block applied cleanly, reported `status.applied: true`, and left an
Ansible job naming no hosts at all, which ansible reports as a success having touched nothing.
Twelve hosts in git, zero in the cluster, and nothing anywhere saying so.

`kubectl apply --validate=strict` catches the same class as a hard error and is the first gate in
the job that calls this. This is the second, and it is not redundant: strict validation compares
against the *published* OpenAPI, so it answers "did the client recognise this field", while the
comparison here answers "did the server keep it". Those come apart whenever the schema the apiserver
serves and the schema it stores under disagree, which is exactly what a half-applied CRD upgrade is.

Usage:
    crd-no-pruning.py SENT.json STORED.json

Both arguments are `kubectl ... -o json` output: a single object or a List of them. Objects are
matched on (kind, namespace, name), and every leaf the manifest set must be present and equal in
what came back. Extra fields in the stored object are fine — defaulting adds them.
"""

import json
import sys


def objects(blob):
    """Flatten kubectl's output into a list of objects, whether or not it wrapped them in a List."""
    if blob.get("kind") == "List":
        return blob.get("items", [])
    return [blob]


def key(obj):
    meta = obj.get("metadata") or {}
    return (obj.get("kind"), meta.get("namespace") or "", meta.get("name") or "")


def compare(sent, stored, path, problems):
    """Assert `sent` is contained in `stored`, recursively.

    Containment and not equality, because the apiserver legitimately adds what a schema defaults and
    what its own bookkeeping needs. What it must never do is drop or alter something that was set.
    """
    if isinstance(sent, dict):
        if not isinstance(stored, dict):
            problems.append(f"{path}: sent an object, got {type(stored).__name__}")
            return
        for name, value in sent.items():
            if name not in stored:
                problems.append(
                    f"{path}.{name}: SENT AND NOT STORED — the schema does not declare it, so the "
                    f"apiserver pruned it without a word"
                )
                continue
            compare(value, stored[name], f"{path}.{name}", problems)
        return

    if isinstance(sent, list):
        if not isinstance(stored, list):
            problems.append(f"{path}: sent a list, got {type(stored).__name__}")
            return
        if len(sent) != len(stored):
            problems.append(f"{path}: sent {len(sent)} items, stored {len(stored)}")
            return
        # Positional, because these are ordered lists in every schema krow ships — argv, env,
        # parameters, contributions. A set comparison would hide a reordering, and for `argsTemplate`
        # a reordering is a different command line.
        for i, (a, b) in enumerate(zip(sent, stored)):
            compare(a, b, f"{path}[{i}]", problems)
        return

    if sent != stored:
        problems.append(f"{path}: sent {sent!r}, stored {stored!r}")


def main():
    if len(sys.argv) != 3:
        print(__doc__, file=sys.stderr)
        return 2

    with open(sys.argv[1], encoding="utf-8") as f:
        sent = objects(json.load(f))
    with open(sys.argv[2], encoding="utf-8") as f:
        stored = {key(o): o for o in objects(json.load(f))}

    problems = []
    checked = 0
    for obj in sent:
        k = key(obj)
        if k not in stored:
            problems.append(f"{k[0]} {k[1]}/{k[2]}: was applied and cannot be read back")
            continue
        # `spec` only. `metadata` is the apiserver's to rewrite and `status` is krow's to compute,
        # so comparing either would report normal behaviour as a defect.
        if "spec" not in obj:
            continue
        checked += 1
        compare(obj["spec"], stored[k].get("spec"), f"{k[0]}/{k[2]}.spec", problems)

    if checked == 0:
        print("FAIL: no object carried a spec, so this compared nothing", file=sys.stderr)
        return 1

    if problems:
        print(f"FAIL: the apiserver did not store {len(problems)} field(s) as sent:", file=sys.stderr)
        for p in problems:
            print(f"  - {p}", file=sys.stderr)
        print(
            "\nA pruned field is the failure mode this check exists for: the apply succeeded and the\n"
            "value is gone. Either declare the field in the CRD schema under\n"
            "deploy/helm/krow/crds/, or stop setting it in examples/.",
            file=sys.stderr,
        )
        return 1

    print(f"every field of {checked} object(s) survived the apply")
    return 0


if __name__ == "__main__":
    sys.exit(main())
