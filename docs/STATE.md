# Current state, roadmap and design notes

A code comment citing "Current state" in docs/DESIGN.md means this file. Written over time: where a dated
paragraph and the code disagree, the code wins.

> **2026-11-17: job templates are screen-only.** The `Definition` and `Runtime` CRDs, their reconcilers
> and their grants were removed; migration `0033` handed every CR-declared template to the screen,
> keeping its id and so its history, schedule and CronJob. `Project` and `Inventory` remain, read-only
> on the screens with a GitOps badge, and the chart can declare them (`projects:`, `inventories:`).
> Paragraphs below that describe the Definition or Runtime door are history. Next on this line:
> credentials declared by reference to a Secret the operator creates — after a security review.

> **2026-11-24: the pipeline view.** A run's page draws its containers as tiles, then the main step's stages —
> a playbook's plays, `serial` batches merged, or a script's `::group::` sections — and the tasks of the one
> opened as a list (`ui/pipeline.go`), from the pod's container statuses archived in `execution_step` and
> from the descriptor's `spec.logs.tasks`. A tile filters the output below rather than opening a copy of it.
> A failed run opens on the tile where it stopped, and a row of hosts shows one host's lines across every task
> (2026-11-25) — both read from the tiles and the hint, so a later runtime's descriptor (Terraform) and an
> observed runner's pod get them with no code of their own.
> Proposed, not built, and kept for the Cairn cluster once ARC runs there: GitHub Actions runs read-only in the same view —
> runs, jobs, steps and logs through the REST API with a fine-grained token (Actions: read, Metadata: read),
> beside the ARC runners krow already archives. That is the product's first outbound request to a forge, so
> it is a decision before it is code. **Out of scope, and staying out: a DAG of jobs (`needs`).** It needs
> something that waits for one Job to end and then creates the next — a controller with state on the path of
> a running job, which the gate refuses for krow itself. The answer is to emit for an engine that owns that
> state (Argo Workflows' `dag`), never to grow one here.

Working: the model, the store, the runtime catalog, the library — **two screens now, Repositories
and Credentials, at `/repositories/*` and `/credentials/*`; there is no "Library" screen or route**,
and **both are editable in place** since 2026-08-04 — a repository's URL, branch, paths and
credential, and what a credential says about itself, are corrected rather than
forgotten-and-re-registered, which used to take the name with it — see the invariant table for the
three fields no edit can reach.

**Inventories are the third library screen, at `/inventories/*`, since 2026-08-10**, and that change
reshaped credentials with it. A credential is four types now — `ssh`, `generic`, `git-token`,
`vault-password` — and carries **no host key at all**: the two SSH types merged, and host key
verification moved to the objects that know which host is contacted. An inventory holds the host list
*and* the `known_hosts` for it, in one ConfigMap; a repository holds the forge's key for the URL it
clones from. Both are scanned rather than pasted, and **the scan asks for no hosts** — it reads them
from the object, which is what makes every entry correctly keyed by construction. Because neither file
is a Secret any more, krow reads both back: coverage is computed rather than recorded, the screens say
precisely which machine is not covered, and the "abstain when you cannot tell" apparatus is gone. See
the two known_hosts entries under *Gotchas* for how this was arrived at, and migration `0017` for what
an upgrade owes — **every converted inventory needs one scan**
— the UI and authoring form (one column, the same shape as the definition page),
the **overview screen**, live filters on Activity (name, outcome, runtime) and on Definitions
(name, runtime) — applied as you type, with the URL still the screen, so a filtered view stays
bookmarkable and paging keeps carrying the filter — the manifest emitter, the
apply path, the archive (SQLite + zstd day shards), **the archiving watcher** and its health
reporting (bounded concurrent capture, per-pod single-flight), **log and metadata retention**
(one CronJob the chart installs), **accounts, roles and per-organisation scoping**, the GitHub
ref resolver — no longer a button, since 2026-08-03: a git-sourced job picks a repository from the
library and nothing else, so the clone URL comes from that row and the commit comes from resolving
the branch it follows, with a revision box kept for the installs that have no forge to ask — and the
GitHub webhook, the **live view** (SSE with exactly-once lines across reconnects),
the **derived status** on the definition page (CronJob missing/drifted, foreign field manager,
referenced Secrets gone — "could not check" never renders as clean), the **Ansible inventory**
(a library object, mounted as a ConfigMap carrying the host list and its host keys, `-i` and
`UserKnownHostsFile` from two contributions the descriptor declares, SSH opened to the resolved
hosts), `/metrics`, and demo mode with the fake cluster — which re-applies every definition at
startup, so the derived status is green over real objects.

**There is no Git screen and no forge connection**, and the absence is deliberate as of 2026-09-03.
A definition could only pin a commit, so something had to turn a branch into one: that was three API
clients, a registry of connections, a screen to configure them, a token per forge and a poller. All of
it is gone, replaced by a line that was already there — `git fetch origin "$KROW_GIT_REVISION"` accepts
a branch name, so the clone container resolves the branch tip on every occurrence, *including* a
scheduled one where krow is not running and could not have resolved anything. The only component
present at every occurrence is the pod, so the pod is what resolves.

What the archive loses there it gets back stronger: the clone container prints the commit it checked
out and the archiving watcher reads that line out of the bytes already streaming to the day shard, so
the archive records what Kubernetes did rather than what krow intended.

**krow therefore makes no outbound request to a forge at all.** It receives signed deliveries on
`/hooks/{github,gitlab,bitbucket}/{definition}` and never calls one — which is worth stating because
it is the property that removed a whole class of question: no token to store, no API root to validate
against SSRF, no rate limit to budget, and no poller to explain.

**Reading a repository is a Job, since 2026-11-19 (v0.3.3).** The inventory screens show what a
repository's `host_vars` and `group_vars` define for each machine, which needs the repository's
content — and the rule above stays whole. krow emits a sync Job, AWX's project update the Kubernetes
way: the clone container every git job has fetches the repository with its credential, then krow's
own image (`-repo-vars`) reads the vars files, drops vault values, and writes one ConfigMap,
`krow-repo-vars-<repository>`. **The Job writes, krow reads**: krow still makes no request to a forge
and still never reads a Secret. The Job is the only emitted pod with a token, for a ServiceAccount that
may only create, get and patch ConfigMaps in the jobs namespace. It starts on a repository save, on a
`Project` resource changing revision, and on the repository's Sync button — never on a timer: a branch
moves without krow hearing of it, and the button is how a person says it is worth looking again.
Switched off, no job notices; the screens lose a view of the repository's variables.

**Runners are ARC's job, not krow's, since 2026-09-04.** krow used to answer a queued `workflow_job` by
minting a registration token from a GitHub App and launching one ephemeral runner Job. That put krow on
the critical path of a running job and made it read a secret value — the single concession this codebase
made to its own central invariant. It is delegated to the Actions Runner Controller now, which is better
at it in every direction krow refused to go (scale-to-zero, warm pools, `container:`/`services:` support,
org-level runner groups). What ARC does not keep is history: it deletes an ephemeral runner pod when it
finishes, so its logs go with it. That is what krow supplies — `--arc-namespace` points the archiving
watcher at ARC's namespace, every pod that terminates there becomes an archive row under
`SourceKindObserved`, and the admin-only **Runners** screen at `/runners` is that history (since 2026-11-11: the *Runner pods* view of Activity, `/activity?source=runners`; the vendored scale-set subcharts were removed and only the controller remains). krow launches
nothing there and holds no grant to: `list`/`watch` on pods, `get` on pods/log, and nothing else.

**Each row links to where its run can be read at the forge, and that is the whole of what the screen
tries to be.** An observed row has no definition, no parameters and no owner, so krow can say a runner
ran, how long it took and how it ended — and nothing about *what*. The forge knows the rest, keeps it
under its own retention and renders it better than a second viewer here would, so the useful thing to
hold is the way back rather than a copy. The link is the repository's Actions list, from
`-arc-repositories` — configuration the chart derives from each scale set's own `githubConfigUrl`, so
krow reads nothing from the cluster for it. Recorded on the row at capture time rather than derived at
render time, because a URL computed from today's values is not a fact about a run from March.

**A log viewer for runner output was refused** on 2026-09-05, and still is: what a step prints goes to
GitHub and not to the pod. The *steps themselves* are in the pod's log, contrary to what this file said then:
the runner image already sets `ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT`, and that diagnostic log names each step
and its result. Since 2026-12-23 a runner's page draws them (`watch.RunnerStepsParser`), live and archived.
A `workflow_job` webhook (sent when the job starts and when it ends, not per step) and the REST API (a token
and outbound requests) were the alternatives.

The overview has one rule worth knowing before editing it: **a figure that cannot be computed
is never rendered as a number.** No runs in the window means "—" and not 100%; an `Unknown`
execution is its own colour and never folded into failures; a quiet bucket is a drawn column
and not a gap; and the whole page is qualified by the archiving state at the top, because
every number on it is downstream of that component. `internal/krow/ui/dashboard_test.go`
asserts each of those, and they are the cases where a dashboard is *true and misleading* —
which is the failure mode a screen full of aggregates has and a table does not.

Shipped 2026-08-01, all of READY_2_PROD: **runtime contributions** (the descriptor declares the
conditional half of the command line, and `inventoryArgs` desugars into one), the **machine
credential wired end to end** with `known_hosts` required where host key checking is on, the
**`vault-password` credential**, **operating options with prompt-on-launch** (`--limit`, `--tags`,
`--check` and the rest, frozen in the definition or asked for at launch), the **PLAY RECAP parsed
into a per-host table** at archiving time, **pinned Galaxy collections with the resolved set
archived**, the **non-goals written into the README**, the **`Definition` CRD** with its reconciler,
and **OIDC single sign-on**.

Also 2026-08-01: the **`Runtime` CRD**. The catalogue was always data — `catalog/*.yaml`, mounted as
a ConfigMap — and `model.RuntimeDescriptor` has carried `apiVersion` and `kind` from the first commit
"so a descriptor can be applied as a CR unchanged the day the catalog moves into the cluster".

**That last part did not come true, and this paragraph used to claim it had.** A catalog file is *not*
applicable as a CR: `kubectl apply -f catalog/python-3.14.yaml` is refused by the apiserver with
`unknown field "metadata.displayName"` and four more like it. Kubernetes owns `metadata` and rejects
properties a structural schema cannot declare, so the five identity fields the files keep there —
`displayName`, `language`, `version`, `icon`, `color` — have no home in a CR's metadata. **In a CR they
live under `spec`**, which is what the CRD schema declares and what `crd.RuntimeFromUnstructured`
bridges with a second decode into the same struct the loader parses into; the reasoning is written out
at that function. So the *decoding* promise held and the *copy-paste* one never could. Found on
2026-08-04 by applying a shipped file to a real cluster, which is the only way it was ever going to be
found. Three more things worth knowing before touching it:

- **A file always beats a CR of the same name.** Not a preference: a CR that could shadow
  `python-3.14` would silently repoint every definition already using that name at another image.
  The reconciler refuses the CR and says so in `.status.message`; `Loader.Get` and `Loader.List`
  resolve the same way so the screen cannot disagree with the emitter.
- **Same validator, no second door.** `catalog.Validate` runs over a CR exactly as over a file. An
  OpenAPI schema can say a field is a string; it cannot say that `argsTemplate` parses against the
  closed variable set or that `injectEnv` does not collide with `env` — which are the mistakes that
  produce a manifest the apiserver accepts and a job that does the wrong thing.
- **The catalogue is replaced wholesale on every event**, rebuilt from the informer's cache, which is
  what makes a delete need no bookkeeping and a half-failed pass leave the previous catalogue intact.

One consequence to know before anyone edits a live runtime: **changing a descriptor does not rewrite
the manifests already in the cluster.** The argv and the digest are rendered at apply time and baked
into the CronJob, which is what "emitted manifests are pure and reproducible" means. A CR-managed
definition picks the change up within one resync, because `Reconcile` calls `Apply` on every pass; a
definition authored on the screen keeps its manifest until somebody saves it again. Same behaviour as
the file catalogue has always had, now easier to trip over because editing a runtime no longer needs
a restart.

`RuntimeReconciler.Prime` runs one LIST before the definition reconciler starts, because a definition
naming a CR-supplied runtime would otherwise be refused with "unknown runtime" on every restart and
heal ten minutes later — a self-healing wrong answer, which is the worst kind.

And a CRD stores in **etcd, not on the PV**. Moving the catalogue into the cluster does not move it
onto krow's volume and does not remove that volume, which exists for the zstd log shards and
`meta.db`.

**`Project` (git repositories) is a CR as of 2026-09-07**, which closes the loop: the reconciler, the
CRD, and publishing under `--crd-authoring` like the other three. It was overdue for a reason sharper
than "pure data, no secret". Since 2026-08-03 a git-sourced definition takes its clone URL from a
library row and from nowhere else — there is no free-text URL on any form and none in the CRD — so a
`Definition` CR naming `projectRef: infra` was *refused* in a cluster where nothing could create
`infra`, and the remedy was "open the web UI", which is the sentence a GitOps installation exists to
never have to read. `ProjectReconciler.Prime` therefore runs before the definition reconciler, for the
same ordering reason as `Runtime` and `Inventory` and one degree sharper: started the other way round,
every restart would begin by rejecting every git-sourced job and healing ten minutes later.

> **2026-11-11: reversed.** `--crd-authoring` was removed (issue #52): the screens no longer write custom
> resources, the chart grants only read verbs on the four kinds, and the flag is refused at startup. The
> paragraphs below about publishing are the record of what existed and why; the code no longer does it.

**All four kinds travel both ways now**, and the inventory half is a deliberate reversal. The chart's
Role used to argue that a screen must not publish an inventory — *"a fleet list that is declared in git
and also editable on a form is two owners for one object, and an Argo sync silently reverting an edit
every ten minutes is a worse failure than not having the button."* The failure is real; the door blamed
for it was the wrong one. Two owners is what happens when a screen-authored **row** and a git-authored
**object** describe one fleet under one name, which is what the reconcilers refuse by name and always
have. Publishing produces the opposite state: the object is written first and the row carries its
marker, so there is one object, one row, one owner. What the exclusion actually cost was the point of
the flag — `kubectl get` described the jobs somebody had authored and neither the repository each
clones from nor the fleet each runs against, so a `Definition` exported to git named two objects
nothing in the cluster could produce and applying it to a second krow refused it. Half an export, with
nothing saying so.

The upgrade owes one command. `crds/` is installed on first install and **never upgraded by helm**, so
an existing cluster needs `kubectl apply -f deploy/helm/krow/crds/krow.dev_projects.yaml` — and until
it is applied krow logs that it cannot watch the resource and carries on, because an instance whose
repositories were all registered on the screen is a working instance.

**`Credential` is closed, permanently**, and the fourth kind landing is what makes that worth
restating rather than assuming. A credential *is* a Secret krow created, whose name is derived and
never submitted. A `Credential` CR would either name a Secret — which `TestTheCRDCannotNameASecret`
exists to prevent — or carry a value, which krow never stores or reads. GitOps over credentials
belongs to External Secrets or Sealed Secrets, beside krow.

> **Since 2026-11-19 (v0.3.2) releases are cut**, and the last one is v0.6.0: each tag has an image tagged the
> same and a chart whose `appVersion` names it. The paragraphs below are the history of getting there.

**No *versioned* image and no release yet, and the release is now prepared but not cut.** This
paragraph used to say that `docker.yml` had never run and there was no krow image anywhere, and it was
wrong in the direction that matters. `docker.yml` triggers on **every push to `main`** as well as on a
tag; `push: true` is unconditional; and `type=ref,event=branch` means each merge rebuilds and pushes
`ghcr.io/schmitech-fr/krow:main` — which `ci.yml` calls "the tag the cluster actually deploys", and
which the workflow's own comment counts at 26 pushes in the 30 days to 2026-09-06. So something does
leave this repository on every merge, and it is a **mutable** tag that a cluster pulls.

**Since 2026-11-13 it no longer does so by itself.** The account has no Actions budget, so
`docker.yml` runs on a release tag or when started by hand. A merge to `main` no longer rebuilds
`:main`. Starting the workflow on `main` does, and the branch name tags the image as before.

What does not exist is the immutable half: no `v*` tag, therefore no `1.2.3`/`v1.2.3`/`1.2`/`1`/`latest`,
no GitHub release, and no chart tarball attached to one. Everything the tag needs is in place as of
2026-08-09, and the remaining step is deliberately a person's:

- **LICENSE is Apache-2.0**, the canonical text with the copyright filled in. Permissive, chosen over
  MIT for the explicit patent grant that an enterprise legal review asks about, and what Kubernetes,
  Helm and Argo use — so krow carries no obligation its own dependencies do not. Stated in the README
  and annotated on the chart, because a chart is redistributed on its own and a reader holding only
  the tarball has no other way to know.
- **The CHANGELOG's top section is `## 0.1.0`**, which is what the `guard` job compares against the
  tag, and `appVersion: "v0.1.0"` already matched. Both checks were replayed locally against a
  hypothetical `v0.1.0` and pass.
- **What is left is `git tag v0.1.0 && git push --tags`**, and it is left because that single act
  publishes the *versioned* images to ghcr.io — including `latest`, which nothing else writes — and
  creates a public GitHub release. A first publication does not come back.

The release notes are the short top section of `CHANGELOG.md`; the development record moved to
`docs/archive/` on 2026-11-06.

The tag is now the whole release: `docker.yml` builds the image, pushes it under both spellings of
the version (`1.2.3` and `v1.2.3` — semver strips the `v`, the chart's appVersion keeps it) plus
`1.2`, `1` and `latest`, and creates the GitHub release with the chart attached and the CHANGELOG's
top section as the notes. A `guard` job refuses the tag unless `appVersion` and that heading both
name it, because a chart pointing at an unpushed image and a release page saying "Unreleased" are
both invisible once the tag exists. Procedure in CONTRIBUTING.md.

Next, in order, decided 2026-08-02:

1. ~~**`Project` as the third CR** — the git repositories.~~ **Done 2026-09-07**, and the two things it
   cost that "pure data, no secret, same mechanism as `Runtime`" did not predict. It is not the same
   mechanism: a `Runtime` is a value and its catalogue is replaced wholesale, while a repository is a
   row with an identity that definitions record as their provenance, so it needed the per-object shape
   `Definition` and `Inventory` have — reconciler, marker, collision refusal. And the marker had
   nowhere to live: `project` and `inventory` both lacked the `managed_by` column, which turned out to
   have been silently breaking the *existing* Inventory reconciler since the day it shipped. See the
   gotcha. The publishing half went in at the same time and for the reason the note below already gave.
2. **`sparseCheckout` on `GitSource`**, derived from the `path` the definition already declares. On a
   monorepo that is two gigabytes down to a few megabytes — and it is the right answer to clone cost,
   where a local cache is the wrong one: a cache is state on the critical path of a running job, and
   a shared PVC for it means RWO, one node, and jobs Pending that present as timeouts.
3. **Terraform / OpenTofu as a runtime.** Scoped below, because it is the one runtime that is not
   just a YAML file — and the part that sounds hardest, secret variables, is already built.
4. ~~**GitLab** as the second forge.~~ **Done 2026-08-15**, and Bitbucket with it. What it cost that
   the plan did not predict: the three forges share one receiver core rather than three, because the
   fork, deletion and full-SHA refusals are what stand between an outside contributor and a machine
   SSH key, and three copies would be three chances to drift. What it cost that nobody predicted at
   all is that the *outbound* half of all three was deleted three weeks later (2026-09-03) — the
   clone container resolves a branch better than an API client could, because it is present at every
   occurrence and krow is not. The receiver core is what survived, and it is the half that was worth
   building.
5. **The supply chain** (SBOM, provenance, cosign signature, chart as OCI) — which the Galaxy pin was
   a precondition for, since signing an image whose effective content is not in the image is a
   signature that means less than it looks. Deferred 2026-08-02 in favour of publishing at all.

The note that shaped item 1, written when the screens learnt to *write* custom resources
(`--crd-authoring`, 2026-08-03): `Project` as a CR was unchanged in shape but had gained a second half.
The repository picker on the authoring form is the only way to choose a git source — there is no
free-text URL — so a `Project` CR is what lets a `Definition` CR reference a repository that was never
registered through a screen. And whatever was built there needed a publishing path from the
Repositories screen too, or the two doors would disagree: definitions and runtimes both went out as
objects and repositories would not. **Both halves shipped together on 2026-09-07**, and the second one
took `Inventory` with it — the same disagreement, one kind further along, and the only one nobody had
written down.

The reversal itself is worth knowing before touching `internal/krow/crd`: the package header still
opens with "the CR is an input, not a second store", and that is **true by default and false under
`--crd-authoring`**. The three things that keep the second case safe are written at the top of
`publish.go`; the one they cannot solve is a GitOps controller owning the object, which is a warning
on every affected form and not something krow tries to detect.

A **`kind` job in CI** — install the chart, apply a CR — is worth more than its place in that list
suggests. Four real bugs were found on 2026-08-01/02 and none by the test suite: three by deploying
and one by auditing. The suite is good at what it covers; the uncovered edges are real persistence,
real rendering and pathological input, and that job is what would reach two of them.

**Terraform / OpenTofu (roadmap item 3) — wanted, and it is not another Ansible.** Ansible was the proof
that adding a runtime is a YAML file; this one will not be, and the reasons are worth settling before
anyone starts. *State*: Terraform has some, the razor forbids it on the path of a running job, so the
only shape that holds is a remote backend the definition declares and a **refusal of local state at
validation** — two runs of one definition would otherwise destroy each other's world. *plan → apply*:
the workflow with the value in it is a pending-approval state, which the tripwire forbids; the honest
answers are `apply -auto-approve` in one job (a YAML file, useful for drift correction) or plan and
apply as two definitions where a person pressing Run *is* the approval. Passing a plan file between
two jobs over a shared volume is the one to refuse. What is nearly free is the part that sounds
hardest: `TF_VAR_<name>` is `parameters.style: env` with `envPrefix: TF_VAR_`, and a secret variable
is a credential contribution with `as: env` — a `secretKeyRef` the kubelet resolves, so the value
never passes through krow. Note in the descriptor that **Terraform writes sensitive variables into
its state in clear**: krow's guarantee holds because krow does not hold the state, and the operator
has to know their backend now does. The one code change is `terraform` as a `DependencyManager`,
which is a widened SQL CHECK, which is a rebuild-table migration — exactly what `galaxy` cost.

Job observation for blocked pods and the derived status both shipped 2026-07-29/30.

### Later, and gated on one trigger: an external database

**Postgres as an alternative to SQLite** — considered 2026-07-30, deliberately not scheduled.
The trigger is `replicas: 2`, and nothing else. It is *not* job volume: the base sees one row
per terminated pod, so an organisation running 10 000 jobs a day writes about 0.1 rows/second,
and the razor is what makes that true — no queue, no attempt counter, no state on the path of a
running job, so the number of jobs krow *compiles* never becomes the number of writes it takes.
What SQLite actually costs is `replicas: 1`: downtime on every rolling update, one node pinned
by the RWO PVC, and the `podAffinity` the retention CronJob carries because of it.

Two things to know before anyone opens this:

- **It does not remove the PV.** The volume is not there for `meta.db`, it is there for the
  zstd day shards — Postgres does not hold those. Removing the PV means *also* moving log
  blobs to object storage, which reopens `internal/archive/retain`: the ordering **unlink the
  file, then expire the rows** is only repairable-by-the-next-pass because both live on one
  filesystem. Two projects, not one.
- **The bill is two dialects of migration**, for `schema/` *and* for `internal/archive`, which
  is shared with KubeCron. `sqlitex.RebuildMarker` is the shape of that cost: widening a CHECK
  means rebuilding the table under SQLite and a plain `ALTER ... ADD CONSTRAINT` under Postgres.

Postgres and not MySQL, if it happens: partial indexes, honest CHECK constraints, PITR.

**Redis/Valkey — conditional on the same trigger, never on its own.** One component genuinely
wants it and only one: `auth.Throttle`, whose comment already names this coupling ("with
replicas pinned to 1 there is no second process whose counter would disagree"). It is a
high-write, TTL'd counter that must *not* be persisted, because a write per failed login is an
amplifier an attacker can drive — which is exactly the workload Postgres is the wrong answer
for and Redis is the right one. The second multi-replica casualty, SSE resume, is **not** a
Redis job: pub/sub is at-most-once and would break "a live-view line is delivered exactly once
across re-follows and reconnects" rather than preserve it. A Redis Stream or Postgres
`LISTEN/NOTIFY` are the candidates there.

Rejected outright, and the reason to be careful about introducing Redis at all: **caching the
overview aggregates**. A cached figure is a figure computed in the past presented as current,
which is the one failure mode that screen is built to refuse. And a Redis in the stack is a
standing invitation to build the queue this product exists not to have.

**A dedicated frontend (Next.js/SPA) — considered 2026-07-31, rejected.** The UI stays
server-rendered Go (templ + HTMX + SSE). The screens are forms, tables and one dashboard —
exactly what server rendering does well — and "the URL is the screen" (bookmarkable filters,
paging that carries the filter) is free here and reimplementation work in a SPA. There is no
JSON API today: handlers render HTML directly, so a separate front means building and
versioning an API, duplicating validation client-side, and running auth/CORS across two
services — a second product, not a `frontend/` directory. The SSE exactly-once invariant is
implemented and tested server-side; a React client is where it would quietly break. And an
npm dependency tree would multiply the supply-chain surface just as SBOM/provenance/cosign
are next on the roadmap. Reopen only if a public JSON API is needed anyway (integrations, a
CLI) or a genuinely rich client UX appears — and even then, step one is an API beside the
HTML, not a rewrite of the front.

Naming: **krow** — Kubernetes Runtime-Orchestrated Workloads — chosen 2026-07-30, replacing the
working title `krun` (which collided with [libkrun](https://github.com/containers/libkrun)).
`kruw` was considered and rejected for being orally identical to
[krew](https://github.com/kubernetes-sigs/krew), the kubectl plugin manager; "crow" and "crew"
survive a hallway conversation. The rename is total — module path, `krow.dev/*` labels, `krow-`
name prefixes, `KROW_*` env vars, the chart — and a database from before it is adopted by
`sqlitex.RenameComponent` at startup, because the migration ledger keyed on the old name.

## Design notes

**Adding a runtime is a YAML file in `catalog/`.** Never a code change. If the emitter
would need to know which runtime it is rendering, a field is missing from the descriptor
schema. That rule was tested for real when four Ansible-shaped fields wanted adding at once, and
the answer was `spec.contributions` — a name, a condition, and the argv and environment added when
that condition holds. `inventoryArgs` is now shorthand the loader desugars into one of those, so
there is one mechanism and not two, and the machine credential, the vault password and every
operating flag are data. The same rule reaches one layer further out than the emitter:
`spec.logs.hostResults` is how a runtime says "my output ends in a table", so the archiving watcher
does not know that Ansible exists either.

Ansible was added this way and is the test of it: the only code it needed was a new
`DependencyManager` value for `ansible-galaxy`, because that enum is a closed set mirrored as a
SQL CHECK — and widening a CHECK in SQLite means rebuilding the table. See
`schema/krow/0003_galaxy_manager.sql`, and `sqlitex.RebuildMarker` for the mechanism that makes
such a migration safe. `vault-password` cost the same, for the same reason
(`schema/krow/0010_vault_credential.sql`).

`publishcore.go` shares the *plumbing* and deliberately not the rules. Encoding a spec through JSON so
integral numbers arrive as int64, replacing only `spec`, treating an absent object as a successful
delete, and turning three apiserver failures into three sentences an operator can act on are identical
for four kinds; written four times they would be four chances for one to drift, and the one that drifts
silently is the third. What stays with each writer is what makes the kinds different — the four derived
Secret fields `publishableSpec` strips off a Definition, and the catalog file a Runtime may not shadow.

## What shipped, as the README recorded it

Moved here from the README's "State of the repo" when the repository went public, unchanged but for
relative links.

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
[docs/GIT-SETUP.md](GIT-SETUP.md) for the ten-minute setup, and
[docs/TRIGGERS.md](TRIGGERS.md) for the field-by-field reference and a GitHub Actions workflow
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
[docs/RUNNERS.md](RUNNERS.md).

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
that exists for the compressed log shards, not for `meta.db`. `DESIGN.md` carries the full reasoning
and the two things that would have to be true first.
