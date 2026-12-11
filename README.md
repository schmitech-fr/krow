# krow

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

Implemented and running: the archive (SQLite + zstd day shards), the definition store, the
declarative runtime catalog, the library (repositories and credentials), the UI and the
authoring form, **the manifest emitter**, the apply path, **the archiving watcher**, and demo
mode with its in-process fake cluster.

The loop is closed: a pod terminates, the watcher notices, and the run appears in the history.
It observes rather than tracks — an occurrence of a CronJob applied months ago by a krow that
has since restarted is archived exactly like one launched a second ago, because from the
watcher's side they are indistinguishable. There is no work queue and no attempt counter: a
failed write is retried by the informer's next resync, and the archive upserts on the pod UID
so a duplicate delivery is a no-op.

Output is captured too: one section per container, init containers first, compressed into the
day's shard. What happened to that capture is recorded separately from what happened to the run,
because they fail independently — a pod collected by the TTL controller before its logs could be
read is `missing` (nobody can recover it), while a read that broke is `failed` (an operator can).
Conflating the two would leave the archive unable to say which it was.

Ansible works end to end as of 2026-08-01. An SSH credential and an inventory are picked from the
library, and krow projects the key, points `ansible-playbook` at it, gives host key checking a
`known_hosts` to check against and passes the vault password — none of which the author configures,
because the runtime descriptor declares all of it. `--limit`, `--tags` and `--check` are options on the
definition, and the ones marked promptable can be changed for a single run from the Run screen
without touching the definition. After a run, the `PLAY RECAP` is a per-host table above the log —
and when no recap was printed, the page says so rather than showing a table of zeros.

**Host keys belong to the thing that knows the host, and that is not the credential.** Since
2026-08-10 an inventory is a registered object holding the host list *and* the `known_hosts` for it,
and a repository holds the forge's key for the URL it clones from. A credential holds neither — it is
a key, a username and nothing else.

That reshuffle is the fix for the one failure this product has been bitten by twice. A `known_hosts`
is looked up by the string ssh **connects** to, so an entry keyed on an inventory alias is read by
nobody: every fingerprint in the file correct, every host failing. It was unanswerable from inside the
product, because the file lived in a Secret and krow never reads one back — no screen could say a
stored file was wrong.

A host key was never secret. Every client is handed one on connect. So it lives in a ConfigMap now,
and three things follow. **Scan hosts** takes no host list — it reads the object's own targets, so
nobody types the address twice and it cannot be typed differently the second time. Coverage is
*computed* rather than recorded, so the screens name the exact machine nothing speaks for instead of
abstaining when they cannot tell. And krow can show you the file it wrote.

The scan itself connects, takes the key offered and abandons the handshake before authenticating,
then shows the fingerprints to compare before anything is stored. That last step is not decoration —
a scan trusts whatever answered the address, exactly as `ssh-keyscan` at a terminal does, and
comparing the fingerprint against what the host's owner published is the only part that verifies
anything. What krow adds is that it happens once, visibly, and correctly keyed.

**A git event can run a job, and since 2026-08-06 it can run the commit it carried.** A definition
declares which forge events and which branches or tags it accepts — GitHub's own hook settings cannot
filter by branch at all, so "only on main" was previously not expressible anywhere — and optionally that
it runs the commit the delivery brought rather than its own pinned revision. That last one is off by
default and the default is the argument: with it on, whoever can push to that repository chooses the code
the job runs, which is what CI *is* and is the opposite of every other guarantee here, so it is a
per-definition decision that shows on the page. The commit that ran is recorded on the run; the
definition's spec hash does not move, because a push is not an edit. See
[docs/GIT-SETUP.md](docs/GIT-SETUP.md) for the ten-minute setup, and
[docs/TRIGGERS.md](docs/TRIGGERS.md) for the field-by-field reference and a GitHub Actions workflow
to copy.

**Three forges, one direction.** GitHub, GitLab and Bitbucket each have their own endpoint —
`POST /hooks/{github,gitlab,bitbucket}/<job>` — and each proves a delivery in its own way: the first
and last sign the body and disagree only about the header name, GitLab sends the secret itself. The
per-definition secret is derived from the engine as well, so reading one plaintext GitLab header buys
nothing on the signed routes. There is no second direction, and that is the thing worth saying plainly:
**krow makes no outbound request to a forge at all.** It receives signed deliveries; it never calls one.

That is a subtraction rather than a limitation. A definition could only pin a commit, so something had
to turn a branch into one — and for a while that was three API clients, a registry of connections, a
screen to configure them, a token per forge and a poller. `git fetch origin "$KROW_GIT_REVISION"`
accepts a branch name, so the clone container resolves it instead, on **every** occurrence including
the scheduled ones krow is not running for: the pod is the only component present at all of them. A
repository therefore says whether it pins a commit or follows a branch, and the archive gets stronger
rather than vaguer for it — the clone container prints the commit it actually checked out, the
archiving watcher reads that line out of the bytes already streaming to the day shard, and a run now
records what Kubernetes did rather than what krow intended. Gone with the subsystem: polling of any
kind, the per-forge token, and the `/git` screen.

**Actions runners are ARC's job; their history is krow's.** krow used to launch a self-hosted runner
per queued workflow job, and that is removed. Registering a runner needs a registration token, minting
one needs a GitHub App, and signing an App's JWT cannot be delegated to the kubelet the way a
`secretKeyRef` can — so krow was reading a secret value and calling a forge on the critical path of a
queued job, the one stated exception to the invariant everything else here is built on. [Actions Runner
Controller](https://github.com/actions/actions-runner-controller) does the job better anyway:
scale-to-zero, warm pools, runner groups, all of which krow refused on principle.

What ARC has no answer for is memory. An ephemeral runner pod is created for one workflow job and
deleted when it ends, taking its logs, its exit code and the fact that it existed with it. So krow
**observes** the namespace ARC runs them in: the archiving watcher catches those pods on their way out,
and the admin-only **Runner pods** view of Executions (`/executions?source=runners`) is the only place
those rows are readable — each
row linking to the Actions list of the repository it ran for, because what krow keeps is the record
and what the forge keeps is everything else. The
chart's `arc.*` values are the containment around that namespace — PodSecurity `baseline`, no ingress,
egress to the internet minus RFC1918, a quota — and the race the watcher can lose is stated on the
screen rather than papered over.

ARC installed elsewhere and watched from here is the default and stays first-class. The chart can
also install ARC's controller — a cluster singleton — from GitHub's chart, vendored unpacked under
`deploy/helm/krow/charts/` behind `arcController.install`, **off** by default. The runner scale sets,
one per repository, are installed with GitHub's own chart into the confined namespace. See
[docs/RUNNERS.md](docs/RUNNERS.md).

krow is **not** a self-hosted Actions runner and does not execute workflow YAML. What a trigger gets you
instead is a job whose image is digest-pinned, whose parameters are validated, whose credentials are
Secrets krow created, and whose every run is archived.

Two doors were added beside the screens. **Single sign-on** (OpenID Connect, authorization-code flow
with PKCE) maps directory groups to roles at every sign-in; local accounts stay available unless you
turn them off, because the bootstrap administrator is the way back in when the provider is not.
And two **custom resources**, so the library can be driven from git: Argo CD applies a `Project` or
an `Inventory`, krow stores it and keeps it in step, and the screens show it read-only with a GitOps
badge. The chart can render them from its own values (`projects:` and `inventories:`).

Job templates are authored on the screen only. A `Definition` custom resource existed until
2026-11-17 and was removed, with the `Runtime` one: a template is the thing people tune, and a screen
that could not save it was the most common complaint. Runtimes come from the chart's catalogue.

`Inventory` is the fleet a play runs against: the host list *and* the `known_hosts` that verifies it,
in one object. Both halves are declarable because neither is confidential — a host key is public by
construction, since every client is handed one on connect.

`Project` is a git repository a definition clones from, and it is what closes the loop. The authoring
form offers no free-text clone URL at all — the URL a job clones comes from a library row and never
from a request body — and that rule, which is the right one, is what used to make the gap total: a
`Definition` naming `projectRef: infra` was refused in a cluster where nothing could create `infra`,
with the remedy being "open the web UI". Its `credentialRef` is a *name*, exactly as on a definition;
the Secret behind it is derived and has no property in any schema krow ships.

All four are read-only, and that is the position rather than caution: something else owns the spec,
krow owns nothing but the status, and its Role holds no write verb on any of them — so a compromised
krow cannot author a job at all. A `Runtime` still cannot shadow a catalogue file.

Next, in order:

1. **Sparse checkout** on a git source, derived from the path the definition already declares. On a
   monorepo that is the difference between cloning two gigabytes and cloning a few megabytes.
2. **Terraform / OpenTofu** as a runtime. Variables reach it as `TF_VAR_*`, and a *secret* variable
   is a credential from the library projected as a `secretKeyRef` the kubelet resolves — so the value
   never passes through krow, during `plan` and `apply` alike. Two constraints come with it and both
   are deliberate: the state backend must be **remote and declared**, because two runs of one
   definition sharing local state would destroy each other's world; and there is no plan-then-approve
   button, because a pending approval is state on the path of a running job. Either `apply
   -auto-approve` on a schedule, or plan and apply as two definitions where a person pressing Run
   *is* the approval. Note that Terraform writes sensitive variables into its state in clear: krow's
   guarantee holds because krow never holds the state, and your backend now does.
3. **The supply chain**: SBOM, provenance, a cosign signature, and the chart published as OCI.
   Pinning Galaxy collections was its precondition — signing an image whose effective content is
   downloaded at every run is a signature that means less than it looks.

`Project` was the first item on this list and shipped on 2026-09-07. The CRDs live in
`deploy/helm/krow/crds/`, which Helm installs on a first install and **never upgrades** — so an
existing cluster needs `kubectl apply -f deploy/helm/krow/crds/krow.dev_projects.yaml` by hand.

There will be no `Credential` custom resource, and that is a decision rather than a gap. A
credential *is* a Secret krow created, whose name is derived and never submitted. Such an object
would either name a Secret — which krow derives and never accepts from a submission — or carry a
value, which krow never stores or reads. GitOps over credentials belongs to External Secrets or
Sealed Secrets, beside krow.

Job observation for pods that never start, and the informer-derived status on each definition,
both shipped on 2026-07-29/30.

Further out, and gated on one trigger rather than scheduled: **Postgres** as an alternative to
SQLite, with **Redis/Valkey** behind it for the login throttle alone. The trigger is wanting a
second replica — not job volume, which never reaches the database, because a definition krow
compiled runs whether or not krow is alive. Note that Postgres does not remove the PersistentVolume:
that exists for the compressed log shards, not for `meta.db`. `docs/DESIGN.md` carries the full reasoning
and the two things that would have to be true first.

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

Go 1.26 · `net/http`, no third-party router · client-go with informers · SQLite via
`modernc.org/sqlite` (pure Go, required by the distroless image) · a-h/templ + HTMX ·
`robfig/cron/v3` for computing next-run times only, **never for triggering**.

The runtime catalog ships **Ansible 2.21**, Python 3.12 and 3.14, Node.js 22 and 24, Java 21 and
25, Go 1.26, Ruby 3.4, PHP 8.4, and Bash 5.2 and 5.3 — every image pinned by digest. Adding one is
a YAML file in `catalog/`, never a code change.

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
