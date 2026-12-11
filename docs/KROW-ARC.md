# Connecting a repository to krow's runners

The ordered checklist for taking one GitHub repository from nothing to "its workflows run on our
nodes, and every run is in krow's history", plus the symptom table for when it does not.

[RUNNERS.md](RUNNERS.md) is the companion and the two do not overlap: that one explains what this
integration *is* — why ARC runs the runners, why krow only watches, what the containment is for, and
the one race that costs you a log. This one is the sequence of things to do, in the order that
avoids doing them twice.

---

## 0. First: what can and cannot run there

A runner here is **one container with no Docker daemon**. `containerMode` is deliberately unset, and
krow's chart refuses both of its values at render time:

| Mode | Why it is refused |
|---|---|
| `dind` | needs a privileged container, which the runner namespace's PodSecurity `baseline` rejects **at admission** — the pod is created and never starts |
| `kubernetes` | gives the runner a ServiceAccount that may create pods, and needs apiserver egress the NetworkPolicy excludes on purpose |

So, before touching anything:

| In the workflow | On these runners |
|---|---|
| `services:` (postgres, redis, …) | no — service containers are Docker |
| `container:` on a job | no — same |
| `docker build`, `docker compose`, buildx | no |
| `actions/checkout`, `setup-go`, `setup-node`, unit tests | yes |
| anything that installs its own toolchain | yes |

**A job left pointing here that cannot run does not fail. It queues.** GitHub shows it waiting for a
runner, indefinitely, with no error and no notification. That is the failure mode to know before any
other, because it looks like nothing at all.

Migrating a job that needs a database therefore means changing how that job gets its database — not
changing its `runs-on:`.

---

## 1. The GitHub App — once, for every repository

**An App and not a PAT.** The permission belongs to the App, is granted per repository at *install*
time, is revocable on its own, and survives the person who created it leaving. A PAT with the reach
to register a runner also reads and writes the code, and belongs to somebody.

On `github.com/settings/apps` → **New GitHub App**:

- **Repository permissions** → `Administration`: **Read & write**, `Metadata`: **Read-only**. Nothing
  else. `Administration` is needed only because these scale sets register at repository scope; at
  organisation scope it is `Self-hosted runners` instead.
- Untick **Active** under Webhooks. ARC receives none — its listener holds a connection *outward*.
- Create, then **Generate a private key** → a `.pem`.

Then **Install App** on the repositories concerned. Installing is what grants; creating does not.

| Value | Where to read it |
|---|---|
| App ID | the App's page, at the top |
| Installation ID | in the URL after installing: `/settings/installations/<ID>` |
| private key | the downloaded `.pem` |

**For an additional repository: install the same App on it.** Not a new App, not a new Secret.

---

## 2. The Secret, in the runner namespace

Out of band, never in a values file: a credential value does not belong in `values.yaml` nor in every
revision of Helm's release history. krow's chart **refuses at render** the map form ARC's own chart
would otherwise accept, which is the one place krow's "never stores or reads a credential value" rule
reaches into a vendored chart.

```bash
kubectl -n <arc namespace> create secret generic arc-github-app   --from-literal=github_app_id=<App ID>   --from-literal=github_app_installation_id=<Installation ID>   --from-file=github_app_private_key=./your-app.private-key.pem
```

The key names are ARC's contract, not krow's. A `github_token` PAT works too and is one key instead
of three. **One Secret serves every scale set** in that namespace: it is the same App.

> The namespace is `arc.namespace`, which defaults to `<fullname>-arc`. It does not exist until krow
> has been installed with `arc.enabled=true`. If it is not there, nothing is deployed yet — that is
> not a failure.

---

## 3. The scale set

**One scale set serves one repository.** GitHub scopes runners to a repository, an organisation or an
enterprise; there is no account-level scope. So a second repository is a second **release** of
GitHub's `gha-runner-scale-set` chart. (krow's chart used to vendor it as `arcRunnerSet` /
`arcRunnerSetSecond`, one copy-pasted block per repository; that was removed in 2026-11.)

```sh
helm install repo-runners \
  --namespace <arc namespace> \
  --version 0.12.1 \
  --set githubConfigUrl=https://github.com/OWNER/REPO \
  --set githubConfigSecret=arc-github-app \
  --set controllerServiceAccount.name=<release>-gha-rs-controller \
  --set controllerServiceAccount.namespace=<release namespace> \
  --set minRunners=0 --set maxRunners=1 \
  --set 'template.spec.containers[0].name=runner' \
  --set 'template.spec.containers[0].image=ghcr.io/actions/actions-runner:latest' \
  --set 'template.spec.containers[0].command={/home/runner/run.sh}' \
  --set 'template.spec.containers[0].resources.limits.cpu=2' \
  --set 'template.spec.containers[0].resources.limits.memory=4Gi' \
  oci://ghcr.io/actions/actions-runner-controller-charts/gha-runner-scale-set
```

Then the link on the Runners view:

```yaml
arc:
  repositories:
    repo-runners: https://github.com/OWNER/REPO
```

Four values matter, and nothing refuses them for you any more — check each:

| Value | What getting it wrong does |
|---|---|
| `--namespace` | **the bad one**: anywhere but `arc.namespace`, every runner pod lands without the PodSecurity level, the NetworkPolicy and the quota |
| `githubConfigSecret` | the NAME of the Secret above; as a map it would write the private key into Helm's release history |
| `controllerServiceAccount` | ARC's chart looks the identity up in the live cluster, which returns nothing under `helm template` or Argo CD, and fails with a message about a missing label |
| `resources.limits` | the quota is on `limits.*`, so a runner pod that declares none is refused and the job stays queued |

### `runnerScaleSetName` stops being optional at two

It is what a workflow puts in `runs-on:`, and it defaults to the **release** name. Two scale sets
registered under one name split one queue: a job asking for that name goes to whichever listener
claims it first — one repository's runners running another's workflows, non-deterministically, with
nothing reporting an error. It reads as flaky CI. Distinct release names avoid it.

### The quota is the ceiling, not `maxRunners`

`arc.resourceQuota` bounds the **namespace** across every scale set in it — 8 CPU and 16 Gi by default
— and what counts against it is each runner's `limits` times its `maxRunners`, summed:

| Scale set | maxRunners | limits per runner | Total |
|---|---|---|---|
| first, at chart defaults | 3 | 2 CPU / 4 Gi | 6 CPU / 12 Gi |
| second, at chart defaults | 2 | 1 CPU / 2 Gi | 2 CPU / 4 Gi |
| | | **ceiling** | **8 CPU / 16 Gi** |

Raising a `maxRunners` without raising the quota in the same change produces the silent failure this
page keeps naming: the apiserver refuses the pod, GitHub keeps the job queued, and the reason is an
event on the `AutoscalingRunnerSet`.

---

## 4. The workflow, in the repository

```yaml
jobs:
  smoke:
    runs-on: repo-runners
```

**The bare `runnerScaleSetName`, and nothing else.** Not a list, and in particular **not
`[self-hosted, repo-runners]`** — which is what this page said until 2026-09-06, which is the shape
every tutorial for the older `actions-runner-controller` shows, and which is wrong here. A runner
scale set registers with GitHub under exactly **one** label, its own name; it never carries
`self-hosted`, and the string does not occur anywhere in the vendored charts. GitHub matches a job to
a scale set only when the requested labels are exactly that one name, so a job asking for two matches
no scale set at all.

**Nothing tells you.** The listener stays `Running`, holds its long poll, and logs `"assigned job":
0` on every cycle — indistinguishable from an idle, healthy scale set — while the job sits at
`Queued` until GitHub expires it 24 hours later. Every symptom points at the cluster, and the cluster
is fine. If a job never starts, read `runs-on:` before reading anything else:

```bash
gh api repos/OWNER/REPO/actions/runs/<id>/jobs --jq '.jobs[] | {name, status, labels}'
```

`labels` is what the job asked for. It must be exactly `["repo-runners"]`.

**Start with a manual smoke test, never with the real pipeline.** A self-hosted job nobody is
expecting queues in silence, so an `on: push` workflow pointed at a scale set that is not ready tells
nobody anything. `workflow_dispatch` only, one job, and steps that need no toolchain — a smoke test
that fails for an interesting reason is not a smoke test.

Worth including one step that asserts a **denial** rather than a capability: that a connection to
your private network fails. A runner runs whatever a workflow file says and whoever can open a pull
request chooses it, so a route from there into the network is the risk the confined namespace exists
to remove — and a policy that silently stops applying is otherwise invisible until it matters.

**`permissions: {}` is one scope too few if the smoke test checks out.** `actions/checkout` clones
with `GITHUB_TOKEN`, and on a **private** repository a token without `contents` is answered `404`,
not `403` — the action reports `remote: Repository not found.`, retries twice with its own backoff,
and fails naming the repository. Nothing in that message mentions permissions, so the natural reading
is that egress or the App is broken, and both are fine. Give it the one scope its last step uses:

```yaml
permissions:
  contents: read
```

### Every run starts cold

An ephemeral runner pod is destroyed after one job, so **nothing a job downloads survives it** —
not the language toolchain, not the module cache, not the compiler's build cache. Measured on this
cluster on 2026-09-06, a three-step Go job that takes ~2 min on `ubuntu-latest` took **5m12s**:

| | |
|---|---|
| checkout | 3s |
| `setup-go`, no cache | **51s** — the toolchain, into a tool cache that dies with the pod |
| `go mod tidy -diff` + `go mod verify` | 15s |
| `go build ./...`, cold `GOCACHE` | **3m56s** |

Two different fixes, and they are not interchangeable:

- **The module and build caches are a workflow change.** `actions/cache`, or the `cache:` input the
  language setup actions already have, works unmodified from a self-hosted runner: it restores over
  443 to GitHub's cache service, which the runner namespace's egress already allows. No volume, no
  storage, nothing in the cluster to maintain. Key it the same way the hosted jobs in the same
  repository do and they warm each other.
- **The toolchain is a chart change.** `setup-go`, `setup-node` and their siblings unpack into
  `RUNNER_TOOL_CACHE` (`/opt/hostedtoolcache`), and caching that through the Actions cache service
  is slower than re-downloading it. It wants a real volume mounted at that path in
  `template.spec` — which must be `ReadWriteMany` if `maxRunners` is above 1, because two
  ephemeral runners overlap. `hostPath` is **not** available: PodSecurity `baseline` forbids it in
  the runner namespace, which is most of what that namespace is for.

Separately, the **runner image itself** — `ghcr.io/actions/actions-runner`, about 500 MiB on disk —
is cached by the kubelet **per node**, so the first job to land on each schedulable node pays for it,
and every bump of the image tag re-pays it there. It is a minute, once, and it looks exactly like a
job that is slow to start:

```sh
kubectl get nodes -o json | jq -r '.items[] | .metadata.name as $n |
  (.status.images[]? | select(.names[]? | test("actions-runner")) | "\($n) \(.sizeBytes)")'
```

---

## 5. Checking, in the order things break

```sh
# 1. Is the listener connected? It lives with the CONTROLLER, not with the runners.
kubectl -n <release namespace> logs -l app.kubernetes.io/component=runner-scale-set-listener --tail=30

# 2. What ARC wants versus what is running
kubectl -n <arc namespace> get autoscalingrunnersets

# 3. The runner pods
kubectl -n <arc namespace> get pods

# 4. Why a runner did not start — ARC answers this, krow cannot
kubectl -n <arc namespace> describe autoscalingrunnerset <name>
kubectl -n <release namespace> logs deploy/<release>-gha-rs-controller
```

On GitHub: **Settings → Actions → Runners** on the repository shows the scale set under its
`runnerScaleSetName`.

In krow: the admin-only **Runners** screen archives every pod that terminated. That is the only record
which will exist — ARC deletes the pod when the job ends and its logs go with it. Each row links to
the repository's Actions list, where the step output, the annotations and the timings live; krow keeps
the fact that it ran, when, in which scale set and how it ended.

The link is the repository and not the individual run on purpose. ARC records the exact run on an
object krow could read in one call — and that object also carries the runner's registration
credential, which RBAC cannot exclude from a `get`. One click of precision was not worth krow holding
a grant on a credential.

### Symptoms

Keyed on what you see, because every failure in this chain looks identical from GitHub's side: a job
that stays queued.

| What you see | What it is |
|---|---|
| Queued, no pod ever appears | the listener is not connected (egress 443 from the release namespace), the App is not installed on **this** repository, the credential is wrong, or the quota is full — a pod declaring no `limits` is refused too |
| A pod appears and never starts | admission: PodSecurity `baseline` in the runner namespace |
| The job starts, then "Resolving github.com" fails | DNS — the runner namespace's egress rules must still allow the cluster's resolver |
| `checkout` hangs | egress to the internet on 443 from the runner namespace |
| `checkout` fails `Repository not found.` | the workflow's `permissions:`, not the network. On a private repository a `GITHUB_TOKEN` without `contents` is answered 404, so the message names the repository and never the token |
| Everything green, no runner ever appears | the listener's long poll dropped. The failure with no symptom: nothing is in error |
| A job runs on the wrong repository's runners | two scale sets under one name. The chart refuses to render that, so one was created outside it |
| Runs recorded with no output | expected. krow streams at most four logs at once and a burst finishing together loses some. The run record is reliable, the log is best effort, and GitHub still has it — which is what the link on each row is for |
| Rows say "no repository linked" rather than linking to the repository | no repository is configured for that scale set. The chart derives it from `githubConfigUrl` for a scale set it installs; for one installed elsewhere it is `arc.repositories`. krow logs which scale sets it will link for at startup |

---

## 6. What this arrangement does and does not give you

**It works on a cluster nothing can reach.** ARC's listener holds a long-poll HTTPS connection
*outbound* to GitHub's Actions service, so no forge needs to reach in. That is what makes self-hosted
runners possible on an internal-only install where webhooks are closed.

**The namespace is the only boundary.** Every scale set shares it, and therefore its PodSecurity
level, its NetworkPolicy and its quota. Two repositories whose workflows must not see each other need
two namespaces — which means two krow releases. There is no per-scale-set containment and
deliberately none.

**The runner namespace shares nothing with the jobs namespace**, in both directions. The jobs
namespace is where machine SSH keys and vault passwords are mounted; a pod there runs code somebody
authored through krow's UI, so they got past authentication first. A pod in the runner namespace runs
what a workflow file says — code chosen by whoever can open a pull request. Same shape of risk, wider
door.

**krow launches nothing.** It watches the namespace read-only — `list`/`watch` on pods, `get` on
`pods/log` — and archives. Scaling, images, container modes and runner groups are questions for
[ARC's documentation](https://github.com/actions/actions-runner-controller), and krow has no setting
for them.

**Helm never upgrades a subchart's CRDs.** Apply them by hand before an ARC bump — see the price of
vendoring in RUNNERS.md. A GitOps tool that applies rendered manifests rather than installing through
Helm does not have this problem, provided its apply is server-side: these CRDs are far past the 256 KB
a client-side apply's annotation can hold.

---

## 7. One scale set for every repository: organisation scope

Everything above describes a **repository-scoped** scale set, which is what a personal account can
have. This section is why that shape stops working at the third repository, and what replaces it.
It was written on 2026-09-06 after standing the repository-scoped setup down, so that rebuilding at
organisation scope is a values change rather than a rediscovery.

### Why repository scope does not reach three repositories

GitHub scopes runners at **three** levels and only three: repository, organisation, enterprise.
There is no account level. On a personal account that leaves repository scope, and the cost of it
compounds once per repository:

| per repository | what it costs |
|---|---|
| one `helm install` of the scale set chart | ~15 flags, most of them identical to the last one |
| one entry in `arc.repositories` | or its runs have no repository link |
| one listener Deployment | in the controller's namespace |
| its share of `arc.resourceQuota` | a fixed ceiling on one namespace, divided N ways |

Two scale sets of three 2-CPU runners already need 12 CPU of the default 8.

### What organisation scope changes

```sh
helm install org-runners --namespace <arc namespace> \
  --set githubConfigUrl=https://github.com/YOUR-ORG \
  ...   # the rest as in §3
```

One scale set serves **every repository in the organisation**. One listener, one quota slot, one
release. Adding a repository to the organisation adds it to the runners, with no chart change, no
Helm release and no sync. A workflow in any of them opts in with the same bare label:

```yaml
runs-on: org-runners
```

The GitHub App is installed **on the organisation** rather than per repository, so the same
`arc-github-app` Secret keeps working — it holds an App id, an installation id and a private key,
and only the installation id changes.

### What it costs, in full

- **Repositories have to move.** Transferring a repository to an organisation changes its URL.
  GitHub redirects, but nothing else does: local remotes, `githubConfigUrl` here, ArgoCD sources,
  badges, and — the one that actually breaks a deployment — **GHCR image names**
  (`ghcr.io/user/app` → `ghcr.io/org/app`), which every chart that deploys them names by hand.
- **Renovate, OIDC and secrets** are per repository and need re-checking after the move.
- **krow's Runners screen loses the repository link.** An organisation-scoped scale set does not
  know which repository a given job came from; that fact lives on ARC's `EphemeralRunner`, and
  reading it is refused for the reason section 6 gives. `internal/krow/watch/externalrun.go`
  handles the case explicitly: `repositoryOf` returns false for a URL with no `owner/repo`, and the
  row reads "no repository linked" rather than pointing at a page that 404s. **This is a real
  regression in the screen and it is the price of the shape.**
- **The confinement does not change**, which is the important non-cost: one namespace, one quota,
  one set of policies, whatever the scope of the scale set inside it.

### The one thing to check before doing any of it

Actions minutes are billed **per account**, and an organisation is a separate account with its own
included allowance. Moving repositories to an organisation may therefore be worth more than the
runners are — this account measured ~2810 billed minutes across six repositories in the 30 days to
2026-09-06, against 2000 included. Confirm it against the billing API before treating the runners as
the answer to a minutes problem:

```bash
gh auth refresh -h github.com -s user     # the endpoints below need it; GITHUB_TOKEN never has it
gh api users/USER/settings/billing/usage
gh api orgs/ORG/settings/billing/usage
```

### Where the minutes actually were

Measured 2026-09-06, so the first organisation-scoped scale set is pointed somewhere that pays.
Eligibility is what can run **without a container** — no `services:`, no `container:`, no buildx, no
`docker compose` — because `containerMode` is unset and both of its values are refused (section 0).

| repository | billed min/month | share | movable |
|---|---|---|---|
| krow | 1177 | 42% | ~60% — `go`, `build`, `vet`; not `docker-build` or `e2e` |
| finops-cloudsave | 783 | 28% | ~85% — six of seven job kinds; only `docker` needs buildx |
| kubedeck | 646 | 23% | partial — `windows` bills double and can never move here |
| money | 102 | 4% | unassessed |
| notes | 72 | 2.5% | **none** — postgres in `services:`, buildx, compose |
| carnet-auto-moto | 30 | 1% | unassessed |

Two things that measurement settled and that are easy to get backwards. **notes was the first
repository connected and was the worst possible choice** — 2.5% of the account and nothing eligible.
And **the cheapest minute is the one not spent**: this account had two repositories with no
`concurrency` group and three with no path filter on prose, which cost more than the runners were
going to save.

---

## The checklist

1. Install the **same GitHub App** on the repository. *(nothing to create)*
2. `helm install` a scale set into the ARC namespace (§3), under a release name of its own, with
   limits and a `maxRunners` that fit the quota.
3. Add its pair to `arc.repositories`.
4. Add a `workflow_dispatch` smoke workflow to the repository.
5. Deploy, then run the smoke test by hand.
6. Only then move a real job — and only one that needs neither Docker, nor `services:`, nor
   `container:`.
