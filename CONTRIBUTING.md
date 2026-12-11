# Contributing

Thank you for looking. This document is short on ceremony and specific about the two
things that are unusual here: the test every feature has to pass, and what "done" means.

## The five-minute version

```sh
git clone <this repo> && cd krow
go run ./cmd/krow --demo             # then open http://localhost:8080
# or, containerised and identical:
docker compose up -d --build --wait  # then open http://localhost:18080
```

[docs/TRY-IT.md](docs/TRY-IT.md) is a guided tour of what to look at first.

No cluster, no database server, no configuration. Demo mode seeds a library, ten
definitions and a week of history, and attaches an in-process fake Kubernetes so the
authoring, applying and launching paths all work. Nothing schedules and nothing runs —
every screen says so.

Before you open a pull request, run the whole pipeline **on your machine** (it waits for a load
average under 6 and runs Go two packages at a time, so it shares the machine):

```sh
KROW_HELM=/path/to/helm-v3.19/dir hack/local-ci.py        # go, docker-build, kind, e2e
hack/local-ci.py go e2e                                    # a subset, while iterating
```

`hack/local-ci.py` runs [`.github/workflows/ci.yml`](.github/workflows/ci.yml) step by step. It reads
the workflow instead of restating it, so it runs the same steps as the workflow:
- gofmt, templ drift, vet, `helm lint`, `go test -race`, the chart goldens, staticcheck and
  govulncheck, and the coverage floors;
- the image build and its trivy scan;
- the CRDs and the chart against a kind cluster;
- the end-to-end pass over the compose stack in demo mode.

It needs go, gcc (for `-race`), docker with compose, kind, kubectl, and **Helm v3.19**: the chart
goldens differ under Helm v4, so point `KROW_HELM` at a v3.19 binary's directory. Each step prints
`ok` or `FAILED`, and the run ends with a summary per job.

**No GitHub Actions run is triggered.** The workflows run only by hand: `ci.yml` on
*Run workflow*, `docker.yml` on a release tag or by hand. Nothing runs on a
push or a pull request, Renovate's included. The pull request says which jobs ran locally and pastes
the summary they printed. A job that could not run, and why, is stated as such.

See [DEFINITION_OF_DONE.md](DEFINITION_OF_DONE.md) for what is expected of a change beyond "it
passes".

## The one test every feature has to pass

> **If the product is switched off, must this behaviour keep working?**

**Yes** → it belongs to Kubernetes. Expose it as a manifest field; never implement its
logic. Scheduled triggering, retries, timeouts, concurrency policy, resource limits,
secret mounting, isolation.

**No** → it is the product. UI, catalogue, forms, history, notifications.

There is a tripwire attached: **never persist state that sits on the critical path of a
running job.** History is not on it — that is the past. A queue, an attempt counter, a
pending-approval state, a dependency graph all are, and each one means the product has to
be alive for a job to run.

A pull request that adds a scheduler, a retry loop, a timer or a work queue will be
declined however good the code is. That is not pedantry: those subsystems are the reason
the tools this replaces need a database, a message broker and an operator on call.
[README.md](README.md#what-it-refuses-to-be) lists what the product refuses to be, and
the list is a feature.

## Where things live

```
cmd/krow/            the binary and the composition root
internal/archive/    execution archive — SHARED with KubeCron
internal/kube/       client bootstrap — SHARED
internal/sqlitex/    DSN, pragmas, migrations — SHARED
internal/krow/       model, catalog, store, emit, apply, ui — krow only
schema/              SQL migrations, embedded in the binary
catalog/             runtime descriptors: data, not code
deploy/helm/krow/    the chart
```

`internal/krow/model` imports nothing but the standard library. That is deliberate and
load-bearing — it is what lets the model become a CRD later without a rewrite — so a
change that makes it import `database/sql`, `net/http` or `client-go` needs a very good
argument.

## Conventions that are not negotiable

**Adding a runtime is a YAML file in `catalog/`, never a code change.** If the emitter
would need to know which runtime it is rendering, a field is missing from the descriptor
schema. Images are pinned by digest; a tag is recorded alongside so the refresh
mechanism knows what to re-check.

**krow never stores or reads the value of a secret.** Typed `Secret` handling exists in
exactly one package, `internal/krow/secretwrite`, and a test walks the repository and
fails the build if that stops being true. If you find yourself needing to read a Secret,
the design has a different answer — ask in an issue first.

**A job may only reference a credential registered in the library.** The job form has no
field for a Secret name and neither does the POST body: `SecretRef.SecretName` is
resolved from the chosen credential by `ui.LibraryResolver`, which is its only writer.
Adding a way to name a Secret directly would remove the only thing making that rule true.

**Comments explain why, not what.** The codebase is unusually heavily commented and the
comments carry the reasoning — which alternative was rejected, which failure the code is
shaped around. A change that alters the reasoning should update the comment; a change
that only alters the code usually should not need to.

**No shell strings.** Every command the emitter produces is exec-form argv. A parameter
value can then never become a shell token, and that is not something to relax for
convenience.

## Commits and pull requests

Conventional Commits, because the changelog is generated from them:

```
feat(ui): pick a repository from the library when authoring a job
fix(emit): use StrictHostKeyChecking, not the option ssh does not have
chore(deps): bump k8s.io/client-go to v0.36.3
docs(readme): state the two availability regimes
```

Scopes are package names (`ui`, `emit`, `store`, `model`, `apply`, `demo`, `catalog`,
`chart`, `deps`, `ci`). `!` or a `BREAKING CHANGE:` footer for anything that changes a
stored schema, a manifest krow emits, or a flag.

A pull request should say what it changes, why, and what would have to be true for it to
be wrong. Small and focused beats complete: a change that does one thing is a change that
can be reverted on its own.

## Cutting a release

A tag is the whole trigger. `docker.yml` builds the image, pushes it to `ghcr.io` and creates
the GitHub release with the chart attached; nothing is published from a laptop.

Three things first, in this order — the workflow refuses the tag otherwise, because both
mistakes are invisible once the tag exists:

1. `deploy/helm/krow/Chart.yaml` — set `appVersion` to the tag. The chart's image tag defaults
   to it, so a mismatch installs a chart pointing at an image nobody pushed.
2. `CHANGELOG.md` — the top `## ` heading has to name the version, as `## 1.2.3 — YYYY-MM-DD`.
   The release notes are that whole section, so a heading saying "Unreleased" is a release page
   nobody can read. What the guard actually checks is that the **first** line starting with `## `
   *contains* the tag with any leading `v` stripped — so `## 1.2.3` and `## v1.2.3` both pass, and
   the file's own convention is the first. Two consequences worth knowing before you write one:
   nothing above that heading may start with `## `, or the guard reads the wrong line; and the
   notes are the section **verbatim**, so a placeholder left in it gets published. Keep any
   in-progress marker as an HTML comment.
3. Everything in [DEFINITION_OF_DONE.md](DEFINITION_OF_DONE.md) is green on `main`.

Then:

```sh
git tag v1.2.3 && git push origin v1.2.3
```

The image lands as `ghcr.io/<owner>/krow` under `1.2.3`, `v1.2.3`, `1.2`, `1` and
`latest` — both spellings of the version, because the chart writes one and semver the other.
Building locally stays what it always was: `docker compose up` and `docker build` for
development. A release image is CI's, so what is published is what the repository says.

**While GitHub Actions cannot run** (the account has no Actions budget), the tag triggers nothing
and the image is built on a workstation instead, from the tagged commit:

```sh
hack/release-local.sh v1.2.3            # same guard, same tags, docker build + trivy; pushes nothing
docker login ghcr.io                    # an account allowed to write schmitech-fr packages
hack/release-local.sh v1.2.3 --push     # publishes the five tags above
```

No GitHub release or chart tarball is created this way. The deployment pins the image tag.

## Reporting a bug

Include the version or commit, whether you are in demo mode or against a cluster, and —
if a manifest is involved — the emitted YAML. `GET /debug/info` prints the configuration,
the loaded runtimes and the schema versions, and is safe to paste.

For anything that looks like it lets a user reach a Secret, a namespace or a permission
they should not: **do not open an issue.** See [SECURITY.md](SECURITY.md).

## Design decisions and disagreement

Substantial changes start as an issue, not a pull request. The costly kind of rejected
work here is not a bad implementation; it is a good implementation of something the
product deliberately does not do.

Where a decision is genuinely open, it is written down as a gray area with the options and
their costs — see [docs/step0/README.md](docs/step0/README.md#contradictions-and-gray-areas).
Arguing one of those with a concrete case is the most useful contribution there is.
