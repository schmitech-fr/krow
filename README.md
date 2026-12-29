# krow

[![Licence](https://img.shields.io/github/license/schmitech-fr/krow)](LICENSE)
[![CI](https://github.com/schmitech-fr/krow/actions/workflows/ci.yml/badge.svg)](https://github.com/schmitech-fr/krow/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/schmitech-fr/krow)](https://github.com/schmitech-fr/krow/releases/latest)
[![Image](https://img.shields.io/badge/image-ghcr.io%2Fschmitech--fr%2Fkrow-blue?logo=docker)](https://github.com/schmitech-fr/krow/pkgs/container/krow)

A compiler from intent to Kubernetes manifests, paired with an execution archive.

You describe **what to run** — some code, a runtime, parameters, secret references, a
schedule. krow assembles the context, emits a `CronJob` or a `Job`, and archives
everything that comes out. **Kubernetes executes. krow executes nothing.**

It borrows AWX's vocabulary, which people already know, and none of its subsystems,
which existed only because Kubernetes did not.

![The overview: what is running, what failed, and the week's runs](docs/screenshots/overview.png)

| An Ansible run, as plays and tasks | The jobs that ran |
|---|---|
| ![A playbook run split into its plays](docs/screenshots/run-pipeline-dark.png) | ![The list of jobs](docs/screenshots/jobs.png) |

Every screen above is demo mode: generated data, an in-process fake cluster, nothing to install.

## Try it

```sh
go run ./cmd/krow --demo       # then open http://localhost:8080
```

or, containerised and identical:

```sh
docker compose up -d --build   # then open http://localhost:18080
```

That is the whole setup. No cluster, no Postgres, no Redis, no configuration. Demo mode
seeds the library and eleven generated definitions with a week of execution history, written
through the real store and the real archive — so what you see is real data describing runs
that never happened.

The eleven cover every shape the model can express: all six code x runtime combinations, every
package manager and parameter type — including an Ansible playbook, whose extra vars reach the
process as argv rather than as environment variables — a suspended job, one that has never run,
and an execution history containing every phase and every log state, including the awkward ones
like a run that succeeded and whose output was collected before it could be archived.

Demo mode also attaches an **in-process fake Kubernetes**, so the whole product works and
not just its read side: register a credential, use it to register a repository, author a job
against that repository, press **Run now**. Manifests are really compiled and really
applied to an object tracker you can inspect.

What does *not* happen is execution. Nothing schedules, nothing pulls an image, no pod ever
starts. A launch therefore records the occurrence a kubelet would have produced, so the
button leads somewhere rather than into silence — and says so, in the run's own output. That
distinction is the difference between a demo and a lie, so every screen states it.

There is a guided tour of all of that, including the things worth deliberately breaking, in
**[docs/TRY-IT.md](docs/TRY-IT.md)**.

**New job** opens the form. A job needs a name, some code, a runtime, and optionally a
schedule; without one it runs when you press **Run now**, and one button on its page turns
it into a cron job later. Repositories and credentials come from the **Repositories** and
**Credentials** screens, and a registered repository has a *Create a job* button that fills
the form in for you. A git-sourced job clones a repository from that library and nothing else:
its clone URL and its revision come from the library row, so there is no URL to type and no
branch to keep in step with one. Both screens can also *correct* an entry — a URL, a branch that
moved, a credential to attach, what a credential says about itself — without forgetting it and
registering it again; a name cannot change, because it is what the jobs already recorded, and
editing a repository does not rewrite the jobs already authored from it.
See [docs/step0/08-authoring-ui.md](docs/step0/08-authoring-ui.md).

### Reading krow from a script

A read-only JSON API sits beside the screens, behind the same sign-in and the same organisation scope:
`GET /api/v1/jobs`, `/api/v1/executions` (the Executions screen's filters, sort and cursor),
`/api/v1/repositories`, `/api/v1/credentials` (metadata only: krow holds no secret value),
`/api/v1/inventories` and `/api/v1/runtimes`, plus `GET /api/v1/executions/<id or Job name>/logs`,
which streams the stored output as text. Nothing is written through it: writing is the screens and the
custom resources.

### Words on the screens, words in the code

The console uses AWX's words; the code keeps its own names, which are older and are in every table,
column, URL and log field. Reading one with the other:

| Screen | URL | Code, database, CRD |
|---|---|---|
| Template | `/jobs/<name>` | definition (`model.Definition`, the `definition` table) |
| Job | `/executions/<Kubernetes Job name>` | execution (the archive's `execution` row); one run of a template is one Kubernetes Job |
| Preset | `/templates` | a job template file under `internal/krow/jobtemplate`: a pre-filled form |
| Launch | `POST /jobs/<name>/launch` | launch |
| Disable / Enable | | `spec.suspend` on the CronJob |
| Delete | | delete (the screens used to say "Forget") |
| Survey | parameters and the runtime options marked `promptOnLaunch` |

## Install

```sh
git clone --depth 1 --branch v0.9.0 https://github.com/schmitech-fr/krow
helm install krow krow/deploy/helm/krow -n krow --create-namespace
kubectl -n krow port-forward svc/krow 8080:8080
```

The chart runs the public image `ghcr.io/schmitech-fr/krow:v0.9.0`. Ingress, accounts and SSO:
[Deploying it](#deploying-it).

## The test every feature has to pass

> **If the product is switched off, must this behaviour keep working?**

**Yes** → it belongs to Kubernetes. Expose it as a manifest field; never implement
its logic. Scheduled triggering, retries, timeouts, concurrency policy, resource
limits, secret mounting, isolation.

**No** → it is the product. UI, catalogue, forms, history, notifications.

There is a tripwire attached: **never persist state that sits on the critical path of
a running job.** History is not on it — that is the past. A queue, an attempt counter,
a pending-approval state, a dependency graph all are, and each one means the product
has to be alive for a job to run. At that point the product has failed.

Nothing krow stores is on that path. If the entire SQLite file were deleted, every
scheduled job would keep running unchanged.

## Two availability regimes, stated rather than hidden

- **Scheduled runs survive krow being down.** The `CronJob` is in the cluster.
  `kube-controller-manager` triggers it. krow is not consulted.
- **Launching on demand does not.** No product, no launch button. A run *already
  launched* survives fine — the Job is an ordinary cluster object; what stops is
  starting new ones.

- **Archiving does not either.** The watcher recovers terminations that happened during
  downtime from its informer's initial list — but only as far as the Kubernetes objects still
  exist. A pod the TTL controller collected first is a run nobody can recover, which is why
  krow enforces a floor on `ttlSecondsAfterFinished` rather than pretending otherwise. See
  [failure mode 1](docs/step0/06-failure-modes.md).

Which regime a job is in is one nullable field, `spec.schedule`, and therefore one
radio button on the form. That is why converting a job between the two is a single
click in either direction and cannot get stuck halfway: there is no job *type* to
migrate.

## Secrets

Two rules, and both are enforced by construction rather than by discipline.

### krow never stores or reads the value of a secret

It holds references to Kubernetes `Secret` objects — name, key, and where to project them —
and the kubelet resolves them when the pod starts.

- `model.SecretRef` and `model.Credential` have **no field capable of holding a value**, and
  the `credential` table has no column for one. There is nowhere to put one.
- Secret *existence* checks go through a metadata-only client returning
  `PartialObjectMetadata`, whose Go type has no `Data` field.
- Typed `Secret` handling exists in **exactly one package**, `internal/krow/secretwrite`,
  which has one method and it is a write. `TestSecretTypesAppearOnlyInThisPackage` walks the
  repository and fails the build if that stops being true.

### A job can only use a secret you registered

A definition may reference a credential registered on the **Credentials** screen and nothing
else, and a credential exists only if **krow created the Secret behind it**. You register a credential
once, by typing the values; krow writes the Secret, names it after the credential, and from
then on it appears in a picker when you author a job.

There is no way to point a credential at a Secret that already exists. That was offered once
and removed, because it made the guarantee weaker than it read: with adoption available,
"registered in the library" meant "someone typed this name into a box", so the library could
vouch for material it had never written — a Secret made by another operator, or by a job, or
holding a token for something the author was never granted. The Secret's name is now derived
from the credential's name and nothing else, so the set of Secrets a credential can name is
exactly the set krow wrote.

This is a *resolution*, not a check, which is what makes it hold:

- The job form has **no field for a Secret name**, and neither does the POST body. There is
  nothing for a crafted request, a stale page or a script to put one in.
- `SecretRef.SecretName` and `GitSource.CredentialsSecret` are written by exactly one thing,
  `ui.LibraryResolver`, from the credential that was picked. A request naming a Secret
  directly is not refused — it has nowhere to land.
- The key is a picker too, over the key names the credential declares, so a typo is caught
  at the form rather than as a pod stuck in `CreateContainerConfigError`.
- A credential a job still references cannot be forgotten. The refusal names the jobs.

So reaching the UI still means running code in the cluster — that is what the product does —
but it does not mean mounting any Secret in the namespace. Those are different powers, and
only the first one is inherent.

Because a credential *is* a Secret krow created, `--allow-secret-creation` (off by default,
gray area 1 resolved as **option B**; forced on in demo mode, where the values reach an
in-process fake apiserver and go no further) is what makes credentials possible at all. With
it off there is no credential form — an instance that cannot write a Secret cannot register
one, and the screen says so rather than offering a form that could only be refused. Jobs that
already reference a credential keep working.

The values go straight to the API server and are never written to SQLite, never logged, and
never rendered back — not even into the form after a validation error, which is why a rejected
submission makes you retype them. The RBAC grants `create` and **not** `update`, `patch` or
`delete`, so krow cannot change or remove what it wrote.

One caveat stated plainly, because the Role alone does not carry it: RBAC cannot express
"metadata only", so the `list` verb the library needs would return values to a client that
asked for them. What prevents that is the code — the metadata-only client and the
one-package rule above — not the Role.

With that flag on, the guarantee is exactly: *krow never stores or reads the value of
a secret; at your explicit request it forwards one, once.*

## What it refuses to be

- An internal scheduler or task queue — Kubernetes provides both
- A secret vault — references only
- An Organizations/Teams hierarchy — that is Kubernetes RBAC
- A Postgres/Redis deployment — one binary and SQLite
- An inventory system — that exists for Ansible, which here is one runtime among many. A
  playbook runs through the same emitter, archive and authoring form as a Python snippet; its
  inventory is one static file with its host keys, pasted on a screen or declared in git as an
  `Inventory` resource, where it can be reviewed
- Multi-cluster — krow writes and stays in-cluster; KubeCron aggregates
- A job dependency graph — it is not an orchestrator
- An image builder or host — the catalog points at upstream images by digest

### Three of those, at length, because they are the first questions an AWX user asks

Declared, these are choices. Discovered, they are disappointments — so they are written down
here rather than found out on day three.

**Dynamic inventory.** krow takes an inventory as a file: INI, up to 64 KiB, pasted on a screen or
declared as an `Inventory` resource. AWX has inventory sources — EC2, Azure, vSphere,
Satellite — plus group_vars, smart inventories and fact caching.

This is not a missing feature, it is an architectural fork, and the fork is worth understanding
before you choose. krow resolves the declared hosts **at apply time** and writes their addresses
into the job's NetworkPolicy, which is what makes "this job may open SSH to exactly these
machines and nothing else" true rather than aspirational — on an instance that emits policies, and
that is a switch (`--job-network-policies`) which is **off by default**, because a NetworkPolicy
does nothing at all on a cluster whose CNI does not implement one. While it is off the host list is
still resolved and still recorded; it just constrains nothing, and every screen showing an egress
mode says so. An inventory plugin computes its host
list **inside the pod, at run time** — so the plugin could not reach the cloud API to ask, and
SSH would be open to none of the hosts it discovered. The two cannot both hold.

So the choice is: a narrow, provable egress policy, or a host list computed at run time. krow
takes the first. If you manage more than a few dozen machines and your inventory is generated,
generate it into a git repository as an `Inventory` resource — the file is then reviewable,
which the API call never was.

**The receptor mesh.** AWX exists in its current shape because operational networks are
segmented: a DMZ, a remote site, a bastion. krow reaches what the cluster reaches, and Kubernetes
has no answer to "run this playbook from site B's jump host". If your fleet is only reachable
through hops, this is not the tool — and a mesh is not something that gets added later, because
it is a second execution substrate beside the one this product exists to delegate to.

**Workflows.** No DAG, no approval nodes, no "on failure, run this other job". This is the single
most common reason a mature AWX installation cannot move, and the refusal is not laziness: a
graph with an approval node is state on the critical path of an execution, which is the one thing
this design forbids — the product would have to be alive and healthy for step two to follow step
one, and then "switch krow off and everything keeps running" stops being true.

Kubernetes has a good answer already, and it is not this product: **[Argo
Workflows](https://argoproj.github.io/workflows/)**. Use it for the graph and krow for the leaves
if you want both, or use Argo Workflows alone if the graph is the point.

## Who owns a job

One rule, so a change never ends up in two places:

- **A job, repository or inventory declared in git** (a custom resource, applied by Argo CD or
  `kubectl`) carries a **managed by Git** badge and is read-only on the screens. Its form can be read and
  it can be run, but its fields, schedule and suspension cannot be changed and it cannot be deleted there.
  The server refuses those writes, because the next reconcile would silently undo them. Change it in git.
- **Anything created on a screen stays editable there**, for as long as it exists.

Running is allowed either way: a run changes nothing git says.

There is no exception: the screens never write a custom resource. (`--crd-authoring` used to let them,
and was removed, because a screen and a GitOps controller both writing one object is a fight krow could
not detect.)

## State of the repo

- **Compiler**: a definition becomes a `CronJob` or a `Job`; images digest-pinned, pods non-root,
  read-only, without a token.
- **Archive**: every terminated pod becomes a run with its output, in SQLite and zstd day shards,
  whether krow is running or not when the job does.
- **Runtimes** from YAML descriptors in `catalog/`, Ansible included end to end: inventories with
  their host keys, vault password, `--limit`/`--tags`/`--check`, a per-host `PLAY RECAP`.
- **Library**: repositories, credentials (Secrets krow writes and never reads back), inventories.
- **Git triggers** from GitHub, GitLab and Bitbucket, signed; krow never calls a forge.
- **Actions runners**: ARC runs them, krow archives their pods.
- **Access**: local accounts and OpenID Connect single sign-on, with roles.
- **GitOps**: `Project` and `Inventory` custom resources, read-only on the screens.
- **Helm chart**, and a demo mode against an in-process fake cluster.

Roadmap, rejected designs and how each of these got here: [docs/STATE.md](docs/STATE.md).

The design documents are at **[docs/step0/](docs/step0/README.md)**: the model, the boundary
interfaces, the storage schema, the RBAC, one fully generated manifest, and the failure-mode
analysis — including the
[contradictions and gray areas](docs/step0/README.md#contradictions-and-gray-areas), which
are the decisions that are still genuinely open.

Contributing: [CONTRIBUTING.md](CONTRIBUTING.md). What "done" means:
[DEFINITION_OF_DONE.md](DEFINITION_OF_DONE.md). Reporting a vulnerability:
[SECURITY.md](SECURITY.md).

```
cmd/krow/                  the binary and the composition root
internal/archive/          execution archive — SHARED with KubeCron
internal/kube/             client bootstrap — SHARED
internal/sqlitex/          DSN, pragmas, migrations — SHARED
internal/krow/             model, catalog, store, emit, apply, ui — krow only
internal/krow/watch/       the archiving watcher: terminated pods become history
internal/krow/demo/        generated data, and the fake kubelet the watcher observes
internal/krow/fakecluster/ the in-process Kubernetes demo mode runs against
schema/                    SQL migrations, embedded in the binary
catalog/                   runtime descriptors: data, not code
deploy/helm/krow/          the chart — two namespaces, RBAC, PVC
deploy/rbac.yaml           the minimal RBAC, one page
examples/generated/        a complete emitted CronJob
```

## Deploying it

```sh
helm upgrade --install krow deploy/helm/krow -n krow --create-namespace
```

One Deployment, one Service, one PVC and the RBAC. No database server, no Redis, no
scheduler — Kubernetes already provides the last two.

**Reaching the UI is equivalent to running code in the cluster**, so the chart refuses
to render an Ingress unless something is authenticating: krow's own accounts
(`auth.enabled`), an authentication middleware annotated in front of it, or an explicit
statement that it is handled elsewhere. See
[deploy/helm/krow/README.md](deploy/helm/krow/README.md).

## Stack

Go 1.27 · `net/http`, no third-party router · client-go with informers · SQLite via
`modernc.org/sqlite` (pure Go, required by the distroless image) · a-h/templ + HTMX ·
`robfig/cron/v3` for computing next-run times only, **never for triggering**.

The runtime catalog ships **Ansible 2.21 and 2.22**, Python 3.12, 3.14 and 3.15, Node.js 22, 24 and
26, Java 21 and 25, Go 1.26 and 1.27, Ruby 3.4, PHP 8.4 and 8.6, and Bash 5.2 and 5.3 — every image
pinned by digest. Adding one is a YAML file in `catalog/`, never a code change.

One operational constraint worth knowing before you deploy: **`--data-dir` must be local or
block storage.** SQLite's WAL index is a shared memory mapping, which an NFS or SMB volume
cannot provide — and `modernc.org/sqlite` faults rather than returning an error, so the
process dies before it can tell you why. This is also why demo mode keeps its database in the
temporary directory rather than the working tree.

## Licence

[Apache-2.0](LICENSE). Permissive, and chosen over MIT for the explicit patent grant — the thing an
enterprise legal review asks about before an infrastructure tool goes anywhere near a cluster. It is
also what Kubernetes, Helm and Argo use, so krow carries no obligation its own dependencies do not.

You may run it, modify it and redistribute it, including commercially. Keep the notice, state what you
changed, and there is no warranty.
