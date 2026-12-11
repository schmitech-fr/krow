# Design notes

Working notes for this repository. Read this before changing anything; it is short, and
most of it is about what *not* to build.

## What this is

A compiler from intent to Kubernetes manifests, paired with an execution archive. You
describe what to run — code, a runtime, parameters, credential references, a schedule —
and krow emits a `CronJob` or a `Job` and archives everything that comes out.

**Kubernetes executes. krow executes nothing.** There is no scheduler, no queue, no retry
loop, no timer and no reaper in this codebase, and adding one is the main way to get a
change declined.

## Run it

```sh
go run ./cmd/krow --demo          # http://localhost:8080, no cluster needed
docker compose up -d --build      # http://localhost:18080, same thing containerised
```

Demo mode seeds the library, eleven definitions and a week of history, and attaches an
**in-process fake Kubernetes** (`internal/krow/fakecluster`). Registering credentials,
applying manifests and launching jobs all work against it.

Nothing schedules and no code is executed. What closes the loop is `demo.Kubelet`: it gives
each Job a pod and terminates it, so the **real** archiving watcher has something to observe
and writes the history through the real mapping. Demo mode therefore exercises the watcher
rather than standing in for it — and every screen says the data is generated.

Outside a container, demo mode puts its database in the OS temp directory and reads the
catalog from `./catalog`. Both are logged at startup.

```sh
gofmt -l . && go vet ./... && go test ./...
go tool templ generate            # after editing any .templ; the output is committed
```

## The gate every change passes

> **If the product is switched off, must this behaviour keep working?**

**Yes** → it belongs to Kubernetes. Make it a manifest field; implement none of its logic.
**No** → it is the product: UI, catalogue, forms, history.

Tripwire: **never persist state on the critical path of a running job.** History is the
past and is fine. A queue, an attempt counter, a pending-approval state, a dependency graph
are not — each one means the product must be alive for a job to run.

If the entire SQLite file were deleted, every scheduled job would keep running unchanged.
That property is the product.

## Rules that are enforced

The full table, with the test behind each rule, is [docs/INVARIANTS.md](INVARIANTS.md). **Read the
rows for the area you touch, and add a row when you add an invariant.** The ones most often at stake:

- krow never stores or reads a secret value. `corev1.Secret` appears only in `internal/krow/secretwrite`.
- A form or POST body can never name a Secret or a clone URL: `ui.LibraryResolver` derives both from
  the library. A CR cannot name a Secret either.
- Every read takes `model.Scope`. The zero scope admits nothing, and invisible reads as not-found.
- Every image is digest-pinned. Emitted pods are non-root, read-only, with no token and `restartPolicy: Never`.
  Emitted manifests are pure, and the goldens in `internal/krow/emit/testdata` are the review surface.
- What git declares is read-only on the screens; what a screen created stays editable there.
- A launch-time value or forge delivery never enters the spec hash. A model field and its column are one
  change, and only a round trip through the real store proves it.
- No read holds memory proportional to a log.

## Layout

```
cmd/krow/            binary + composition root (all wiring decisions live here)
internal/krow/model/ the definition model — stdlib only, no storage/transport/k8s types
internal/krow/port/  boundary interfaces; no logic
internal/krow/emit/  the compiler: definition in, manifests out. Pure, no I/O
internal/krow/apply/ the only cluster write path
internal/krow/store/ SQLite projection of the model
internal/krow/ui/    templ + HTMX; LibraryResolver enforces the credential rule.
                     The overview screen lives in dashboard*.{go,templ}: aggregates in, no SQL
internal/krow/crd/         the two kinds krow reads from git: Project, Inventory. Templates are screen-only
                           One file per kind for the decode, one for the reconciler. krow never writes them
internal/krow/catalog/     runtime descriptors, from YAML files (the chart's catalog.runtimes)
internal/krow/jobtemplate/ the job templates: embedded YAML, no state. Not in catalog/, because a ConfigMap
                           replaces that directory and its loader refuses anything but a Runtime
internal/krow/watch/       archiving watcher: terminated pods -> archive rows, for pods krow emitted
                           and for pods it only observes (ARC's runners) under SourceKindObserved
internal/krow/keyscan/     SSH host keys for the inventory and repository forms. Authoring only: never on a job's path
internal/krow/auth/        password hashing, throttles, gates — no HTTP in here
internal/archive/retain/   one log-retention pass. No timer: a chart CronJob is the "when"
internal/krow/demo/        generated data + the fake kubelet (demo only)
internal/krow/fakecluster/ in-process Kubernetes for demo mode
internal/archive/    execution archive — SHARED with KubeCron
internal/kube/, internal/sqlitex/   also SHARED
schema/              SQL migrations, embedded
catalog/             runtime descriptors: data, not code
deploy/helm/krow/    the chart
```

`internal/krow/model` importing anything beyond the standard library is a design change,
not a refactor: the stdlib-only rule is what lets the model be promoted to a CRD later
without a rewrite.

## Conventions

**Adding a runtime is a YAML file in `catalog/`.** Never a code change. If the emitter would need to
know which runtime it is rendering, a field is missing from the descriptor schema.

**Comments carry the why.** This codebase is heavily commented on purpose: the comments
record which alternative was rejected and which failure the code is shaped around. Match
that density. A comment that restates the code is worse than none.

**Errors name the object and the fix.** An RBAC denial says which verb on which resource;
a validation failure names the field and what to do. "Permission denied" sends someone to
read logs instead of a Role.

**Validation is layered, and the order matters.** `model.Validate` knows the rules and can
see neither the library nor the catalog. `ui.LibraryResolver` knows the library. The
handler knows the catalog and the cron grammar. Library resolution runs *before*
`model.Validate`, because it is what fills in the fields Validate then checks.

**Every mutation is a POST.** A GET that changes state is one a prefetcher will eventually
fire — and one of these mutations creates a Job.

**No shell strings.** Exec-form argv everywhere, so a parameter value can never become a
shell token. The single generated script (git clone) passes every user value through the
environment.

## Traps

Each has its story in [docs/GOTCHAS.md](GOTCHAS.md); search it for your area before starting.

- A templ line of prose starting with `if`, `for` or `switch` parses as a statement, and the error points
  at a distant `}`.
- `store.List` is shallow. Anything that emits, edits, applies or launches calls `Get`.
- The fake cluster validates nothing and has no controllers, so a working demo proves no manifest valid.
- A fragment tested by calling its handler has untested middleware; go through the mux.
- `PrincipalFrom` returns nil with authentication off. Use `ui.actor(r)`.
- Before adding a cluster write, check which verb the chart grants. Every new top-level chart value needs
  a `| default`, because of `--reuse-values`.
- Widening a SQL CHECK means rebuilding the table with `-- krow:rebuild-table`. `--data-dir` must not be SMB/NFS.
- A textarea posts CRLF. Every repeatable form row must submit every column.
- A CRD schema prunes in silence: removing a field loses data with no warning. `crds/` is never upgraded by Helm.
- `deploy/helm` goldens differ under local Helm v4; CI uses v3.19.

## Current state

Working, released and deployed by version: tags `v0.3.2` onwards, each with an image tagged the same
(`ghcr.io/schmitech-fr/krow`) and a chart whose `appVersion` names it; tagging stays a person's act.
krow makes no outbound request to a forge,
runners belong to ARC (krow only archives them), and `Credential` will never be a CR. State, roadmap and
rejected designs (Postgres, Redis, a SPA) are in [docs/STATE.md](STATE.md).

## Where everything else is

- [docs/INVARIANTS.md](INVARIANTS.md), [docs/GOTCHAS.md](GOTCHAS.md), [docs/STATE.md](STATE.md): moved here from this file
- [DEFINITION_OF_DONE.md](../DEFINITION_OF_DONE.md) and [CONTRIBUTING.md](../CONTRIBUTING.md): what a change is held to
- [README.md](../README.md): what it is and what it refuses to be; [SECURITY.md](../SECURITY.md): reporting and scope
- [docs/step0/](step0/README.md): model, interfaces, schema, RBAC, failure modes
- [CHANGELOG.md](../CHANGELOG.md): what changed; history in [docs/archive/](archive/)
- [docs/TRY-IT.md](TRY-IT.md), [docs/GIT-SETUP.md](GIT-SETUP.md), [docs/TRIGGERS.md](TRIGGERS.md), [docs/RUNNERS.md](RUNNERS.md), [docs/READY_2_PROD.md](READY_2_PROD.md)
