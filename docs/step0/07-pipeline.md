# 7 — Local stack and CI

Same logic as the `notes` repo: one `docker compose up -d --build` brings up
everything, and the CI e2e job runs that exact command. Nothing works locally that CI
does not also run.

## The local stack

```
docker compose up -d --build      →  http://localhost:18080
```

**One service. No cluster, no database server.** krow runs in demo mode: on an empty
data volume it seeds the archive with ten generated definitions and a week of
execution history, then serves the UI from that.

The fake data is written **through the real store and the real archive** — same
schema, same inserts, same zstd log blobs, same keyset paging. What you are looking
at is real data that happens to describe runs which never occurred. Nothing is
stubbed at the rendering layer, so "the UI looks right" actually means the storage
layer works.

The ten definitions cover every axis of the model, so that exercising the UI
exercises each shape. Most importantly **all six code x runtime combinations**, which
nothing else forces to be tried together — the two axes are orthogonal, so a screen
that cannot render one of them stays broken until someone authors it:

|            | catalog | custom-image |
|---|---|---|
| **snippet**  | `nightly-report` | `docs-site` |
| **git**      | `etl-customers` | `warehouse-vacuum` |
| **in-image** | `log-rotate` | `image-scan` |

| Definition | Also covers |
|---|---|
| `nightly-report` | non-UTC schedule, both secret targets, pip deps |
| `etl-customers` | pinned revision, git credentials, deps cache, `backoffLimit: 2` |
| `adhoc-backfill` | **no schedule** — the on-demand regime |
| `image-scan` | mandatory `command` + `args`, digest-pinned custom image |
| `flaky-sync` | fails ~42% of the time, `Replace` concurrency, three retries |
| `docs-site` | the only `allow-all` egress; a custom image, so no package manager |
| `warehouse-vacuum` | the minimal shape: no parameters, env, secrets or deps; explicit egress CIDRs |
| `log-rotate` | a catalog runtime that declares **no** package manager (bash) |
| `frontend-build` | npm deps, and a shared cache with `Allow` concurrency — the warning badge |
| `quarterly-close` | **suspended**, **never run**, all four parameter types, go deps |

Between them: every package manager (pip, npm, go, none), every parameter type,
every egress mode, every concurrency policy, both secret targets.

### The execution history covers more than succeeded and failed

"Succeeded or failed" is a small fraction of what the archive records, and every
other state renders differently. Each one is seeded at a fixed position rather than
sampled, because a 1-in-200 outcome sampled randomly is an outcome that is *missing*
from most seeds — which defeats the point of seeding it:

| Seeded case | Why it has to be visible |
|---|---|
| `log_state = missing` | the TTL race (failure mode 3): a **success** whose output is gone |
| `log_state = truncated` | a runaway loop; head and tail kept, middle dropped |
| `log_state = expired` | past retention — the shard file was deleted, the row was not |
| `log_state = failed` | the archive volume filled; the run itself was fine |
| `CreateContainerConfigError` | a deleted Secret. The pod never starts, so it never *terminates* — which is why the watcher also observes Jobs |
| `DeadlineExceeded` | the Job controller's wall-clock kill switch |
| `Unknown` + `NodeLost` | neither succeeded nor failed: nobody knows |
| retries | `backoffLimit: 3` means one failed occurrence is **four rows**, one Job, four pod UIDs |
| a manual run of a scheduled job | the one case where both availability regimes touch the same object |

`internal/krow/demo/seed_test.go` asserts every one of those is present, plus that
each closed set in the model is fully represented. So "the demo covers everything" is
a test rather than a claim — and a new enum value with no seeded example fails CI.

That test also caught two real bugs when it was written: the store silently dropped
`network.allowCIDRs` and `allowPorts` (the table existed; nothing wrote to it), and
the read path materialised defaults the write path had not hashed, so a stored spec
hashed differently from the one submitted — which would have produced permanent
false drift.

Re-seed with `docker compose down -v && docker compose up -d`. The seeder refuses a
non-empty archive, so pointing `--demo` at real data is a no-op rather than a disaster.

### Two things this environment taught us

**Docker Desktop cannot bind-mount from a mapped network drive.** The repo lives on
`W:`, and `- ./catalog:/etc/krow/catalog:ro` mounts an *empty* directory inside the
container — silently, with no error, leaving krow with zero runtimes. The catalog is
therefore baked into the image at `/etc/krow/catalog`, which is the right production
shape anyway (defaults ship with the binary; a ConfigMap overrides them). The bind
mount is left in `docker-compose.yml` as a commented-out override for when the repo
sits on a local disk.

**A real k3s in compose is not viable on this machine.** It was built and tested
first: k3s in a container, RBAC applied through k3s's auto-deploy manifest directory,
krow driving it over a rewritten kubeconfig. It works as a design — but Docker
Desktop's WSL2 host runs **cgroup v1**, and the Kubernetes 1.35+ kubelet hard-rejects
it (`kubelet is configured to not run on a host using cgroup v1`). Measured: k3s
v1.35.6 exits at startup; v1.34.9 and v1.33.12 boot fine.

So the choice would have been between a local stack pinned two minor versions behind
the client-go the product builds against, or no cluster at all. Demo mode is the
better answer: it makes the UI testable on any laptop with nothing but Docker, and it
keeps the version matrix honest. The k3s stack is worth restoring for
integration-testing the emitter and the watcher — either on a cgroup v2 host, or in
CI where the runner has one — but that belongs with the code it would test.

## CI

`.github/workflows/ci.yml`, push to `main` only (same decision as notes: no runs on
other branches or PRs; Renovate bumps are validated by the main run after merge).

| Job | Does |
|---|---|
| `go` | gofmt · **templ drift check** · `go vet` · `go test -race` |
| `docker-build` | buildx build, no push, GHA cache |
| `e2e` | `docker compose up -d --build`, poll `/readyz`, check every screen, exercise the authoring path, tear down |

**The templ drift check** matters more than it looks. The generated `_templ.go` files
are committed so `go build` works without the templ binary; the check regenerates and
fails if the committed output differs, which catches "edited the .templ, forgot to
regenerate" — a change that otherwise ships a UI that silently does not match its
source.

**The e2e check asserts sizes, not just status codes.** A handler returning 200 with
an empty body passes a naive check. It also resolves a real definition ID and a real
execution ID out of the seeded pages and follows them, and greps the execution page
for a rendered log block — so the zstd round-trip is exercised end to end in CI.

**The authoring step asserts outcomes, not redirects.** It creates a job, converts it
to a schedule, converts it back, launches it and deletes it — checking after each step
that the *page changed accordingly*, because a 303 to the right URL proves nothing
about what was stored. It also pins two properties that would otherwise rot quietly:
the schedule preview must render in the schedule's own zone (grep for `CEST`, not the
runner's UTC), and a launch with no cluster attached must return **503** saying
nothing was launched. That second one is the guard against the worst regression
available here — a Run button that silently does nothing.

`-race` needs cgo, which the Ubuntu runner has and a stock Windows dev box does not;
locally, run `go test ./...`.

`.github/workflows/docker.yml` publishes to GHCR on `main` and on `v*` tags, same
shape as notes.

## The image

`gcr.io/distroless/static-debian12:nonroot`, `CGO_ENABLED=0`.

Distroless static is not a preference, it is the constraint that picked the storage
layer: it has no libc to link against, which is why the driver is
`modernc.org/sqlite` (pure Go) and not `mattn/go-sqlite3` (cgo). Every dependency
added to this project has to clear the same bar.

One wrinkle worth recording: the builder stage creates `/out/data/logs` and copies it
in with `--chown=65532:65532`, because Docker seeds a fresh named volume from the
image path *including ownership* — without it, `/data` is root-owned and the nonroot
process cannot create `meta.db`.
