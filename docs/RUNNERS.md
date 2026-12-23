# GitHub Actions runners: ARC runs them, krow keeps the history

krow used to launch self-hosted runners itself. It does not any more. [Actions Runner
Controller](https://github.com/actions/actions-runner-controller) — ARC, GitHub's own — scales the
runner pods, and krow **watches the namespace they run in and archives what terminates there**.

This is the path from nothing to "our workflows run on our nodes and every run is in krow's
history", the containment krow still puts around that namespace, and one race you have to know
about before you rely on the history being complete.

> **Why this changed.** Registering a runner needs a registration token, minting one needs a GitHub
> App, and signing an App's JWT cannot be delegated to the kubelet the way a `secretKeyRef` can. So
> krow read a secret value and made an outbound call on the path of a queued job — the single stated
> exception to the invariant the whole product is built on. Delegating takes the exception back:
> **krow now makes no outbound request to a forge at all.** And ARC is simply better at the job it
> was doing: scale-to-zero, warm pools, org- and enterprise-level runner groups, and
> `container:`/`services:` through `containerMode` — which the containment described below refuses
> by default. krow refused every one of those on principle — they are
> state on the critical path of running work — and would never have had them.
>
> What ARC does **not** have is a memory. An ephemeral runner pod is created for one job and deleted
> when that job ends, and its logs, its exit code and the fact that it existed go with it. That is
> what krow supplies, and it is the entire reason this integration exists.

---

## What this is

```
GitHub: job queued
        │
        ▼
   ARC listener ──scales──▶ EphemeralRunner pod ──▶ runs the workflow job ──▶ ARC deletes it
   (its credential,                  │
    its scaling)                     │ terminated pod observed
                                     ▼
                              krow's archiving watcher
                                     │
                              row + captured log ──▶ Activity › Runner pods, retention, /metrics
```

krow **reads** that namespace and writes nothing into it. Its whole grant there is `list` and
`watch` on `pods` and `get` on `pods/log` — no `create`, no `delete`, no `secrets`, and nothing at
all on ARC's own API — which is exactly what archiving a run needs and nothing more. There is no button on the Runners screen: krow
neither creates these pods nor reaps them, and a cancel control over somebody else's controller
would be a button that lies about who is in charge.

Selection is **by namespace**, never by label. ARC does put
`actions.github.com/scale-set-name` and `actions.github.com/scale-set-namespace` on the pods — the
chart sets them on the `AutoscalingRunnerSet` and the controller propagates them down through
`EphemeralRunnerSet` → `EphemeralRunner` → pod — and krow reads them, to *name* a scale set on the
screen. It does not select on them, for three reasons of which any one is sufficient: they belong to
another project and can be renamed; ARC's own
`--excludeLabelPropagationPrefixes` will strip them silently if an operator excludes
`actions.github.com`; and an observed namespace may hold a pod ARC did not create, which still ran
and is still the answer to "what else was on that node". A selector keyed on somebody else's label
empties the screen, and an empty screen reads as "nothing ran" rather than as "krow lost the
thread".

---

## 1. ARC's controller — once per cluster

Two arrangements, and **the first is the default and stays first-class**: ARC is installed
separately, krow only watches the namespace its runners land in. That is what the `arc:` block has
always meant and nothing about it has changed.

```sh
helm install arc \
  --namespace arc-systems --create-namespace \
  --version 0.12.1 \
  oci://ghcr.io/actions/actions-runner-controller-charts/gha-runner-scale-set-controller
```

The second is that krow's chart installs it for you. GitHub's controller chart is vendored
**unpacked** under `deploy/helm/krow/charts/` at 0.12.1 — unpacked and not `.tgz`, because what a
chart puts in your cluster should be readable in the repository that ships it — behind one switch,
**off by default**:

```sh
helm upgrade --install krow deploy/helm/krow -n krow --create-namespace \
  --set arc.enabled=true \
  --set arcController.install=true
```

The key is `arcController` because that is the `alias:` in `Chart.yaml`, and a Helm subchart reads
its values from a key named after its alias. **If ARC is already installed anywhere in this cluster,
leave it false**: the controller is a **cluster singleton** reconciling cluster-scoped CRDs, so a
second release fights the first — one deletes the ephemeral runner the other just created, and the
symptom is workflows queued for ever with pods appearing and vanishing.

The runner scale sets are **not** part of krow's chart any more (step 3). They were, as
`arcRunnerSet` / `arcRunnerSetSecond`, one copy-pasted values block per repository; that shape was
removed in 2026-11 in favour of GitHub's own chart.

**Where each half lands.** The controller and its listeners go in krow's own release namespace,
deliberately: they run ARC's images doing ARC's reconciliation, which is trusted infrastructure and
not the untrusted half. The runner pods are the untrusted half and go to `arc.namespace`.

### The price of installing it from here

Three things, and none of them is a reason not to — they are the reasons the switch is off by
default and the reasons the first arrangement stays first-class.

- **Helm never upgrades a subchart's CRDs.** ARC ships four in
  `charts/gha-runner-scale-set-controller/crds/`. Helm installs a `crds/` directory once, on first
  install, and then leaves it alone for ever — Helm's rule, not krow's. A `helm upgrade` that moves
  ARC from one version to another therefore installs the new controller against the **old** schema,
  and a field the new controller sets is pruned by the apiserver in silence. Apply them by hand
  **before** the upgrade:

  ```sh
  kubectl apply --server-side -f deploy/helm/krow/charts/gha-runner-scale-set-controller/crds/
  ```

  `--server-side` because these CRDs are large enough to blow the 256 KB
  last-applied-configuration annotation a client-side apply writes.

- **ARC's release cadence is not krow's, and nothing bumps it for you.** Renovate follows the
  runner *image* and deliberately not the vendored chart: it can rewrite a version string in a
  dependency entry and it cannot re-vendor a directory, so such a bump would leave `Chart.yaml` and
  `charts/` disagreeing with nothing failing —
  `TestTheVendoredChartsAreTheVersionChartYamlDeclares` exists because that state renders cleanly.
  Moving ARC is five deliberate steps: pull the controller chart at the new version, remove their `tests/`
  directory (a terratest harness Go would otherwise build as packages of this module), delete the
  trailing `preserveUnknownFields: false` from each of the four CRDs, bump the number in
  `Chart.yaml`, and apply the CRDs by hand before the upgrade.

- **`preserveUnknownFields: false` is deleted from the vendored CRDs on the way in.** It is the
  default in `apiextensions.k8s.io/v1` and the apiserver does not store it, so a GitOps tool that
  compares its desired manifest against the live object sees a field it wrote and cannot find:
  ArgoCD holds the Application `OutOfSync` on four CRDs for ever, with a diff of one line it can
  never make true. Removing it changes no behaviour — false is what v1 means anyway. It is the
  second local edit to the vendored tree, after the `tests/` directories, and like that one it comes
  back with the next `helm pull`.

- **`charts/` holds mutable image references.** Every image krow *emits* is digest-pinned and that
  is enforced in code — `emit.check` and the catalog loader refuse a tag — while ARC's charts, and
  the values krow ships for them, reference images by tag. That rule is about the manifests krow
  compiles and not about this chart's own dependencies, but it does mean the emitter's rule would
  refuse what is now under `charts/`. Worth knowing before you assume the whole tree obeys one rule.

Two Helm behaviours were measured rather than assumed while wiring this, and either would have
shipped a cluster-scoped controller nobody asked for. **`enabled: false` in a dependency entry is
decoration** — Helm marks every dependency enabled before it evaluates conditions, so only the value
the `condition:` points at decides. And **a condition naming a path that does not exist has no
effect**, so `helm upgrade --reuse-values` across the version that first shipped this would have
installed the controller silently; the sentinel is `install` being a bool, a key only krow's block
has. `TestTheSubchartsAreOffUntilTheyAreAskedFor` is what holds both.

## 2. krow, with the ARC namespace turned on

Do this **before** the scale set — or in the same `helm upgrade` as it, if the scale set is the
vendored one, since Helm creates a Namespace before the objects that go in it and the guard has
already refused the combination where it would not. ARC's `gha-runner-scale-set` chart installs
*into* a namespace and never creates one, and `helm install --create-namespace` makes a bare
namespace: no PodSecurity labels, no NetworkPolicy, no quota. If nobody creates it deliberately,
everything still works and the containment below simply does not exist — a failure that looks
exactly like success.

```sh
helm upgrade --install krow deploy/helm/krow -n krow --create-namespace \
  --set arc.enabled=true
```

That creates `krow-arc` (override with `arc.namespace`), labels and constrains it, grants krow the
read-only Role in it, and passes `-arc-namespace=krow-arc` to the binary. Empty is the default and
means krow observes nothing.

It also passes `-arc-repositories`, which is where each scale set's runs can be read — the pairs the
Runners view links with. They come from `arc.repositories`, one pair per scale set:

```yaml
arc:
  repositories:
    my-runners: https://github.com/your-org/your-repo
```

If the namespace already exists — a platform team's, ArgoCD's, or one an earlier
`--create-namespace` made — set `arc.createNamespace=false`, because Helm refuses to adopt an object
another release owns and the install fails naming it. That switch gates the `Namespace` object and
nothing else: the NetworkPolicy, the quota and krow's Role still render into it. What you lose is
what lives on the namespace itself, so apply it by hand:

```sh
kubectl label ns krow-arc \
  pod-security.kubernetes.io/enforce=baseline \
  pod-security.kubernetes.io/audit=baseline \
  pod-security.kubernetes.io/warn=baseline \
  pod-security.kubernetes.io/enforce-version=latest
```

> **`helm upgrade --reuse-values` will not give you any of this.** It reuses the *stored* values and
> merges in none of the new chart's defaults, so `arc` is nil on the upgrade that first ships it.
> Every read in the templates goes through `default dict` for that reason, but the values themselves
> are still absent — pass `--set arc.enabled=true` explicitly.

### What the namespace carries

This is the containment krow kept when it stopped launching the runners, because the threat did not
go away when the implementation did. **A runner pod executes whatever a workflow file says, which
means whoever can open a pull request chooses the code** — a different threat from an ordinary krow
job, whose author had to get through the UI. And `krow-jobs` is where machine SSH keys and vault
passwords are mounted. The two share nothing: not a namespace, not a ServiceAccount, not a
NetworkPolicy, not a quota.

**ARC ships none of the three.**

| Control | In `arc.namespace` | Value |
|---|---|---|
| PodSecurity | `baseline` — enforce, audit and warn together | `arc.podSecurity` |
| NetworkPolicy | ingress denied entirely; egress to the internet **minus** `10/8`, `172.16/12`, `192.168/16`, `169.254/16`; cluster DNS on UDP *and* TCP | `arc.networkPolicy.*` |
| ResourceQuota | 20 pods, 8 CPU, 16 Gi across every scale set in the namespace | `arc.resourceQuota.*` |
| krow's Role | `list`/`watch` pods, `get` pods/log. Nothing else | — |

`baseline` and not `restricted`: an ARC runner writes to its own filesystem, and the container modes
that build images need privileges `restricted` forbids outright. That is worth knowing generally —
**a `restricted` namespace cannot run some perfectly ordinary workloads**, and the refusal comes
from admission with the pod never appearing. And not `privileged`, which is the line this namespace
draws.

Two things to check before you rely on any of it:

- **A NetworkPolicy is inert unless the CNI implements one.** Plain Flannel ignores them entirely.
  On a cluster that does not enforce policies the namespace boundary is what is left and this row is
  decoration — the same caveat the per-job policy carries.
- **Narrow the egress if you can.** The default is "the internet minus RFC1918 and link-local",
  which is what stops a pull request reaching your network or a cloud metadata endpoint. If your
  workflows only need GitHub and one registry, list those in `arc.networkPolicy.allowEgressCIDRs`
  instead. Each `except` entry has to sit inside the `cidr` it hangs off or the apiserver refuses
  the object, so narrowing one means narrowing the other. And if you run
  `containerMode: kubernetes`, its runners talk to the apiserver — which is inside one of the
  excepted ranges, so you have to punch a hole for it. Think twice first: that mode also gives the
  runner a ServiceAccount that may create pods, which is exactly the privilege this namespace exists
  to keep away from a pull request.

## 3. One runner scale set per set of runners

`gha-runner-scale-set` is **one release per scale set**, each with its own `githubConfigUrl` and
`githubConfigSecret`, and each installed **into the namespace krow watches** — anywhere else, the
runner pods land without the PodSecurity level, the NetworkPolicy and the quota of step 2:

```sh
helm install my-runners \
  --namespace krow-arc \
  --version 0.12.1 \
  --set githubConfigUrl=https://github.com/your-org/your-repo \
  --set githubConfigSecret=arc-github-app \
  --set 'template.spec.containers[0].name=runner' \
  --set 'template.spec.containers[0].image=ghcr.io/actions/actions-runner:latest' \
  --set 'template.spec.containers[0].resources.limits.cpu=2' \
  --set 'template.spec.containers[0].resources.limits.memory=4Gi' \
  oci://ghcr.io/actions/actions-runner-controller-charts/gha-runner-scale-set
```

`githubConfigSecret` names a Secret **you** create in that namespace, holding either a PAT or a
GitHub App's credentials. It is ARC's contract, not krow's — its key names are in ARC's own
quickstart, and krow never reads it.

> **Those `resources.limits` are not decoration.** `arc.resourceQuota` sets a quota on `limits.*`,
> and a quota on limits means the apiserver **refuses any pod in the namespace that declares none**
> — which ARC's default runner spec does. The failure is quiet from GitHub's side: jobs queue, no
> pod ever appears, and the reason is an event on the `AutoscalingRunnerSet` rather than anywhere
> krow can see it. Set the limits, or set `arc.resourceQuota.enabled=false` and accept that nothing
> bounds a runaway matrix.

Point a workflow at the scale set by the name ARC registered, which **defaults to the release
name**:

```yaml
jobs:
  build:
    runs-on: my-runners
```

Then tell krow which repository it serves, so its runs link back to that repository's Actions page:

```sh
helm upgrade krow deploy/helm/krow -n krow --reuse-values \
  --set arc.repositories.my-runners=https://github.com/your-org/your-repo
```

**One label, bare — never `[self-hosted, my-runners]`.** That list is the shape every tutorial for
the older `actions-runner-controller` shows, and it matches nothing here: a runner *scale set*
registers under exactly one label, its own name, and never carries `self-hosted` — the string does
not occur anywhere in the vendored charts. GitHub assigns a job to a scale set only when the
requested labels are exactly that one name. Getting this wrong is invisible from every direction:
the listener stays `Running`, holds its long poll and logs `"assigned job": 0` on every cycle, which
is precisely what an idle healthy scale set logs, while the job sits at `Queued` for the 24 hours
GitHub takes to expire it.

### A second repository is a second scale set

There is no way to share one. GitHub scopes runners to a repository, an organisation or an
enterprise, and on a personal account that means **one scale set per repository**: a second
`helm install` of the same chart, into the same namespace, under another release name — and a second
entry in `arc.repositories`. (KROW-ARC.md §7 describes organisation scope, which serves every
repository of an organisation with one scale set.)

**Give each its own release name.** The registered name defaults to the release name, and two scale
sets registered under one name split one queue between them: one repository's runners running
another's workflows, non-deterministically, with nothing reporting an error.

**And the arithmetic is the real cost.** `arc.resourceQuota` bounds the *namespace* across every
scale set in it — 8 CPU and 16 Gi by default — and what counts against it is each runner's `limits`
times its `maxRunners`, summed. Three runners at 2 CPU already take 6 of the 8, so size the second scale
set to fit. A scale set that does not fit fails the way this page
warns about twice already: the apiserver refuses the pod, the job stays queued on GitHub, and the
explanation is an event on the `AutoscalingRunnerSet`.

They share the namespace, and therefore its PodSecurity level, its NetworkPolicy and its quota. There
is no per-scale-set containment and deliberately none: the boundary is the namespace, so two
repositories whose workflows must not see each other need two of them — which means two krow releases.

## 4. The Runners screen

**Executions › Runner pods** (`/executions?source=runners`; the old `/runners` and `/activity` redirect there), **admin
only**.

That is a design decision rather than a permission somebody forgot to widen. Every scoped read in
krow takes a `model.Scope`, and a scope is built from organisations — but **an observed row belongs
to no organisation**. Nobody in this product created the pod, there is no definition behind it and
no owner label on it, so there is no scope that can express "your runners" and no honest way to
invent one. A mapping guessed from a scale set's name would fail open, handing one tenant another
tenant's CI activity: repository-shaped names, timings, failure patterns. The same rule already
governs reading a single observed run, through the same mechanism, so the two cannot disagree.

**Each row leads with the workflow run at the forge, and clicking it leaves krow.** That is the
answer to the question an observed row cannot answer for itself: krow can say a runner ran, for how
long and how it ended, and nothing at all about *what*. The forge knows the rest, keeps it under its
own retention and renders it — with search, annotations and the step timings — better than a second
viewer here ever would.

It is the repository's **Actions list** and not the individual run, and that is a decision rather
than a limitation of effort. ARC records the exact run on its `EphemeralRunner` —
`status.jobRepositoryName` and `status.workflowRunId`, on an object named after the pod — and reading
it would cost one `get` in a namespace krow already watches. The same object carries
`status.runnerJITConfig`, which is the just-in-time registration config GitHub mints for that runner:
ARC's controller writes it there and *builds the runner's Secret from it*, so the custom resource is
the primary copy. RBAC cannot grant less than the whole object, so **that `get` is worth what a `get`
on the Secret is worth** — and krow never stores or reads a secret value. A link one click more
precise is not worth an exception to the invariant that handing runners to ARC exists to keep.

So the link comes from configuration: `-arc-repositories`, a list of `scaleSetName=url` pairs the
chart renders from `arc.repositories`. Nothing is read from the cluster for it,
and an operator with ARC installed elsewhere can supply the pairs with `arc.repositories`.

**The runner's own output names the run, when it says.** The Actions runner as ARC ships it prints its
diagnostic log to stdout, and the worker logs the job message — `github` context included — before the
first step. krow captures that output anyway, and reads five keys from it on the way to the archive
(`repository`, `workflow`, `run_number`, `run_id`, with `server_url`): the row is then named
`owner/repo · workflow #N · job` and links to **that run**, which beats the configured Actions list.
This is what makes an **organisation-scoped scale set** readable — configured with
`https://github.com/acme`, it has no page to link to and every row would otherwise read the scale set's
name. Nothing is asked of the cluster: no `EphemeralRunner`, no new grant. The first value at the
context's indentation wins, so a nested payload or a line a step prints later cannot rename the row, and
every value is checked (owner/name, digits, an https origin) before it becomes text or a link. A
krow-authored job's output is never read for this. A runner that prints no diagnostics keeps the
configured link, or none.

**A row with no link is ordinary and says so in words.** An organisation-scoped scale set, a scale
set nobody configured a repository for, a pod with no scale-set label — grouped by its owner
instead — and every krow-authored job have none, and *no repository linked* is the honest rendering. Never a dead anchor: a link that 404s moves a
failure this screen could explain into a browser tab that cannot.

**A runner's page shows the workflow's steps, read from the same output.** The runner image sets
`ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT`, so the pod's log is the runner's *diagnostic* log: the job message
names the steps the workflow file declares, and the worker then logs each step as it starts and how it
ended. krow draws them in the pipeline block — name, state, duration, the ones still to come — with the
pod's containers on one line under them. For a run in progress krow reads the pod's log again on each poll;
for an archived one it reads the stored output, so nothing new is stored and runs archived before this have
their steps too. No token, no webhook, no new grant. What to know about it:

- **What a step printed is not there.** That goes to GitHub alone; the link is the way to it.
- **No output, no steps.** A run that lost the race below, whose logs expired, or whose runner prints no
  diagnostics shows its containers, as any other pod does.
- **It is a log format and not an API.** A runner version that words it otherwise costs the steps until
  `watch/runnersteps.go` follows.
- The pod's stdout is within reach of the code a workflow runs, so a workflow could draw a false step on its
  own run. Nothing is decided from them.

What the screen shows, and why it is not the Activity screen with a different filter: an observed
row has **no definition**. No spec hash, no parameters, no options, no runtime. So it groups by
scale set rather than by job name, offers a scale-set filter and an outcome filter and no others,
and links to no definition page because there is none. The archiving watcher's state is stated at
the top, as it is on the overview, and it matters more here — a watcher that missed a runner pod has
not delayed a row, it has lost the only record that will ever exist.

The overview's rule governs the figures unchanged: **a figure that cannot be computed is never
rendered as a number.** No runs in the window is "—" and not 0%, an `Unknown` outcome is its own
colour and is never folded into failures, and a discovery scan that hit its cap says so rather than
implying the list of scale sets is complete.

---

## The race, and what it costs you

**ARC deletes a runner pod promptly when its job finishes, and krow captures logs *after* observing
termination.** When the delete wins that race, krow records the run with `log_state = missing`: the
run is in the history, its output is not, and the screen says so — "ARC deleted the pod before its
output could be read — this output is gone, and no retry will recover it" — rather than rendering an
empty log area, which a reader would take for a runner that printed nothing.

This is an **expected outcome with a visible symptom**, not a bug, and not something a setting
fixes. It is the same shape as the archive's [failure mode 3](step0/06-failure-modes.md), sharper
here because the deleting controller is ARC and not a TTL krow chose: krow cannot set a floor under
somebody else's reaper.

**How often, measured — and this is the number to plan around.** On a single-node cluster with pods
deleted the instant they reached `Succeeded`, which is faster than ARC really deletes:

| Log per runner | Runs recorded | Output captured | Output gone |
|---|---|---|---|
| ~14 KB | all | all | none |
| ~360 KB | all | 58–88% | 12–42% |
| ~3.6 MB | all | 20% | **80%** |

Every run is in the history — that column does not vary. What varies is whether its output came with
it, and for a chatty job **most of it does not**. 3.6 MB is an ordinary CI log.

The reason is not really the delete: it is that krow streams at most four logs at once, and a burst
of fifty runners finishing together gives the other forty-six no slot before ARC removes their pods.
For krow's own jobs a later resync picks them up, because the pod survives its TTL; an ARC runner
pod does not survive at all, so for runners it is capture-now or never.

**What this means practically.** Treat krow's copy of a runner's output as best-effort and the run
record as reliable. If a workflow's log is the thing you need, GitHub still has it — krow's archive
is what tells you the run existed, when, in which scale set, and how it ended, which is precisely
what ARC forgets. Fewer runners finishing simultaneously, or quieter jobs, raise the capture rate;
nothing in krow's configuration does.

Three caveats on the figures. The brackets (14 KB, 360 KB, 3.6 MB per pod) were chosen, not measured
from real runner output, so where your workflows sit on that axis decides which row you get. The
harness discarded captured bytes where the real archiver compresses them and writes to a volume, so
real captures are slower, slots are held longer, and the "output gone" column would be **worse**, not
better. And it was a single-node cluster on a laptop, where the apiserver is the bottleneck.

The sibling case is [failure mode 1](step0/06-failure-modes.md): **a runner that finishes while krow
is down may be gone before krow restarts and lists.** For krow's own jobs the floor is
`ttlSecondsAfterFinished >= 120`, so a short restart loses nothing. Here there is no floor at all,
because ARC deletes faster than a TTL controller and the value is not krow's to set. A downtime
across a busy period is a permanent hole in the runner history, and nothing anywhere will say which
runs are in it. That is inherent to not being on the critical path, and it is the correct trade —
but it is the reason the Runners screen leads with the archiving watcher's state.

---

## What this is not

**krow is not running your runners.** The *process* scales nothing, launches nothing, mints no token
and holds no forge credential, and none of that changes when its chart is the thing that installed
ARC. Installing is a `helm upgrade` a person runs; running is what happens afterwards, and krow is
absent from it — which is why the switches in step 1 change the Runners screen not at all.

Anything about **scaling, warm pools, scale-to-zero, `containerMode`, caching, Docker-in-Docker,
runner groups, or which image a runner uses** is a question for
[ARC's documentation](https://github.com/actions/actions-runner-controller). The `arcController`
block is ARC's own values under a Helm alias — every key in it except `install` is ARC's, and ARC's
documentation applies to it verbatim. What the containment demands of a scale set is yours to set on
GitHub's chart: the runner's requests and limits (the quota refuses a pod without them), and neither
of the two `containerMode` values the namespace refuses outright — `dind`, which needs privileged and is rejected by `baseline` at
admission, and `kubernetes`, which gives the runner a ServiceAccount that may create pods plus
apiserver egress the NetworkPolicy excludes on purpose.

- **Not a runner autoscaler, and no longer pretending to be one.** ARC's `maxRunners` bounds a scale
  set; `arc.resourceQuota` bounds the namespace across every scale set in it, whatever their values
  say. Those are the two ceilings and krow owns the second one only.
- **Not a trigger.** A runner starts because GitHub has a queued job and ARC is listening. krow is
  not in that path, is not consulted, and cannot be the reason a job did not run. The webhook and
  polling triggers on the Git screen are about krow's *own* definitions and have nothing to do with
  this.
- **Not a second copy of something GitHub has.** GitHub keeps its own workflow logs under its own
  retention. What krow keeps is the *pod's* record — what the cluster ran, for how long, with what
  outcome — beside every other run in one archive, under one retention policy, on your storage.
- **Not scoped, and not going to be.** See the Runners screen above.
- **Not a write path.** krow has no grant to create, patch or delete anything in that namespace, and
  no `events` grant either: explaining a pod that never started is ARC's business, and the answer
  lives on its `AutoscalingRunnerSet`. It reads nothing of ARC's API at all — see the Runners screen
  for the read that was available and refused.
- **Not a second log viewer.** See the Runners screen: krow shows which step ran, for how long and how it
  ended; what the step printed is at GitHub.

---

## When it does not work

| What you see | What it is |
|---|---|
| Activity has no *Runner pods* tab | you are not an admin. It is admin-only by design — see above |
| The screen renders and is empty | either nothing has run in the window, or `arc.enabled` is off and krow is observing no namespace. The `archiving watcher started` line at startup carries `observing=[…]`, which is empty when there is none |
| Jobs queue on GitHub, no pod ever appears | almost always the quota: `arc.resourceQuota` is on and the scale set declares no `resources.limits`. `kubectl -n krow-arc describe autoscalingrunnerset` is where the reason is |
| Pods appear and are refused by admission | `restricted` was set on the namespace, or the workload genuinely needs more than `baseline` gives. `kubectl -n krow-arc get events` names the violated control |
| Runs are recorded with no output | the delete race, above. The row says so in words. If it is *every* run rather than some, check krow's log for an RBAC denial on `pods/log` |
| Rows say "no repository linked" instead of linking to the forge | no repository is configured for that scale set. With the vendored scale set the chart derives it; with ARC installed elsewhere it is `arc.repositories`. krow logs the scale sets it will link for at startup |
| Nothing is recorded at all, and krow logs an RBAC error | `arc.createNamespace=false` with the Role rendered into a namespace whose name does not match where ARC actually runs. Both must be `arc.namespace` |
| Runner pods cannot reach github.com | the NetworkPolicy, if your CNI enforces one. `arc.networkPolicy.allowEgressCIDRs` and `exceptCIDRs` are the two halves |
| `/healthz` fails | the archiving watcher has stopped and only a new process fixes it. A watcher still doing its initial LIST fails `/readyz` only — that is an RBAC problem, not a restart problem |
| The `helm upgrade` is refused before anything is applied | the controller guard. It names the value and prints the string to paste — a missing `arcController` block under `--reuse-values`, or a `flags.watchSingleNamespace` that is not the resolved `arc.namespace` |
| Jobs queue on GitHub and no pod appears | **`runs-on:` first** — it must be the bare scale set name, not `[self-hosted, my-runners]`; a scale set carries one label and never `self-hosted`, so a two-label job matches nothing while every diagnostic stays green. `gh api repos/O/R/actions/runs/<id>/jobs --jq '.jobs[].labels'` is what the job actually asked for. Then the name itself: unset, `arcRunnerSet.runnerScaleSetName` defaults to the **release** name — `krow` — and `kubectl -n krow-arc get autoscalingrunnersets` prints what it registered |
| ARC misbehaves after its version was bumped in `charts/` | the CRDs. Helm installed them once and has not touched them since; apply them by hand — see the price of installing it from here, in step 1 |

Three commands worth knowing:

```sh
kubectl -n krow-arc get pods                     # what is running right now
kubectl -n krow-arc get autoscalingrunnersets    # ARC's own view: wanted vs running
kubectl -n arc-systems logs deploy/arc-gha-rs-controller   # why a runner did not start
```

---

## Further reading

- [docs/KROW-ARC.md](KROW-ARC.md) — the ordered checklist for connecting **one repository**: the
  GitHub App and its two permissions, the Secret, the scale set, the quota arithmetic, the smoke
  test, and a symptom table. This page is why; that one is what to do, in the order that avoids
  doing it twice
- [ARC's documentation](https://github.com/actions/actions-runner-controller) — everything about the
  runners themselves: scaling, container modes, runner groups, images
- [docs/TRIGGERS.md](TRIGGERS.md) — running a *krow* job from a git event, which is a different
  feature that also involves GitHub
- [docs/step0/06-failure-modes.md](step0/06-failure-modes.md) — failure modes 1 and 3, which are
  what the race above is an instance of
- [INVARIANTS.md](INVARIANTS.md) — the invariants a change to any of this is held to
