# Step 0 — design, for validation

Everything below is produced for review before the emitter is written. The artefacts
that fix the shape of the thing: the model, the boundary interfaces, the storage
schema, the RBAC, one fully generated manifest, and the failure-mode analysis.

Beyond the six deliverables, enough of the product is implemented to run: the
archive, the definition store, the runtime catalog, the read-side UI and the
authoring form, plus a demo seeder so the whole thing can be exercised on a laptop
with `docker compose up`. That was not scope creep for its own sake — it is what
turned "the schema looks right" into "the schema executes, the indexes are used, the
pages render, a job can be created".

Since this document was written, manifest emission, the apply path and the **archiving watcher**
have all landed — gray area 1 was resolved as option B, which is what the first two were waiting
on. A pod that terminates now becomes a row in the history, in both modes: demo mode runs the
same watcher against an in-process fake Kubernetes, with a fake kubelet supplying the one
behaviour that fake lacks.

What is still missing is **log capture**. The watcher records that a run happened and how it
ended, not what it printed, so every execution says as much rather than showing an empty box —
which is the same rule the rest of the product follows about admitting what it does not do.

| # | Deliverable | Where |
|---|---|---|
| 1 | SQL schema, metadata and logs separated, every index justified | [01-sql-schema.md](01-sql-schema.md) · `schema/` |
| 2 | Go model incl. the declarative runtime descriptor, CRD-promotion argument | [02-model.md](02-model.md) · `internal/krow/model/` |
| 3 | Boundary interfaces and the shared/private split with KubeCron | [03-interfaces.md](03-interfaces.md) · `internal/*/port.go` |
| 4 | Minimal RBAC | [04-rbac.md](04-rbac.md) · `deploy/rbac.yaml` |
| 5 | Generated CronJob: snippet + catalog(Python 3.12), full | [05-generated-manifests.md](05-generated-manifests.md) · `examples/generated/` |
| 6 | Failure modes and their treatment | [06-failure-modes.md](06-failure-modes.md) |
| — | Local stack + CI, same logic as the `notes` repo | [07-pipeline.md](07-pipeline.md) · `docker-compose.yml` · `.github/workflows/` |
| — | The authoring UI: one form, on-demand by default, convertible to a cron | [08-authoring-ui.md](08-authoring-ui.md) · `internal/krow/ui/form*` |
| — | Helm chart: two namespaces, the RBAC, the archive PVC | [deploy/helm/krow/README.md](../../deploy/helm/krow/README.md) |
| — | The emitter and the apply path | [09-emitter.md](09-emitter.md) · `internal/krow/emit/` · `internal/krow/apply/` |

## What was verified rather than asserted

- **Schemas execute.** Both SQL files run clean on `modernc.org/sqlite v1.54.0`,
  the exact pure-Go driver the product ships.
- **Indexes are used.** `EXPLAIN QUERY PLAN` was run for all ten UI queries; each
  one hits its intended index, with no temp b-tree on the paging path. The plans
  are reproduced in [01-sql-schema.md](01-sql-schema.md), and the first draft of two
  indexes was changed because of what they showed.
- **The generated manifest is real.** All five documents strict-decode into
  `k8s.io/api v0.36.3` types (Kubernetes 1.36) with unknown-field rejection on.
  Octal file modes resolve correctly (`0444` → 292, `0400` → 256).
- **The code builds and is tested.** `gofmt` clean, `go vet` clean, four tests over
  the archive covering upsert idempotency on `pod_uid`, keyset paging with no gaps or
  repeats, the zstd log round-trip split back into containers, and retention
  producing `expired` rather than data loss.
- **The stack runs.** `docker compose up -d --build` → `/readyz` green, every screen
  renders, archived logs decompress and display. Verified in a browser, not just with
  curl.
- **The authoring path works end to end.** Create a job, convert it to a schedule,
  convert it back, launch it, delete it — each step asserted on its *outcome*, not its
  status code, in CI and in a browser. An invalid submission returns 422 with
  per-field messages; a launch with no cluster returns 503 saying nothing was
  launched.
- **The chart renders into real Kubernetes objects.** Every document strict-decodes
  into `k8s.io/api` types, and the invariants are asserted by value rather than by
  presence: the product and job identities are distinct, the job ServiceAccount
  carries no token, the Role has no verb on `rbac.authorization.k8s.io` and no
  wildcard, replicas is exactly 1 with `Recreate`, and the security context is
  `restricted`. Two golden renders are committed so a template change is a diff.
- **The demo covers what it claims to.** `internal/krow/demo/seed_test.go` asserts
  that all six code x runtime combinations, every enum value, and every execution
  outcome — including `Unknown`, `DeadlineExceeded`, retries and all six log states —
  are actually present. Writing it found two real bugs (see below).
- **The image digest is real**, resolved from `docker.io/library/python:3.12-slim`
  on 2026-07-25.

## Versions

Everything pinned to the newest release as of 2026-07-25:
Go 1.26.5 · `k8s.io/{api,client-go,apimachinery}` v0.36.3 (Kubernetes 1.36) ·
`modernc.org/sqlite` v1.54.0 · `a-h/templ` v0.3.1020 ·
`klauspost/compress` v1.19.1 · `sigs.k8s.io/yaml` v1.6.0 ·
`robfig/cron/v3` v3.0.1 (last release, 2020 — see gray area 7).

Two libraries this document originally listed are **not** dependencies, because the things
that would need them are not built:

- `prometheus/client_golang` — there is no `/metrics` endpoint yet. The process exposes
  `/healthz`, `/readyz` and `/debug/info`, and nothing else. Some of the numbers worth
  publishing now exist: the watcher's state, occurrences archived and write failures are on
  `/readyz` and `/debug/info`, which is enough for a probe to act on and not enough to graph.
  A scrape endpoint is what turns "the pod went unready at some point" into "archiving stopped
  at 04:12" — still absent, tracked as audit finding OBS-2.
- `google/go-containerregistry` — needed by a *verifying* image resolver, which
  `internal/krow/resolve` deliberately is not: both implementations read a digest the catalog
  or the user already supplied and report `Verified: false`, which is the honest answer for a
  reference nobody contacted a registry about.

They are listed here rather than deleted because both are still the intended choice; the
point is that this section describes a plan in those two rows and the present everywhere
else, and a reader cannot tell which without checking `go.mod`.

## The boundary test, applied

> If the product is switched off, must this behaviour keep working?

| Behaviour | Answer | Consequence |
|---|---|---|
| Scheduled triggering | Yes | One `CronJob`, applied once. Never a `Job` per tick. |
| Retries | Yes | `backoffLimit`. No retry loop in the product. |
| Timeouts | Yes | `activeDeadlineSeconds`. No timer in the product. |
| Concurrency | Yes | `concurrencyPolicy`. No lock in the product. |
| Cleanup of finished jobs | Yes | `ttlSecondsAfterFinished`. No reaper in the product. |
| Secret mounting | Yes | kubelet resolves `secretKeyRef`. The product holds a pointer. |
| Resource limits, isolation | Yes | Pod fields. |
| UI, catalogue, forms | No | The product. |
| Execution history and logs | No | The product. It records the past. |
| Notifications | No | The product. |

**Tripwire check.** Nothing persisted by this design sits on the critical path of a
running job. The `definition` table describes future intent, the `execution` tables
describe the past. There is no queue, no attempt counter, no pending-approval state,
no dependency graph. `DefinitionStatus` — drift, next run, missing secrets, last
phase — is derived in memory on every read and is never written down; if the whole
SQLite file were deleted, every scheduled job would keep running unchanged.

## Availability, stated plainly

Two regimes, and the README says so rather than hiding it:

- **Scheduled runs survive the product being down.** The CronJob is in the cluster.
  kube-controller-manager triggers it. krow is not consulted.
- **Launching on demand does not.** No product, no launch button.
  Note the precise wording: a run *already launched* survives fine — the Job is a
  cluster object like any other. What stops is the ability to start new ones.
- **A third, honest one: archiving does not survive either.** Terminations that
  happen while the product is down are recovered on restart only as far as the
  Kubernetes objects still exist. See failure mode 1.

---

# Contradictions and gray areas

These are surfaced rather than silently decided. Numbered ones marked **[decision
needed]** change what gets built.

### 1. The UI creating git-credential Secrets contradicts the secrets rule **[decision needed]**

The requested flow is: a form where you type the credentials for reaching the repo,
and krow creates a `Secret`. Requirement 13 says krow never stores, reads or
transmits a secret value. Typing a token into a krow form means the value reaches
krow's process — the two cannot both be true as stated.

Three options, in order of how much the guarantee weakens:

| | Behaviour | Guarantee |
|---|---|---|
| **A — reference only** | Operator creates the Secret (`kubectl`, External Secrets, sealed-secrets). The UI shows a picker over Secrets that exist. | Unchanged. krow has no code that can hold a secret value. |
| **B — write-only, opt-in** *(recommended)* | A "new git credential" form POSTs the value straight to the API server and drops it. Never in SQLite, never logged, never rendered back. No read path: krow keeps the metadata-only client everywhere else, so it cannot read back what it wrote. | Becomes: *krow never stores or reads a secret value; at your explicit request it can forward one, once, to the API server.* |
| **C — unrestricted** | krow manages Secrets like any other object. | Gone. Not recommended. |

**Resolved: B, and it turned out not to be optional.** A follow-on decision removed
option A's mechanism entirely — a credential may no longer point at a Secret that already
exists, because "registered in the library" then meant only that somebody typed a name into
a box, and the library could vouch for material krow had never written. With adoption gone,
B is the *only* way a credential can exist: with `--allow-secret-creation` off there are no
credentials, not a read-only library. The Secret's name is derived from the credential's name
(`model.CredentialSecretName`), so nothing submitted can influence which Secret is named.

B is what the flow actually needs and is defensible, provided the README states the
weaker guarantee honestly. It ships behind `--allow-secret-creation` (default off)
with a separate, commented-out `Role` in `deploy/rbac.yaml` granting `create` only —
no `update`, no `delete`, so krow can add a credential but never overwrite or
destroy one. **Which of A/B/C do you want?** Everything else is written assuming B,
disabled.

### 2. Secret *existence* validation needs a read grant RBAC cannot narrow

Requirement 15 wants "does this Secret exist?" checked at save time. Kubernetes has
no "exists" verb, and RBAC cannot express "metadata but not data". Mitigation: krow
uses a metadata-only informer (`PartialObjectMetadata`), whose Go type has no `Data`
field — `corev1.Secret` appears nowhere in the codebase, which makes the claim
grep-checkable. The grant still technically permits reading values, and the RBAC
file says so instead of pretending otherwise. `--secret-validation=off` drops the
rule entirely; you lose the save-time error and the "a Secret you reference was
deleted" badge.

### 3. Metadata retention vs "no bulk DELETE"

Requirement 19 says retention is per-day attached SQLite files dropped wholesale.
That works for logs. It does not work for execution *metadata*, which the UI queries
across days ("last 20 runs of this definition"): a 30-day retention would mean
fanning out over 30 files on every page load, and `SQLITE_MAX_ATTACHED` defaults to
10 anyway.

**Decision taken:** metadata lives in the single `meta.db`; only logs are sharded by
day. Metadata retention is a bounded incremental delete (500 rows per pass, one pass
per retention cycle), not a bulk one. The constraint's real target — a multi-gigabyte
blob table that fragments and needs a blocking `VACUUM` — is fully satisfied, because
the blobs are the sharded part. Metadata rows are ~300 bytes and their freed pages
get reused by the next inserts.

### 4. The six combinations are not quite orthogonal

`code × runtime` gives six valid combinations, and all six are supported. But
**dependencies** cut across both axes: installing them requires a runtime descriptor
declaring a package manager, an install command and a deps image. `custom-image`
declares none, so `custom-image + dependencies` is rejected at validation with a
message pointing at the two escape hatches (bake them into the image; or use a
catalog runtime). This is the one real coupling and the form must show it.

Also: `in-image` has no code file to point at, so `command` becomes mandatory for
that kind. Both rules belong on the form as live validation, not as save-time errors.

### 5. "Applied once" ≠ "never updated"

Requirement 4 says the CronJob is applied once and never touched again. Editing a
definition — changing the schedule, a parameter, the code — necessarily rewrites it.
The invariant that matters is: **krow never writes to the cluster on a schedule
tick.** Writes are caused by user actions only. Worth phrasing that way in the README,
because the literal reading makes definitions un-editable.

### 6. Scheduled runs freeze their parameters

For a `CronJob`, parameter values are baked into the pod template at save time.
There is no "prompt at launch" for a scheduled run — there is nobody to prompt. The
form must make that visible: a parameter marked *prompt on launch* on a scheduled
definition needs a frozen default, or the definition is invalid.

### 7. `robfig/cron` parses more than Kubernetes accepts

It is imposed for computing the next-run preview, and it is the right choice — the
CronJob controller uses the same library. But `cron.New()` defaults differ from the
controller's parser, and the optional seconds field means krow would happily preview
`*/30 * * * * *` for a schedule the apiserver rejects. The parser must be constructed
as `cron.NewParser(cron.Minute|cron.Hour|cron.Dom|cron.Month|cron.Dow|cron.Descriptor)`
to match. Separately, the preview must render in `spec.timeZone`, not the product's
zone, or the UI will disagree with reality twice a year.

Note also: robfig/cron's last release is v3.0.1 (2020). It is stable and vendored by
Kubernetes itself, so this is not a red flag, but Renovate will never propose a bump
and nobody should expect one.

### 8. The dependency cache PVC has a concurrency and access-mode problem

Requirement 8 says dependencies are installed by an init container with a cache on a
PVC. A `ReadWriteOnce` claim can only be mounted by pods on one node, so any
definition whose jobs can be scheduled elsewhere will hang on volume attachment. And
pip's cache is not safe for concurrent writers, so `concurrencyPolicy: Allow` plus a
shared cache is a corruption path.

**Decision taken:** the cache is off by default and opt-in per definition. When
enabled, krow validates that the claim exists and that its access modes include
`ReadWriteMany`, refusing to emit otherwise, and warns when the definition also sets
`concurrencyPolicy: Allow`. The example manifest shows it enabled to exercise the path.

### 9. NetworkPolicy cannot express what git-clone and pip actually need

Requirement 22 wants a restrictive NetworkPolicy by default. But the init containers
need egress to GitHub and PyPI, which are hostnames behind rotating CIDRs, and
vanilla NetworkPolicy has no FQDN egress. The emitted policy is therefore CIDR-based
and the form says so; the default for the "reach the public internet" case is
`0.0.0.0/0` on 443 with RFC1918 excluded, which is honest but not tight. FQDN
policies are CNI-specific (Cilium, Calico) and belong behind a pluggable emitter in
phase 2, not in a v1 promise.

### 10. The shared `internal/` seam has only one consumer today

The archive is designed to be shared with KubeCron, and the split is real (the
archive knows nothing about definitions; the link is an opaque
`source_kind`/`source_key` pair). But KubeCron is not in this repo, so the seam has
been designed against a description rather than validated against a second consumer.
Expect one round of adjustment when the monorepo actually contains both.

### 11. Single replica, no leader election

The product is not on the critical path, so HA buys little. Two replicas would
double-apply and double-archive. The archive is idempotent by `pod_uid` so
correctness holds, but the applies are not. v1 ships `replicas: 1`,
`strategy: Recreate`. Adding leases later is a small change; pretending v1 is HA
would not be.

### 12. Parameter values are visible in the namespace

Values land in an immutable ConfigMap and, duplicated, in a pod annotation (so the
independent watcher can recover them without consulting krow's database). Both are
readable by anyone with `get` in the namespace — the same exposure as an env var,
but the form must say *parameters are not secrets* at the point of declaring one,
because AWX survey fields have a "sensitive" flag and users will expect it here.

### 13. The name

`krow` collides with **libkrun** (Red Hat's VM/container runtime library), which is
in the same problem space and will make search results useless. Worth resolving
before the first public commit, alongside the AWX-trademark constraint already noted.

### 14. The local stack cannot run a current-version cluster on this machine

The first version of `docker-compose.yml` ran a real single-node k3s, with
`deploy/rbac.yaml` applied through k3s's auto-deploy directory and krow driving it
over a rewritten kubeconfig. The design works. The machine does not: Docker Desktop's
WSL2 host is **cgroup v1**, and the Kubernetes 1.35+ kubelet hard-rejects it.
Measured — k3s v1.35.6 exits at startup, v1.34.9 and v1.33.12 boot fine.

So the local stack is either two minor versions behind the client-go the product
builds against, or it has no cluster. It now has no cluster: demo mode instead, which
makes the UI testable anywhere and keeps the version matrix honest. Restoring the
k3s stack is worth doing for integration-testing the emitter and the watcher — on a
cgroup v2 host, or in CI where the runner has one — but that belongs with the code it
would test. Details in [07-pipeline.md](07-pipeline.md).

Related, and worth knowing before you debug it yourself: **Docker Desktop cannot
bind-mount from the mapped network drive this repo lives on.** The mount silently
resolves to an empty directory. The runtime catalog is therefore baked into the
image, with the bind mount left commented out in `docker-compose.yml`.
