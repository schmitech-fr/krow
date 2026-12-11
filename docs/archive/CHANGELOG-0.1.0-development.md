# Changelog — development record of 0.1.0

Archived as written; the current changelog is [../../CHANGELOG.md](../../CHANGELOG.md).

Notable changes, newest first. Generated from Conventional Commits; entries are grouped by
what they mean to someone running this rather than by which package moved.

## 0.1.0 — 2026-09-08

**The first release.** Nothing before this was published: there was no tag, no image and no LICENSE,
so everything below is the record of how krow was built rather than a list of changes against a
version anybody ran. Read the README for what it is; read this for why it is that way.

What you get: a compiler from intent to Kubernetes manifests, with an execution archive.
`CronJob` and `Job` from a definition you author on a screen or apply as a custom resource, runtimes
as data in `catalog/`, credentials as Secrets krow writes and can never read back, an archive of
every run, and per-organisation scoping. **Kubernetes executes; krow executes nothing** — delete the
database and every scheduled job keeps running unchanged.

Two things to know before installing. Publishing is new, so this version has had no soak time outside
its author's clusters; and `internal/archive` is shared with KubeCron, which is why its schema moves
independently of the product's.

**Installing.** `helm install` handles everything, custom resources included. **Upgrading an
instance already running from `:main` needs one manual step**, and it is Helm's documented behaviour
rather than something the chart can work around: files under `crds/` are installed on a first install
and **never upgraded**. So apply them by hand, which is safe to repeat:

```sh
kubectl apply -f deploy/helm/krow/crds/
```

Until you do, krow logs that it cannot watch the kinds it does not have and carries on — an instance
whose jobs, repositories and fleets were all created on its screens is a working instance.

**The rest is the development record, and it is long on purpose.** Every entry says which
alternative was rejected and which failure the code is shaped around — including for code no one
outside this repository ever ran. That is the most useful thing this file holds, so it is kept rather
than pruned into a summary nobody can act on.

### Fixed — a save on the screen could take over a custom resource krow does not own

The eighth audit pass, and the one finding in it that reaches somebody running this. It is a **HIGH**
and it was reachable without anybody doing anything unusual.

Publishing a job, a repository or a fleet from a screen went through an upsert, and a row that claims
no custom resource was treated as editable. So this sequence replaced a spec declared in git, in
silence:

1. a repository is registered on a screen with publishing off, so its row claims no resource;
2. a `Project` of the same name is applied from git. The reconciler refuses it **by name** — so that
   object has no row, and krow's own "is this name free" check reads its own store, so it cannot see
   it;
3. `crd.authoring` is turned on;
4. the next save of that row overwrites the object. For a repository the field replaced is the clone
   URL, which is **the code a job runs** — and the row is then marked as owning it, so the delete
   button would have removed git's object too.

This is exactly the rule the create path already enforced, missing from the path that adopts. It has
been present for definitions since `crd.authoring` shipped; the two library kinds tripled the surface
without anyone noticing. Adoption now creates rather than upserts, and refuses when the name is
taken, naming the collision. Two independent reviews split on the severity and the higher one won:
the boundary crossed is not the edited row's, because the custom resource is written by whoever
administers GitOps and a screen user with one organisation's write could rewrite it.

Eight more from the same pass, each a thing you would otherwise have met in production:

- **A refused `Project` or `Inventory` was on no screen.** Applied, declined, and reported only to
  `.status.message` and the log — which recreated for two kinds the gap the Definitions screen
  already had a panel for, in the words of the person who first hit it: *"I added a job, the secret
  was not there yet, there was an error in the logs and I saw nothing in the UI."* Both screens now
  list what was refused and why.
- **A failed save could leave an orphan that never healed.** The compensation after a refused
  adoption *re-created* the object instead of removing it, leaving a resource the reconciler declines
  on every resync for ever, naming a collision that does not exist.
- **With authoring on and a CRD not yet applied, the Repositories screen refused every create and
  every edit.** The reconciler degrades by design and the publisher did not; it is now wired only
  where the kind exists, so the screen keeps working and writes rows only.
- **A cluster fault was reported as a naming mistake.** A missing CRD or a Role without the verb
  arrived as a 422 on the name field — "your name is wrong" over a remedy that is a chart value.
  Those now answer 502 and say which verb on which resource.
- **A failed read offered a Save button over a fleet git owns.** A transient database error dropped
  the read-only banner instead of keeping it, so the form invited a save the next reconcile would
  revert. A read that fails is now treated as read-only, with the reason.
- **The RBAC documentation omitted the largest grant in the chart.** Neither `docs/step0/04-rbac.md`
  nor the reference manifest in `deploy/rbac.yaml` mentioned `krow.dev` at all, so the file a
  reviewer opens to answer *what may this product do* was materially short of it. The test that pins
  that manifest could not catch it either, because it rendered the chart with custom resources
  switched off — a pinning test that renders less than the chart offers pins less than it claims.
- **`patch` was granted on four kinds and issued on none**, and is gone.
- **Two test fakes could express states the real code cannot**, one of which is why the takeover
  above went unnoticed: a publisher fake *appended* where the real writer *replaces*, so it could not
  express an overwrite at all. Third time this repository has been bitten by that shape.

The audit of the time carried the pass in full, including what was deliberately left open and why:
the four reconcilers do not yet appear in `/healthz`, `/readyz` or `/metrics`, and that wants its own
change rather than an addition at the end of a remediation pass.

### Added — a component that stops is now something the cluster can see

Four reconcilers run beside the archiving watcher — Definition, Runtime, Inventory, Project — and
until now none of them appeared in `/healthz`, `/readyz` or `/metrics`. A reconciler goroutine that
exited logged one line at Error and the product went on reporting itself healthy for ever: custom
resources piled up with no status, the screens showed nothing, and nothing anywhere said why.

`/healthz` now fails for a component whose goroutine **ended with its own error**, which is exactly
the case a new process repairs — the same reasoning that has always governed the archiving watcher.
The distinction it must not lose is the one this product has already paid for: an informer *still
running* while it retries a LIST the Role forbids is **not** stopped, does not fail liveness, and
must not be, because a liveness probe wired to that state restarts the pod every 45 seconds and
buries the RBAC error behind a crash loop. The registry therefore knows exactly one thing — whether
the goroutine returned — so there is no state a later edit can mistake for "stopped".

`/readyz` reports every component and adds none of them to its problem list: liveness already
answers for a dead component, and failing readiness at `replicas: 1` would remove the Service and
with it the only screen able to explain the failure. `/metrics` gains
`krow_component_running{component=…}`, which earns its place on the argument the other four series
already stand on — a gauge that fell at 04:12 tells you *when*, which no point-in-time probe can.

The shape worth keeping: starting a component and registering it are now the same act. `run` is a
method on the registry, so a component cannot be started without being counted, and the invisible
component this change is about is no longer expressible rather than merely guarded against.

### Added — the CRDs now meet a real apiserver before you do

krow ships four custom resource definitions and, until this release, **no apiserver had ever
accepted one of them in CI**. The schema tests walk the Go model against the YAML by reflection, so
they prove the schema *mentions* every field; they cannot prove the apiserver accepts the document.
That gap has already cost this project once: a shipped `catalog/*.yaml` was refused with
`unknown field "metadata.displayName"`, and it was found by applying it to a cluster by hand.

A `kind` job now installs the four CRDs on a real single-node apiserver, applies every example that
declares a krow kind, and — the check that matters most — **reads each object back and compares it
against what was sent**. A structural schema prunes what it does not declare in silence, and this
repository's worst recorded failure is exactly that: a pruned field turned a twelve-host inventory
into a job that ran against nothing, applied cleanly, and reported `status.applied: true`.
`--validate=strict` asks "did the client recognise this field"; comparing sent against stored asks
"did the server keep it", and those two answers diverge precisely when a CRD upgrade is half
applied. The job also has the apiserver validate the rendered chart, in both positions of
`crd.authoring`.

Deliberately no image, no volume and no database: this job checks the apiserver contract, and the
compose end-to-end job already exercises the product.

### Changed — the coverage floor is per package, not one number for the tree

It was a single 50% over the whole tree, which meant a new package landing with no tests at all was
averaged away by the packages that have them. That is not hypothetical: it is how two reconcilers
shipped with zero reconciler tests, which is how a column that was never persisted went unnoticed
for a month. The packages carrying invariants — `crd`, `store`, `ui`, `emit`, `watch`, `model` —
now each have their own floor, set at or just under what they measure today so the change is a
ratchet rather than a cliff. They are meant to be raised.

And one guard for the failure that started it: nothing asserted that a reconciler the composition
root *builds* is a reconciler it *starts*. Deleting the line that launches one left the whole suite
green — a CRD installed, `kubectl apply` saying `configured`, an object with no status, and an empty
screen. `TestEveryReconcilerTheRootBuildsIsStarted` fails the build for that now.

### Added — `Project` is a custom resource, and all four kinds now travel both ways

A `Definition` could be declared in git. The repository it clones from could not — and that gap got
worse rather than better with *a job clones a repository from the library* below, which removed the
free-text clone URL from the authoring form on the grounds that whoever can reach a form must not
decide which code runs. Right, and it made the hole total: a `Definition` CR naming
`projectRef: infra` was refused in a cluster where **nothing could create `infra`**, and the remedy
was "open the web UI" — the sentence a GitOps installation exists in order never to read.

`projects.krow.dev` closes it. The reconciler is primed with one LIST before the definition
reconciler starts, for the reason the runtime and inventory primes already are and one degree
sharper: a definition naming an unstored repository is not degraded, it is *refused*, so the other
order would begin every restart by rejecting every git-sourced job and healing ten minutes later. A
self-healing wrong answer is the worst kind — nobody watching for ten minutes ever sees it heal.

**Every field of the spec is readable by anyone who can read the resource, and none of them is a
secret.** `credentialRef` is a *name*, exactly as on a `Definition`; the resolved Secret name is
derived by krow and has no property in any schema it ships. `knownHosts` is a host key, public by
construction — every client is handed one on connect. There is no field that could carry material
krow never stores, which is precisely what a `Credential` CR would have needed, and is why that one
stays closed permanently: a credential *is* a Secret krow created, so a CR would have to name that
Secret or carry its value. GitOps over credentials belongs to External Secrets or Sealed Secrets,
beside krow.

Validation is the form's, not the schema's, and the difference matters. An OpenAPI schema can say
`url` is a string; it cannot refuse `ext::sh -c '…'` or a URL carrying an embedded token, and it
cannot say that the host keys in `knownHosts` speak for **the host in this URL** rather than for some
other forge. Those run here as they run on the screen, and a refusal lands in `.status.message`
naming the field. A repository pointing at a credential nobody registered is refused for the same
reason: `ui.LibraryResolver` would have nothing to resolve, so every definition authored from it
fails anyway, one layer further from the mistake.

**And the two library kinds are now published as well as read, under the same `--crd-authoring`.**
The chart's Role used to argue the opposite in as many words — *"a fleet list that is declared in git
and also editable on a form is two owners for one object"* — and that reversal is written out where
the grant is. The failure is real; the door blamed for it was the wrong one. Two owners is what
happens when a screen-authored *row* and a git-authored *object* describe one fleet under one name,
which is exactly what the reconcilers refuse by name and always have. Publishing produces the
opposite state: the object is written first and the row carries its marker, so there is one object,
one row, one owner. What the missing grant actually cost was the point of the flag — `kubectl get`
described the jobs somebody had authored and neither the repository each clones from nor the fleet
each runs against, so a `Definition` exported to git named two objects nothing in the cluster could
produce, and applying it to a second krow refused it. Half an export, with nothing saying so.

**Upgrading.** `crds/` is installed on first install and **never upgraded by `helm upgrade`** — that
is Helm's documented behaviour. Apply the new one by hand:

```sh
kubectl apply -f deploy/helm/krow/crds/krow.dev_projects.yaml
```

`crd.authoring` now also grants `create`/`update`/`delete` on `projects.krow.dev` and
`inventories.krow.dev` in the namespace it names — no `patch`, because nothing issues one and the
narrower set is the point. It is off by default and nothing changes by
upgrading: with it off krow holds no write verb on its own input, and a CR-declared repository or
fleet is read-only on the screen exactly as a CR-declared job has always been. An instance whose
cluster predates this CRD logs that it cannot watch it and carries on — repositories registered on
the screen are unaffected, which is a working krow.

### Fixed — a fleet declared in git could be created once and never corrected again

`model.Inventory` carried `ObjectMeta.ManagedBy` from the day inventories became objects, and there
was no column to keep it in. The marker is what `InventoryReconciler.upsert` compares to decide
whether a custom resource may rewrite a row — so it wrote the marker on create, read `''` back for
the row it had just written, and **refused every pass after the first**:

```
an inventory named "edge" already exists and this custom resource does not declare it
(registered on the screen)
```

Every resync. Every ten minutes, for ever, over a collision that did not exist. The practical cost is
the one this product is shaped against: a host added to the fleet in git never reached the cluster,
the play kept running against the inventory as it was the first time the resource was seen, and every
run was green. `kubectl get inventory` said `stored: true`, because the row *was* stored — just not
the one anybody had edited since.

**Nothing in the suite saw it, and that is the half worth keeping.** There were no reconciler tests
for this kind at all; and the ones written now would have passed against a fake store that kept a
field the real one dropped — which is the same shape of fake this changelog already has an entry
about. So the guard lives in the store's own package, over the real SQLite:
`TestTheManagingResourceSurvivesStorageForALibraryRow` is what makes the fakes beside the reconcilers
worth anything.

Migration `0026` adds `managed_by` to `project` and `inventory` — two plain `ALTER`s, no CHECK, no
rebuild. It is absent from both `UPDATE` statements on purpose, and this exclusion differs in kind
from the three beside it: a name, a namespace and an organisation are excluded so that a *submission*
cannot move them, and `managed_by` so that an *omission* cannot. A form body that simply failed to
carry it would otherwise hand a git-declared repository to whoever posted the form, while every
screen went on describing it as declared in git.

**Upgrading.** The migration runs at startup. Existing rows get `''`, which is exactly right: they
were registered on a screen and no custom resource declares them.

### Added — every runner run links to its repository, and the Runners screen is a history again

An observed row has no definition, no parameters and no owner. krow could say a runner ran, how long
it took and how it ended, and **nothing about what it was running** — which made the Runners screen a
list of anonymous outcomes. Each row now links to the Actions list of the repository whose workflows
that scale set serves.

**It links to the repository and not to the individual run, and that is the interesting part.** ARC
records the exact run on its `EphemeralRunner` — `status.jobRepositoryName` and
`status.workflowRunId`, on an object named after the pod — so a precise link was one `get` away in a
namespace krow already watches. The same object carries `status.runnerJITConfig`: the just-in-time
registration config GitHub mints for that runner, which ARC's controller writes there and from which
it *builds the runner's Secret*. The custom resource is the primary copy; the Secret is the
derivative. RBAC's unit is the verb on a resource — it cannot express "the spec and three status
fields", `ephemeralrunners/status` is not a separate read, and a plain GET returns the whole object.
**That `get` is worth exactly what a `get` on the Secret is worth**, and krow never stores or reads a
secret value. Handing runners to ARC is what restored that invariant three days ago; one click of
precision does not buy an exception to it.

So the link comes from configuration instead, and costs no cluster access at all:

```
-arc-repositories "krow-runners=https://github.com/acme/krow,notes-runners=https://github.com/acme/notes"
```

The chart derives those pairs from each scale set's own `githubConfigUrl` — it already holds both
halves — so an operator installing runners through it sets nothing. `arc.repositories` is there for
the arrangement where ARC is installed elsewhere and the chart knows the namespace but not the scale
sets.

**An organisation-scoped scale set gets no link**, which is where this costs something real.
Configured with `https://github.com/acme`, its runners serve every repository in the organisation and
there is no organisation-wide Actions page to point at — `github.com/acme/actions` is a 404. Which
repository a job ran for lives on the object that was not read, so configuration cannot recover it.
The row says *no repository linked* rather than guessing.

The link is recorded **on the row at capture time** rather than derived when the screen renders. The
archive is a record of what happened, and a URL computed from today's values is not a fact about a
run from March: a scale set repointed at another repository must not silently relabel the history of
the one it used to serve. A row with no link says *no repository linked* in words and never renders a dead
anchor.

**And the summary card above the table is gone.** On an empty window it printed "No ARC scale set
produced a runner pod in this window" directly above "No runner pod has been archived in 24 hours" —
two sentences, stacked, saying one thing. In every other state it restated the rows below it. What it
answered — which scale set is failing, at what rate — is a question about a definition krow does not
have, over pods it did not create. The screen is now the archiving state, the filter, and the history.
The scan cap moved next to the filter, where what it actually bounds is the list of scale sets offered.

**A log viewer for runner output was considered and refused** for a reason of the same family.
Workflow *steps* are not in the pod's log at all — the runner container prints its listener's
transcript and the step output goes to the forge — so rendering them would first mean
`ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT`, which multiplies a runner's log by two orders of magnitude and
therefore multiplies the capture loss this changelog already documents. The trade was steps in
exchange for logs, to rebuild something the forge does better.

**Upgrading.** Migration `archive/0004` adds `external_run_url` and `external_run_name`, empty for
every existing row — which is what they were: krow never knew of an external run before this. A
redelivery that carries no link does not erase a stored one, which is deliberate and tested: the
second delivery of a pod comes from a resync that may know less than the first. An install with no ARC
namespace behaves exactly as before.

### Added — a second repository's runners, from the same chart

One runner scale set serves one repository: GitHub scopes runners to a repository, an organisation or
an enterprise, and there is no account-level scope. So a second repository is a second **alias** of
the same vendored chart, and `arcRunnerSetSecond` now ships beside `arcRunnerSet` — off, like it, and
with a `Chart.yaml` header that says a third is a copy of both.

The guard that validates a scale set used to read `.Values.arcRunnerSet` directly, which was right
while there was one and becomes the wrong shape with two: **the block somebody copies is the block
that would go unvalidated.** It now runs over every scale-set alias, and each refusal names the block
it is about rather than the first one.

One rule only exists once there are two, and it is refused at render:
**`runnerScaleSetName` must differ.** It is what a workflow puts in `runs-on:`, it defaults to the
*release* name, and two blocks that do not mention it register with GitHub under one name — a job
then goes to whichever listener claims it first, so one repository's runners run another's workflows,
non-deterministically and with nothing reporting an error. It reads as flaky CI, which is the worst
kind of misconfiguration.

[docs/KROW-ARC.md](../KROW-ARC.md) is the checklist that follows from all of this: the App and its
two permissions, the Secret, the alias, the four values with no usable default and what each one's
absence does, the quota table, the smoke test, and a symptom table — keyed on what you see rather
than on which component it is, because every failure in this chain looks the same from GitHub's side,
which is a job that stays queued. RUNNERS.md stays the page that explains why any of it is shaped
this way.

The arithmetic is the real cost and is stated where the values are: `arc.resourceQuota` bounds the
namespace across every scale set in it, so what counts is each runner's `limits` times its
`maxRunners`, summed. The first block already takes 6 of the default 8 CPU, which is why the second
ships smaller defaults. They share the namespace and therefore its PodSecurity level, its
NetworkPolicy and its quota — two repositories whose workflows must not see each other need two
namespaces, which means two releases.

### Fixed — the chart's own output still said it does not install ARC

`NOTES.txt` is the one piece of documentation that speaks at the moment somebody acts: it is printed
by `helm install`. It still opened with **ARC IS NOT INSTALLED BY THIS CHART** followed by "install
ARC yourself, in this order", over a chart that had gained two switches to do exactly that. It now
says which of the four arrangements you actually installed — both halves, either half alone, or
neither — and each says the thing that goes wrong in that state: a scale set with no controller has
nothing to reconcile it, a controller with no scale set still needs its runners in the watched
namespace, and an install with both gets the `runs-on:` name it actually registered plus the
`kubectl apply` for ARC's CRDs that must precede the next ARC bump.

**And Renovate does not follow the vendored charts**, which two places claimed it did. It follows the
runner image — through a custom manager, because the key is a plain string inside a container array
and the helm-values manager only walks the repository/tag shape, the same reason `jobs.gitImage`
needed a rule of its own. It does not follow `Chart.yaml`'s two dependency versions and should not:
Renovate can rewrite a version string and cannot re-vendor a directory, so that PR would leave the
declared version and the vendored files disagreeing **with nothing failing**.

`TestTheVendoredChartsAreTheVersionChartYamlDeclares` is what makes that state fail instead. It holds
each declared dependency version to the `Chart.yaml` inside `charts/`, and each vendored chart's
`appVersion` to its own `version` — because the controller's image tag defaults to `appVersion`, so
a chart that has drifted from itself runs a controller against another release's CRDs. Moving ARC
stays four deliberate steps, and they are written down where the price of vendoring is.

### Fixed — a custom resource could name any organisation's credential

A `Definition` CR was validated with `model.AllOrganisations()`, chosen inside `ValidateSpec` where
no caller could see it or override it. Validation is what resolves a credential *name* into the
Secret the job will mount — so **write access to the CR namespace was read access to every
organisation's credentials**: name someone else's, and the reconciler resolved it, stored the
definition and mounted the Secret.

The argument for unrestricted was recorded in a comment and was true when it was written: a CR is
applied by whoever holds RBAC on the resource, the cluster has already answered *may you*, and
organisation ownership of a CR-managed definition was not expressible. `--crd-organisation` made it
expressible and the sentence outlived it. `crd.Validator` now takes a `model.Scope`, so the choice
belongs to the reconciler rather than to a function it calls, and the reconciler passes its own
organisation — the same one every definition it stores is stamped with.

**A default install is unaffected.** `--crd-organisation` defaults to the `default` organisation,
which is where migration 0007 put every pre-existing row. What changes is an install that set it to
something else: there, a CR naming another organisation's credential now fails validation with the
message the screen would have shown, and its definition is not stored — which is the point.

**Inventories are deliberately not narrowed**, and that asymmetry is written at both ends. An
inventory is a host list and a set of public host keys, with nothing in it a Secret would be
protecting, and the applier behind validation reads inventories unrestricted for reasons stated
where it does. Narrowing one and not the other would make validation refuse what apply accepts —
two paths disagreeing about what is legal, which is the thing one shared validator exists to
prevent. Closing that reach is a change to the documented tenancy model and would happen in both
places at once.

Audit SEC-20.

### Fixed — signing in through a provider could not reach the provider

krow's own NetworkPolicy is on by default and opened cluster DNS, the apiserver port and TCP 22 —
and no HTTPS at all. Single sign-on, added after that policy was written, fetches the issuer's
discovery document and exchanges the authorization code at its token endpoint, both over TLS to an
address outside the cluster. On a CNI that enforces policies, sign-in therefore timed out; on one
that does not, it worked. **That is the worst version of this bug**: the cluster where it breaks is
never the cluster where it was tested, and nothing on the screen names a NetworkPolicy.

The rule renders **when `auth.oidc.issuer` is set and not otherwise**, so an install without SSO
gains no egress and the default render is unchanged to the line. Left alone it is TCP 443 to any
address krow can route to — a hostname cannot become an `ipBlock` at render time — and unlike the
SSH rule beside it, that is narrowable, because a provider has one address where a form's hosts do
not:

```yaml
networkPolicy:
  oidcEgressCIDRs: ["203.0.113.10/32"]   # the issuer, when you know it
  allowOIDCEgress: true                  # false removes the rule entirely
```

**Notification targets are the other half and the chart cannot fix them for you.** They are read
from the environment rather than from values because a webhook URL is a credential, so nothing here
knows their address or their port; `extraEgressRules` is where they go, and the value now says so
instead of leaving the operator to discover it as a notification that never arrived.

Audit INFRA-9, whose three named features — ref resolution, the git poller, the GitHub App — had all
been removed by the time it was fixed. What was actually blocked was sign-in.

### The chart can install ARC itself, and does not unless you ask

The section below delegates Actions runners to ARC and archives what it deletes; the `arc:` block
there means *ARC is installed elsewhere, watch its namespace*. **That stays true, stays supported and
stays the default.** This adds the other half: GitHub's two charts —
`gha-runner-scale-set-controller` and `gha-runner-scale-set`, both 0.12.1 — vendored **unpacked**
under `deploy/helm/krow/charts/`, each behind its own switch, **both off**. Unpacked and not `.tgz`
deliberately: what a chart puts in your cluster should be readable in the repository that ships it,
and a tarball is a binary blob in a code review. The cost is that `charts/` is several thousand lines
nobody here wrote.

```sh
--set arcController.install=true    # ARC's controller. A CLUSTER SINGLETON — leave off if ARC exists
--set arcRunnerSet.install=true     # one runner scale set. One release per set of runners
```

**Nothing renders differently until one of those is set**, which `ci/rendered-default.yaml` pins line
for line. The keys are `arcController` and `arcRunnerSet` because those are the `alias:` names in
`Chart.yaml`, and a Helm subchart reads its values from a key named after itself or its alias — so
the switch sits with the values it switches on rather than under `arc:` with the containment. Two
switches and not one because the two halves have opposite shapes: the controller reconciles
cluster-scoped CRDs and a second one fights the first, while a scale set is one release per set of
runners — on a personal account one per repository, because GitHub has no account-level runners.

**The containment is enforced rather than documented.** A Helm subchart renders into the *release*
namespace, so left alone, every ephemeral runner pod — running whatever a workflow file says, chosen
by whoever can open a pull request — would be created beside krow's Deployment, its archive PVC and
the Secrets it writes, which is the exact opposite of what `arc:` exists for. So the render is
refused unless `arcRunnerSet.namespaceOverride` equals the namespace this chart creates, refused
unless `arc.enabled` is on at all, and refused with all four of the scale set's mandatory values
named in one message rather than discovered one render at a time.
`TestTheRunnersLandInTheConfinedNamespace` holds the rendered `AutoscalingRunnerSet` to the rendered
`Namespace` — an equality between two objects, because the failure mode is the two drifting. The
controller stays in krow's namespace deliberately: it runs ARC's images doing ARC's reconciliation,
which is infrastructure and not the untrusted half.

**Two Helm behaviours found by measuring**, either of which would have shipped a cluster-scoped
controller nobody asked for. `enabled: false` in a dependency entry is decoration — Helm marks every
dependency enabled *before* it evaluates conditions, so only the value the `condition:` points at
decides. And a condition naming a path that does not exist has no effect, so
`helm upgrade --reuse-values` across this version would have installed the controller silently; the
sentinel is `install` being a **bool**, a key only krow's block has, because once a dependency is
enabled Helm coalesces the subchart's own `values.yaml` back under the alias and the key exists
either way.

**Refused on the way in, each for a reason worth knowing.** `githubConfigSecret` as a map — ARC will
accept a credential inline and create the Secret itself, which puts it in `values.yaml` and in every
revision of Helm's release history, so krow's default is the *name* of a Secret you made.
`containerMode: dind` — needs privileged, which the namespace's `baseline` rejects at admission, so
the pod is created and never starts. `containerMode: kubernetes` — a ServiceAccount that may create
pods, plus apiserver egress the NetworkPolicy excludes on purpose. Runner pods carry requests **and**
limits, because a quota on `limits.*` makes the apiserver refuse a pod declaring none and ARC's
default spec declares none.

**The price, stated because a `crds/` directory does not announce it.** Helm installs a subchart's
CRDs once, on first install, and never upgrades them. ARC ships four, so a `helm upgrade` that moves
ARC between versions runs the new controller against the **old** schema and the apiserver prunes what
it does not know, in silence. Apply them by hand first:

```sh
kubectl apply --server-side -f deploy/helm/krow/charts/gha-runner-scale-set-controller/crds/
```

One more thing to check the first time a workflow queues: `arcRunnerSet.runnerScaleSetName` defaults
to the **release** name, so unset, `runs-on:` is `krow`. Set it, and set it explicitly once there are
two — two scale sets that both leave it empty register under one name and fight over the same queue.

### Actions runners belong to ARC, and their history belongs to krow

**krow does not run GitHub Actions runners.** For a while it did — a queued `workflow_job` was
answered with one ephemeral runner Job, whose registration token krow minted as a GitHub App — and
that is removed. Two reasons, and the first is the one that decided it. Registering a runner needs a
registration token, minting one means signing a JWT, and signing cannot be delegated to the kubelet
the way a `secretKeyRef` can: krow had to **read a private key**, which was the single stated
exception to *krow never stores or reads a secret value*, and it had to be running and reachable at
the moment a job was queued, which put it on the critical path of work it does not execute.
Delegating takes both back. The second reason is that
[actions-runner-controller](https://github.com/actions/actions-runner-controller) is simply better at
the job in every direction krow had refused to go: scale-to-zero, warm pools, `container:` and
`services:` support, organisation-level runner groups.

**What ARC has no answer for is memory.** An ephemeral runner pod is created for one workflow job and
deleted the moment that job ends, and its logs, its exit code and the fact that it existed go with
it. So krow watches where it used to launch. Point it at ARC's namespace and every pod that
terminates there becomes an archive row — an *observed* run, one krow did not create and could not
have — readable on a new admin-only **Runners** screen at `/runners`, grouped by scale set, over the
same windows and outcome filters as Activity. Demo mode generates observed runs too, so the screen is
not an empty box on the tour.

```sh
--arc-namespace <namespace>        # or KROW_ARC_NAMESPACE; in the chart, arc.enabled and arc.namespace
```

Empty is the default and means krow observes nothing and the screen has nothing to show, which is the
right reading of "not configured": ARC is a separate product and most installs do not run it. An
empty `arc.namespace` derives `<fullname>-arc` rather than defaulting to a literal, so two releases in
one cluster are two namespaces without anybody deciding.

**krow launches nothing there and holds no grant to.** Its Role in that namespace is `list` and
`watch` on pods and `get` on pods/log. No create, no delete, nothing on secrets — so the worst this
feature can do when it goes wrong is fail to record something. Cancelling an observed run is refused
for the same reason, and would be pointless anyway: ARC would reconcile the runner straight back.
Nor can a mistake here take the product down. The observed informers are excluded from the readiness
gate and reported beside it instead, because a Role missing `list pods` in somebody else's namespace
is an ordinary first-install mistake, and at `replicas: 1` failing readiness on it would remove the
Service and with it the only screen that names the namespace and the verb to grant.

The screen is **admin-only**, and that is a limitation stated rather than a policy chosen. A pod ARC
created carries no owning organisation and has no definition behind it, so no scope can express "your
runners"; mapping a namespace to an organisation would be a guess that fails *open*, showing one
tenant another's CI activity on a page claiming to be scoped.

**The chart still supplies the containment, and deliberately does not supply ARC.** The `arc:` block
creates the namespace with PodSecurity `baseline`, denies all ingress, allows egress to the internet
**minus** RFC1918 and link-local, and puts a ResourceQuota on it — the same boundary the old runner
namespace had and for the same reason: a runner pod executes whatever a workflow file says, so
whoever can open a pull request chooses the code, and a pull request must not be a way into your
network. Set `arc.createNamespace: false` when the namespace already exists, and apply the PodSecurity
labels yourself — Helm refuses to adopt an object another release owns, and an install would fail
naming it. ARC itself is a separate product with its own release cadence, and this release installs
none of it: krow does not own its CRDs and does not pretend to. (The section above adds switches that
*can* install it, added after this one and off by default — what does not change either way is that
the containment is krow's and the runners are ARC's.)

**The one thing this cannot promise, said here rather than discovered later.** ARC may delete a runner
pod before krow has finished reading its output. The run is still archived; its log is recorded as
missing, and the screen says the output is gone and that no retry will recover it, rather than showing
a run with an empty log. That is a race with somebody else's deletion, and the only way to close it
from krow's side would be to hold a finalizer on a pod ARC owns — which is precisely the presence on
the critical path this change exists to remove.

**Breaking — three trigger fields no longer exist, and a custom resource will not tell you.**
`spec.trigger.runnerLabels`, `spec.trigger.poll` and `workflow_job` in `spec.trigger.events` are gone
from the model and from the CRD schema. A `Definition` CR still setting them is **pruned in silence**
by the apiserver: `kubectl apply` reports `configured`, `status.applied` reports `true`, and the
filter you believe is protecting you is not there. This is the same failure that turned an Ansible
job's twelve hosts into none — see the `Inventory` section below, where it is described in full.
Take those fields out of the YAML rather than leaving the apiserver to do it quietly. A definition
that filtered on runner labels keeps its events, its refs and its actions, which are the filters that
still mean something.

**Upgrading.** Migration `0025` narrows `definition_trigger`'s `kind` CHECK back and drops
`definition.trigger_poll`; it is a rebuild-table migration. Runner-label rows are dropped rather than
migrated, because there is nothing left to restore them into. Gone with the feature:
`internal/krow/ghapp`, the runner runtime descriptor, the whole `runners:` block in `values.yaml`
including its GitHub App Secret, and the emitter's image-build relaxation (`spec.security.imageBuild`
and its writable-root-filesystem sibling), which existed only for runner pods and was reachable only
in the runner namespace. No ordinary job's manifests change — there was a test asserting exactly
that, and what it asserted about is what has been removed.

See [docs/RUNNERS.md](../RUNNERS.md) for installing ARC beside krow and for the race above in
detail.

### Fixed — the archive refused every row it did not create

`archive.SourceKindObserved` — "nobody in this product created it, it was found by watching the
cluster" — has been in the model since the archive was written, and no row of that kind could ever
be stored. The table's `CHECK (workload_kind IN ('CronJob', 'Job'))` names krow's own two kinds,
and an observed pod carries the kind of whatever actually owns it: `EphemeralRunner` for an ARC
runner, `Pod` for something unowned. Every insert was refused. `source_kind` had been widened to
admit `'observed'` when the concept was added; `workload_kind` had not, and nothing exercised an
observed row against a real database, so the test suite never noticed.

Migration `archive/0003` makes the constraint conditional rather than wider: a `krow.definition`
row must still be a `CronJob` or a `Job`, because anything else there is a bug and this is the last
place it can be caught, while an observed row takes whatever the cluster says. Enumerating the
kinds is not an option — an owner may be any custom resource anyone installed — and this archive is
shared with KubeCron, which watches clusters krow never sees. SQLite cannot alter a CHECK, so the
table is rebuilt with all six of its indexes; no table references `execution` by foreign key, which
the migration's own test proves rather than assumes.

### Fixed — a busy archiver lost runs, not just their logs

Found by measuring the ARC work against a real cluster, and it was never about ARC: it has been
true of every krow job since the archiving watcher shipped.

The watcher bounds how many pod logs it streams at once — four — because one slow kubelet used to
stall every other capture behind it. When all four slots were busy it dropped the delivery, on the
reasoning that the next informer resync would re-deliver the pod. That reasoning was sound and the
implementation was not: writing the execution row happened *behind* the same slot as streaming the
log, so a dropped delivery lost the entire run. No row, no history, and nothing anywhere saying a
run had gone missing.

How much depends entirely on how chatty the job is. With about 14 KB of output per pod, nothing was
lost at any burst that could be produced. With about 360 KB, five identical runs of fifty pods lost
6%, 46%, 42%, 6% and 10% — the unpredictability being worse than the rate. With about 3.6 MB, which
is an ordinary CI log, **three runs in four were never archived**.

The row is now written outside the capture bound: with every slot busy it is recorded on the spot
without its output, as "not captured yet" rather than as "no output", and a later delivery upgrades
it. A pod deleted before anything could read it is now recorded too, with its output marked missing
— the watcher had no delete handler at all, and the field the archive carries for exactly that case
had never been set by anything. **A busy archiver now costs a run its logs and never its existence.**

Two things this deliberately did not do, both measured rather than assumed. It did not raise the
bound: sixty-four slots cleared fifty pods and gave back only half the loss at two hundred, because
capture time rises as the apiserver saturates. And it did not add a queue — that would be state
between a run happening and a run being recorded, which is the one thing this product refuses to
hold. The change is where the write happens, not how hard it retries.

If you have been running krow with verbose jobs, runs that were absent from history will simply not
come back; there is nothing to recover them from. From this version on they appear, some of them
with their output recorded as missing rather than shown.

### Three forges, one direction — and a source that can follow a branch

**Deliveries come in, and krow makes no outbound request to a forge at all.** `POST
/hooks/{github,gitlab,bitbucket}/{job}`, one endpoint each. Everything below the decode is shared —
the fork refusal, the branch-deletion refusal, the full-SHA refusal — because three copies of the
three checks standing between an outside contributor and a machine SSH key would be three chances to
drift. What differs is how a delivery proves itself: GitHub and Bitbucket sign the body and disagree
only about the header name, GitLab sends the secret itself in `X-Gitlab-Token`.

The per-definition secret is derived from the instance secret, the definition **and the engine**. That
separation is what makes GitLab's weaker scheme safe to offer beside the other two: anyone who can
read one GitLab delivery holds that value, and if it were also the HMAC key for the signed routes,
reading a plaintext header would buy the ability to forge signed deliveries. GitHub's derivation is
unchanged, because hooks configured under it are already pasted into repositories.

**There is no Git screen, no forge connection and no API token**, and that is a subtraction rather
than a gap. A definition could only pin a commit, so something had to turn a branch into one — and for
a while that was three API clients, a registry of connections, a screen at `/git` to configure them, a
token per forge and a poller. `git fetch origin "$KROW_GIT_REVISION"` accepts a branch name, so the
clone container resolves the branch tip itself, on **every** occurrence including the scheduled ones:
`kube-controller-manager` creates that Job from a template baked days earlier, and krow may not be
running at all. The only component present at every occurrence is the pod, so the pod is what
resolves.

- **A repository says which of the two it means** — pin this commit, or follow this branch — and a
  definition copies the kind along with the value when it picks that repository up. Pinning is still
  the default and still the right answer for an operational job: the same definition running different
  code on different days is exactly what a pin exists to prevent.
- **The archive records what Kubernetes did rather than what krow intended.** The clone container
  prints the commit it checked out, and the archiving watcher reads that line out of the bytes already
  streaming to the day shard, so a run carries the revision it actually built. That closes a gap older
  than this change — an execution row had no revision field at all — and it is why following a branch
  makes the history sharper rather than vaguer.
- **No button asks a forge anything**, including the Refresh button the definition page briefly had.
  Asking would need a credential krow must never read, and it answers a question the repository screen
  now answers from the archive: the commit the last run really used.

The honest cost is that **polling is gone in both meanings it ever had** — asking where a branch
points, and asking whether a workflow job is queued for our runners. An instance a forge cannot reach
receives nothing, and no setting inside the cluster changes that; a webhook is the only inbound
trigger. Schedules are unaffected, because a schedule is a CronJob and Kubernetes owns it.

**One event is not one delivery, and the arithmetic is invisible.** A `pull_request` arrives `opened`,
then `synchronize` on every push, then `closed`, so a definition matching on the event name alone runs
three times for one pull request — every delivery green in the forge's log, because the hook is
configured correctly and krow is answering it correctly, and nothing on any screen saying a job ran
three times for one cause. `trigger.actions` is the filter, and validation refuses an action filter
that names no events, because an action name means nothing on its own. Actions are normalised across
the three forges: GitHub's `action`, GitLab's `object_attributes.action`, and Bitbucket's event-key
suffix.

`KROW_WEBHOOK_SECRET` is the name of the one instance secret, since it is no longer GitHub's alone;
`KROW_GITHUB_WEBHOOK_SECRET` still works and the chart still sets it.

**Upgrading.** Migration `0024` drops the `forge_connection` table, and the rows are not preserved
anywhere: every column was configuration for a subsystem that no longer exists, there is nothing a
future version could restore them into, and an operator who wants the values has them in the chart
where they typed them. `--github-hosts`, `KROW_GITHUB_TOKEN`, `KROW_FORGE_TOKEN_*` and the chart's
forge block are gone with them — a values file still setting those renders nothing and says nothing,
so take them out while you are there. Archive migration `0002` adds the revision column, empty for
every run archived before it, which reads as "not known" rather than as a commit nobody checked out.

### A package cache per organisation

**The chart can create one `ReadWriteMany` PVC per organisation**, mounted by that organisation's
jobs as the package manager's cache — pip, npm, go modules, gem. `ReadWriteMany` is a requirement
and not a preference: two jobs of one organisation run at once and land on different nodes, and
`ReadWriteOnce` means one *node*, so the second pod sits Pending until its deadline fires — which
presents as a job that timed out rather than as a scheduling error.

krow does not create the claim and does not check that it exists. The chart makes it and prints the
name; an administrator pastes that name onto the organisation. Deriving it from the organisation's
own name would have been a claim krow *assumed* existed, and a pod with a missing claim is the
Pending failure above with nobody to blame for it.

The claim lives on the organisation and not in the spec, exactly like the NetworkPolicy requirement:
a fact about who owns a job must not enter the spec hash, or moving a definition between
organisations would re-emit its manifests and read as drift. A definition naming its own cache keeps
it — that one is in the spec because an author chose it — and the organisation's fills in behind it.

Two things it deliberately does not do. **Container images are not in it**: they are pulled by the
kubelet into the node's image store, and the lever for those is `registry.mirror`. **Ansible
collections are not in it either**: `ansible-galaxy` has no download cache to point at, because
installing *is* downloading — the catalog says so, the form already refuses a claim against a runtime
that declares none, and mounting a volume nothing writes to would be a cache in name only.

### A job declared by a custom resource says so

`--crd-authoring` has let the screens rewrite a `Definition` CR since it shipped, and nothing said
which jobs those were: a CR-managed job an operator could edit looked exactly like one authored on the
screen, right up to the moment a GitOps controller reverted the change. The Definitions list now marks
them, and the definition page and the edit form carry one sentence naming the resource and saying that
a save reaches it — and that whatever is in git wins on the next pass if something reconciles it. The
read-only case is unchanged and the two are never shown together: one says the form cannot be saved,
the other says what a save also changes.

### The interface

**The stylesheet is rewritten.** A calmer palette, a consistent radius and elevation scale, pill
navigation, lighter table rules, and notices as a tinted panel with a coloured edge rather than a
solid block — a full-width solid tint was the loudest thing on the page. Every selector the screens
use is kept, so the markup did not have to move; both themes were checked in a browser rather than
reasoned about.

### Added — `Inventory` is a custom resource, and a job that targets nothing is refused

Both halves of this are one report from a real cluster, one day after inventories became objects: an
Argo-managed `Definition` went quiet. Its CR still carried the old `spec.inventory` block, the new
schema no longer declares that field, and **a structural schema prunes what it does not know without
saying anything**. What krow stored was an Ansible job naming no hosts. It applied. `status.applied:
true`. Twelve hosts in git, zero in the cluster, and a launch would have run against ansible's
implicit localhost, touched nothing and exited 0.

- **`Inventory` is a CR**, so a fleet can be declared in git again — host list and host keys in one
  file, which is possible precisely because neither is a secret. The design hole it closes is that
  `spec.inventoryRef` named something only a screen could create, which no GitOps install can do. It
  jumped ahead of `Project` in the roadmap for that reason: a missing `Project` CR is inconvenient, a
  missing `Inventory` CR meant a declared job silently did nothing.
- **A definition on a runtime that takes a host list must name one.** The product already held that
  "a play that silently runs against no hosts is worse than a refusal"; it just never enforced it. An
  explicit `command` is the escape for a `hosts: localhost` play — krow does not read the code it
  runs, so the author says so by owning argv rather than krow guessing.
- **The CRD schemas are walked against their models**, all three now. That walk is the only defence
  against a pruned field, since nothing else reports one.

**Upgrading.** `crds/` is installed on first install and **never upgraded by `helm upgrade`** — that
is Helm's documented behaviour. Apply the new one by hand:

```sh
kubectl apply -f deploy/helm/krow/crds/krow.dev_inventories.yaml
```

Then, in each Definition CR, replace the `inventory:` block with `inventoryRef: <name>` and declare
the fleet as an `Inventory`. A definition naming an inventory that does not exist fails its apply by
name — the silence is gone in both directions.

### Changed — host keys belong to the inventory and the repository, not to a credential

Two reports from one cluster said the same thing: *"I followed the doc and it still fails."* A play
failed against every host with `Host key verification failed`, every fingerprint in the file correct.
The first cause was a browser's line endings; the second was the keying — `ssh-keyscan edge-01` records
the alias, ssh looks up whatever `ansible_host=` says. Both were fixed. Neither could be *diagnosed*
from inside the product, and that is the thing this release changes: `known_hosts` lived in a Secret,
krow never reads one back, so no screen could ever say a stored file was wrong.

A host key was never a secret. Every client is handed one on connect. Keeping it where krow could not
read it bought nothing and cost the only thing that mattered.

- **Inventories are a library object**, on their own screen beside Repositories and Credentials. One
  object holds the host list *and* the host keys for it, in a ConfigMap. A definition picks one
  instead of carrying its own copy, so adding a machine to a fleet is one edit rather than one save
  per job that runs against it.
- **The scan asks for no hosts.** It reads them from the inventory, through the same parser that
  decides what ansible connects to — so an entry keyed on a name nothing looks up is not a mistake the
  form can produce. Nobody types the host twice. The repository form does the same for the forge it
  clones from, deriving the target from the clone URL.
- **Coverage is computed, not recorded.** The old check compared a host list against patterns derived
  at the moment a Secret was written, and had to *abstain* wherever that record was missing. Both
  files are readable now: it either passes or names the machines nothing speaks for. An abstention on
  a security check is one people stop reading.
- **A credential carries no host key at all**, and the two SSH types became one. `git-ssh` and
  `machine-ssh` were split so each picker could refuse a key registered for the other purpose; that
  bought less than it cost in duplicate registrations. `ssh`, `generic`, `git-token` and
  `vault-password` remain.
- **A clone over ssh is refused without a host key for its own URL**, at the form and again at the
  emitter. `accept-new` was not the answer: accepting an unverified key is how a clone trusts whatever
  answered the DNS lookup.

**Upgrading.** Migration 0017 converts every definition's inventory into an object of its own and
merges the two SSH credential types. It cannot carry the host keys over — they were in a Secret — so
**every converted inventory arrives empty and needs one scan**, and every ssh repository needs its
forge key scanned once. Both are one button. It is also the first time the product can show you what
it wrote.

### Fixed — a restart could crash-loop against a healthy cluster, over a clock

krow asked the API server for its version once at startup and exited if that one attempt failed. On a
real cluster it did, twice in seven seconds, with `reach api server via https://10.96.0.1:443
(in-cluster): the server has asked for the client to provide credentials` — a sentence that reads like
a missing ServiceAccount and was nothing of the kind. Nothing was misconfigured, and the third
container start twenty seconds later worked with the same token against the same apiserver.

The cause is worth stating because it is invisible from krow's logs. A service account token is a JWT
carrying the time it was issued, and the apiserver validating it allows one minute of clock leeway.
One of the three control-plane nodes was **79 seconds slow**, so for the first ~19 seconds of its life
every token was *not valid yet* to that node — and one request in three was balanced onto it. Fix the
clock, and this cluster's real remedy is NTP on that node. But a client that turns somebody else's
clock skew into `CrashLoopBackOff` is a client that hides the reason behind a restart count, which is
the failure mode this product refuses everywhere else.

- **The startup probe now retries for up to 60 seconds** before giving up, logging each refusal with
  the host and the reason, and failing at the end with exactly the error it always produced. Waiting is
  not tolerating: an apiserver that never answers still stops the process.
- **The chart grows a `startupProbe`**, because the liveness probe would otherwise have killed the
  container at roughly 55 seconds — part-way through the wait it exists to allow — and put the crash
  loop back under a different name. A test asserts the probe's budget covers the constant, so raising
  one alone fails the build.
- **The version is read once**, not again by `main` immediately afterwards: the second call was a
  second roll of the same dice.

### Added — a git event can now run the commit it carried, and the hook is configurable

The webhook that launches a definition on a push has existed since the forge integration shipped, and
three things about it were wrong for a pipeline. It appeared on **no screen at all** — the route was
configured by reading source. Every delivery of every subscribed event launched, because the only filter
was GitHub's own event list, and GitHub's hook settings cannot filter by branch, so "run on main" was
not expressible anywhere. And the payload's ref was read and deliberately ignored, so a push ran the
definition's **frozen** revision: a signal saying *go* rather than a request to test what arrived. For an
operational job that is right. For CI it is not what anybody means.

- **A Triggers block on the definition**, in the *When it runs* step beside the schedule, because it is
  the third answer to that step's own question. It shows the payload URL and the secret to paste into
  GitHub, and it takes the accepted events and the accepted branches and tags. Ref patterns match both
  spellings, so `main` and `refs/heads/main` both work; `release/*` takes a set of branches and
  `refs/tags/v*` takes tags only. A delivery that does not match answers **200** with the reason — not a
  4xx, because the hook is correctly configured and a red delivery for every ordinary push trains people
  to ignore the colour.

- **`spec.trigger.followRef` runs the commit the delivery carried.** Off by default, and the default is
  the point: with it on, *whoever can push to that repository chooses the code this job runs*. That is
  what continuous integration is, and it is the opposite of what every other guarantee here says, so it
  is a per-definition decision recorded in the spec and shown on the definition page. It requires a git
  source and a non-empty ref list — "follow whatever arrives from anywhere" has to be written as `*`
  rather than obtained by leaving a box empty. Only `push` and `pull_request` carry a commit; any other
  event is refused rather than quietly running the pinned revision while the screen says otherwise, and
  a branch deletion is ignored because forty zeros is not a commit.

  The commit that ran is recorded on the pod as `krow.dev/revision`, and the definition's **spec hash
  does not move** — a push is not an edit. That took a specific shape to get right: the override travels
  beside the spec through `LaunchRequest` → `BuildInput` → `CodePlanInput` rather than being written into
  `spec.Code.Git.Revision`, because the hash is taken from the spec and a rewritten one would stamp a
  hash matching no stored definition, reporting drift on a job nobody had edited. `GitSource` is a
  pointer, so the naïve version would also have mutated the caller's definition.

- **The webhook secret is now derived per definition** and no longer the instance secret itself. The URL
  is what names the job, so one shared value meant that whoever held the secret pasted into a harmless
  report's repository could re-point a hook at the job that deploys production — and repositories hand
  that value to whoever administers them. It is an HMAC of the instance secret over the definition's
  identity: derived and never stored, so there is no column to leak, the screen can show what to paste,
  and rotating one instance value rotates every hook.

- **[docs/TRIGGERS.md](../TRIGGERS.md)** — both halves, including a GitHub Actions workflow that
  computes the signature and is meant to be copied. It also says plainly what this is not: krow is not a
  self-hosted Actions runner and does not execute workflow YAML. If that is what you need,
  actions-runner-controller does it properly, beside krow.

**Breaking, and free right now.** Every hook already configured in a forge has to have its secret
replaced with the per-definition value from the Triggers block. Nothing has been released, so no
installation outside a development one can be affected — which is exactly why this was worth doing now
rather than later.

### Added — a credential in use can be deleted, and everything krow writes says whose it is

- **Forgetting a credential is no longer refused because a job references it.** The old refusal was the
  wrong shape: a credential that is *already* wrong — a leaked key, a closed account — could not be
  removed until every job using it had been edited first, which is the moment somebody most wants it
  gone. Nothing running breaks, because a pod that has started already holds the material, and nothing
  in the cluster changes. So the consequence is stated *before* the button instead — each row lists the
  jobs that use it — and a delete that would break jobs takes a second, explicit press. The definitions
  then report it themselves: `derivedStatus` has said *"references credential X whose Secret Y no longer
  exists"* since it was written, and this refusal was what made that message unreachable.

- **A runtime credential binding now counts as using a credential**, which is a fix in the worst
  direction. `DefinitionsUsingCredential` read secret refs and the git column and not
  `definition_credential`, so the SSH identity an entire playbook logs in with was the one reference it
  could not see — forgetting it was permitted silently, while forgetting a credential merely mounted as
  a file was refused. Exactly the wrong way round, and latent since migration 0011.

- **`krow.dev/organisation` on everything krow writes**: emitted CronJobs, Jobs, ConfigMaps and
  NetworkPolicies, credential Secrets, and project mirror ConfigMaps. So
  `kubectl get all,secret,configmap -l krow.dev/organisation=<id>` is one team's whole footprint, and a
  screen can say an object belongs to the caller's organisation before offering to delete it. The value
  is the organisation's id, not its name, so a rename does not detach a team from its own selector; the
  label is absent rather than empty when there is no owner.

  **It is attribution and not isolation, and the code says so where it is defined.** A label does not
  stop anybody holding `kubectl` from touching the object — only RBAC and namespaces do — and every
  object still lands in one jobs namespace shared by every organisation. Per-organisation namespaces are
  the change that would isolate, and this is not it. Saying that plainly matters here more than usual:
  a label that reads like a fence is the same "control that is sometimes theatre" the NetworkPolicy
  default was made off by default to avoid. Within krow the boundary that *is* enforced is unchanged and
  already worked — every read and every delete takes `model.Scope`, so one organisation cannot see or
  forget another's credential.

### Fixed — three defects in Scan hosts, all found by deploying it

The feature shipped with a full test suite and did not work. Every one of these was invisible from
inside the process, which is the same lesson as the ten defects below.

- **The button did nothing on any instance with authentication on.** `hx-params` was added to stop the
  scan carrying the private key to its own route, and it filtered out `csrf_token` as well — which
  `Guard` requires on every POST. The refusal is a 403 that htmx swaps nowhere, so the control was inert
  with no error visible on the page. It passed every test because those call the handler directly, and
  it worked in local runs because with `--auth` off no token is expected at all. The regression test now
  drives the real `Guard` and builds its request body from the field list the rendered button actually
  sends, so shortening that list fails the build.

- **An RSA host key was never collected, and an RSA-only host reported as unreachable.** Asking for
  `ssh-rsa` gets nothing from a modern server: OpenSSH 8.8 onwards disables that signature algorithm, so
  a real sshd publishing three host keys returned two — and where RSA is the *only* host key, every
  algorithm failed and the screen said "did not answer before the timeout" over a host that had answered
  perfectly well. `rsa-sha2-256` and `rsa-sha2-512` are now asked for, results are deduplicated by
  fingerprint since all three names reach one key, and the entry is written as `ssh-rsa` whatever was
  negotiated — the key type is what OpenSSH matches on, and a line under the signature name would be
  looked up by nobody.

- **The button sat welded to the input.** `.f` is `display:block`. The `.withbtn` class already existed,
  unused, from the resolve control that was removed.

### Added — known_hosts stops being a paste

Reported from a real cluster as *"failed to connect to host via ssh: Host key verification failed — I
followed the doc and it still fails"*, for the second time. The CRLF fix before this one was real and
was not the whole story: the remaining failure is a known_hosts that is **keyed on the wrong string**.
`ssh-keyscan edge-01` records the inventory alias, ssh looks up whatever `ansible_host=` says, and the
play fails against every host with a credential whose every fingerprint is correct. Nothing in the
product could contradict it, because krow never reads back a secret it wrote — so no screen could ever
say the file was keyed wrongly, and every diagnosis landed on the operator's file.

Three changes, and the third is the one that makes the other two matter.

- **Scan hosts, on the credential form.** Type the addresses, press the button, and krow connects to
  each on port 22, takes the host key it offers and abandons the handshake before authenticating. The
  fingerprints come back in a table above the box, the box comes back with the lines already in it,
  and nothing is stored until the form is saved. The entry is keyed on the string that was asked for,
  which is the whole point: it is the same string the play will look up. Not offered where it cannot
  work — no scanner is wired unless `krow.allowSecretCreation` is on, and never in demo mode, where
  inventing a fingerprint under *"check these before you save"* is the one piece of fake data that
  mode must not produce.

  This does not change the trust model and the screen says so. A scan trusts whatever answered the
  address, exactly as `ssh-keyscan` at a terminal does; comparing the fingerprints against what the
  host's owner published is the only step that verifies anything, and it is a step only a person can
  take. What makes it defensible is that it happens **once**, at registration — a job pod is fresh
  every run with no persistent known_hosts, so `StrictHostKeyChecking=accept-new` there would be
  first contact every time and would verify nothing at all.

- **The wrong paste is named at the boundary.** A private key, a public key, an `authorized_keys`
  line or a list of bare hostnames in the known_hosts box is refused with what it looks like instead
  — and on a rotation, refused *before* the old Secret is deleted. This is the only value on that form
  whose content krow checks, and the asymmetry justifies it: krow writes it once and can never look at
  it again, so a mistake here is invisible for ever after and surfaces only as a failed play.

- **A definition is refused when its credential does not speak for its inventory.** The host patterns
  a known_hosts vouches for are recorded when the value is written — they are public data, since every
  client receives a host key on connect — so the authoring form can compare them against the addresses
  the play connects to and refuse with the hosts named: *"nothing in it speaks for 10.42.7.11 and
  10.42.7.12"*. That turns the original failure from a pod log into a form error naming the fix.

  It stays silent whenever it cannot be sure, which is the discipline a check that refuses saves has
  to keep: a credential registered before patterns were recorded, a pattern the matcher cannot read,
  an inventory that does not parse. Hashed known_hosts files are matched rather than abstained on —
  `HashKnownHosts` is the default on Debian and Ubuntu, so a file copied out of a working `~/.ssh` is
  usually hashed, and giving up on those would have made the check decoration. Where coverage is not
  known the credential's own form says so, because the alternative is a clean save reading as a
  verified one.

**Two things to know before upgrading.** A Secret written before the CRLF fix still holds those bytes
and the credential has to be rotated once — unchanged from the previous release, and rotating it now
also records its coverage. And the chart opens egress on TCP 22 from krow's pod
(`networkPolicy.allowHostKeyScanEgress`, on by default) because the addresses to scan come out of a
form and no narrower rule can be written in advance. That is genuinely open and is stated plainly
rather than dressed up; narrowing it to a declared set is a follow-up. What bounds it today is that
the port is fixed by the scanner and not settable from a request, that the route needs the author
role, and that the scanner does not exist unless credential registration is enabled. Set the value to
`false` and the form says to paste the output of `ssh-keyscan`, which is how it worked before.

### Fixed — ten defects found by driving the product on a real cluster

A throwaway release was installed on a real Kubernetes (auth off, secrets writable, CR authoring on)
and every screen was exercised against a real apiserver: five credential types, repositories,
definitions, an Ansible job with an inventory, a machine credential and a vault password, real pods,
and `Definition`/`Runtime` custom resources applied with `kubectl`. Ten things were wrong. None of
them was reachable by the test suite, and four of them were invisible from inside the process.

- **A job frozen in check mode ran for real.** The definition page's **Run now** skips the launch
  screen when a job has no *parameters* — but a runtime's promptable options are also things that
  screen collects, and `LaunchOptions` wrote an empty override for every one of them, which
  `EffectiveOptions` then applied over the definition's frozen value. So an Ansible job saved with
  `--check`, `--limit local`, `-v` and `--forks 5` launched with none of them: for Ansible, the
  difference between a dry run and changing every host in the inventory. Two argvs from one definition
  proved it. The launch form now carries a marker that says the body came through the prompt, so a
  submission that skipped it overrides nothing; and Run now goes through the prompt whenever there is
  anything to ask.

- **The library's mirror into the cluster was frozen at first registration.** The chart grants
  `create`, `patch` and `delete` on configmaps and deliberately not `update`, while the mirror's
  already-exists branch called `Update` — so every repository edit was refused by the apiserver
  (`cannot update resource "configmaps"`), logged, and silent, leaving the cluster's copy of a
  repository describing it as it was first registered. Latent until repository editing shipped
  earlier the same day. It patches now, which needs no permission the operator has not already given.

- **An inventory typed on the screen reached the cluster with CRLF.** The third textarea, and the one
  that was missed: the snippet is normalised and every list goes through `lines()`. So every host
  *variable* ended in a carriage return — `ansible_connection=local\r` is not the `local` plugin, and
  the same play took 40 seconds attempting SSH with the CR against 8 without it.

- **The Ansible runtime could not run a `connection: local` play at all.** The descriptor set
  `ANSIBLE_LOCAL_TEMP` (the controller's scratch space) and not `ANSIBLE_REMOTE_TMP` (the target's),
  so every task resolved `~/.ansible/tmp` to `/.ansible/tmp` — the emitted pod's uid has no home and
  its root filesystem is read-only — and failed with *Failed to create temporary directory* followed
  by advice about `ansible.cfg` that has nothing to do with the cause. `hosts: localhost` is how
  Ansible talks to a cloud API through a collection, which is half of what people write plays for.
  Before: `ok=1 unreachable=1`. After: `ok=2 changed=1 unreachable=0`.

- **A job page asserted a NetworkPolicy that was not emitted.** The sentence under the inventory said
  "the job's NetworkPolicy admits SSH (22) to these hosts' addresses" unconditionally, three lines
  below an Egress row correctly reading *recorded, not enforced*. The same page told both stories at
  once, which is the one failure this product says it is least willing to ship.

- **Refusals spoke about objects and fields that were not on the screen.** Registering a credential
  named `Git-Docs-Token` was refused with *"invalid **definition**: name: …; **secretName**: must be a
  lowercase DNS label"* — the wrong noun, and a derived field no form renders, so one mistake read as
  two and the second could not be corrected. Submitting the form empty produced **four** messages,
  three of them naming `keys`. Now: one sentence, the right noun, and the derived Secret name is only
  mentioned when it is the actual problem (a valid name too long for the 63-character budget).

- **The credential form collected no display name or description**, while the handler had read both
  since it was written — so a credential could only acquire them by being registered and then edited.
  The same defect the repository form had until earlier the same day.

- **A credential's key list was stored in random order**, because `SecretValues.Keys()` iterated a map.
  The same credential rotated twice showed a different order each time, on two screens, for no reason
  a reader could infer.

Two documentation claims were also corrected, both about the custom resources and both found by
applying real manifests: **a catalog file is not applicable as a `Runtime` CR** — Kubernetes owns
`metadata` and refuses the five identity fields the files keep there, which is why the CRD schema puts
them under `spec` and `RuntimeFromUnstructured` bridges the two — and a Definition CR naming a Secret
is **refused** by the apiserver rather than pruned, which is stronger than the invariant table claimed.

### Fixed — three things on a saved job could be added and never removed

Reported as *"whether it is a note or a recipient I cannot leave a field empty — I want to clean a
note and it is not possible"*, then *"I still cannot delete a secret, and I cannot save even with
everything filled in"*. Three independent defects, each of which made one part of a definition
permanently un-editable.

- **Clearing a row now removes it.** The × on a repeatable row appears only on a row added in the
  current session — deliberately, because a × on a row loaded from the saved definition would delete
  standing configuration with one press and no confirmation. What that leaves for an existing row is
  the instruction the screen gives, *clear the fields and save*, and that instruction did not work:
  nothing dropped the blank row, so it reached validation and came back as "name is required" — an
  error on the row the author was trying to be rid of. A secret reference, an environment variable or
  a question could be added to a job and never removed again, by anybody, on any screen. A row whose
  every typed field is blank is now dropped at decode time. Judged on the typed fields only: `type`,
  `required` and `target` are selects, which always submit something.

- **A row with no credential chosen no longer steals the next row's key.** The key picker was rendered
  `disabled` until a credential was picked, and a disabled control is absent from the submission —
  which is exactly the hazard the decoder's own comment warns about for checkboxes, since rows are
  paired positionally. So that row contributed no key and every later row's key shifted up by one: the
  completed row lost the key it had chosen and was refused, while the empty row above it kept a key it
  never chose and stopped being empty. Two refusals, neither about anything the author had done —
  this is the "I filled everything in and it still will not save" half of the report. The select is
  now enabled with a single placeholder option, so every row submits every column.

- **Turning notifications off no longer needs a field you cannot clear.** `NotifySpec.Validate`
  refuses a target with the condition `never`, because a target that notifies nothing means somebody
  believes they configured alerting; and the target picker offers only the configured names, with no
  empty entry, because a name typed by hand is a dangling reference. Both are right, and together they
  lock the job: choose a target once, and setting the condition back to *Never* is refused — with the
  error on the condition, while the field to clear to satisfy it has no empty option in it. The form
  now drops the target when the condition is `never`, which is true in every case; the rule still
  guards the shape a custom resource or a crafted POST can reach.

### Fixed — SSH jobs failed with "Host key verification failed" whatever you pasted

- **A browser posts a textarea as CRLF, and krow wrote those bytes straight into the Secret.** So
  `known_hosts` and `ssh-privatekey` carried a carriage return on every line however they were pasted.
  OpenSSH parses known_hosts line by line, which puts the `\r` inside the base64 key blob: the entry
  matches no host, the job pod sets `BatchMode=yes` so nothing can prompt, and **every Ansible play
  failed against every host with `Host key verification failed`** — with a known_hosts that was
  correct. The private key kept working, because PEM was defined with CRLF, so authentication
  succeeded and only the host key check failed, which reads like a known_hosts you got wrong. And no
  screen could contradict that: krow never reads back what it wrote, so a malformed stored secret is
  invisible by construction.

  Line endings are now normalised where the value enters — the one boundary that knows it came from an
  HTML form — and a multi-line value gains the final newline OpenSSH requires of a key. Single-line
  values are untouched: a password is bytes, not text. **A credential registered before this fix still
  holds the carriage returns and has to be rotated once** (fill in every key the type requires; the
  Secret is replaced whole).

  Host key checking itself is unchanged and stays on: prompting hangs a batch pod until its deadline,
  and disabling it trusts whatever answered the DNS lookup. Relaxing it is a runtime descriptor
  decision — a copy of `ansible-2.21` under another name — not a per-job flag.

### Changed — help is a dot you click, per field, and the global switch is gone

- **The "Show help" toggle in the header is removed, along with all of its machinery** — the hidden
  checkbox, the sibling selector that reached every explanation on the page, and the localStorage that
  remembered the choice. A mode was the wrong shape: it asks for a decision about every explanation on
  a screen before you have read any of them, so the two states are a wall of prose or none at all, and
  getting the one sentence you wanted costs you the other twenty.

- **Every explanation now has its own `i` next to the thing it explains, and clicking it opens that
  one sentence.** Click, not hover — hover is what the original `title` tooltip did, and it does not
  exist on a touch screen. It is a native `<details>`/`<summary>`, so it needs no JavaScript, works
  from the keyboard, reports its own expanded state to a screen reader, and the text is real content
  in the page whether it is open or shut. Several can be open at once, and nothing is remembered: an
  open disclosure is a glance, not a setting.

  The dot sits on the label's line while closed and takes the full row beside its sentence while open.
  `display: contents` would have kept it in place with only the text moving — it does not work, Chrome
  151 renders the content of a `display: contents` details even when closed, measured rather than
  assumed.

  The runtime tiles were the one screen that printed its hints inline rather than through the shared
  component. That was invisible while a global switch hid them; with per-item help it made every tile
  three paragraphs tall, so they now carry the same dot as everything else and read as a fact list
  until asked.

### Changed — explanatory text uses the width of the page

- **Every note, hint and help sentence now fills its container instead of stopping at 70 characters.**
  The caps were 60–90ch, which is the classic measure for *body* prose — a page of it, read top to
  bottom. Nothing in this product is that: these are captions of one to three sentences sitting beside
  the control they explain, inside a card as wide as the page allows. At 12px a 70ch cap is about 490px
  of an 1130px card, so a caption broke mid-clause — *"It is never shown and cannot be:" / "krow does
  not read back what it wrote"* — with half the card empty beside it. A caption that wraps three times
  where it could wrap once is harder to read, not easier. The container is the measure now, so the same
  sentence is one line on the credential form and three inside a narrow column of the authoring grid
  without any rule knowing about either. `.formgrid .note` had already reached this conclusion for the
  authoring form on its own; this is that decision made general. The one deliberate exception is the
  centred sentence in an empty state, where a narrow measure *is* the layout.

- **A description in a table wraps, and the row's actions stopped stacking.** `.grid` is nowrap, which
  is right for a feed of short values and wrong for the sentence under a repository's or a credential's
  name: the Name column was sized to the longest description in the table, the table became wider than
  its card, and every consequence landed at the far end of the row — a horizontal scrollbar under a card
  with room to spare, the Credential column vanishing under the sticky actions cell, and that cell
  squeezed to about 130px of the 200px its buttons need, so *Forget* dropped onto a line of its own on
  every row. The prose wraps at spaces (`.break` on a clone URL no longer splits the note under it
  mid-word), and the actions cell may not be squeezed below one line of buttons above 720px.

### Added — a job a manifest declares says so before you press Edit

- The refusal itself is not new: a definition declared by a `Definition` custom resource has been
  read-only on the edit form since CR authoring shipped, with the save button gone and the POST refused
  server-side. What was missing is that the *job page* — the page carrying the Edit button — said
  nothing at all, so the sequence was open the job, press Edit, read the form, look for Save, find
  nothing. The absent button is the consequence of a fact about the job, and the fact now appears where
  the decision is made, from the same function the edit form uses so the two cannot disagree about why.
  Edit stays clickable on purpose: reading the spec of a job git owns is exactly what somebody does
  before changing it there.

### Added — a registered repository can be corrected

- **Repositories are editable.** Every screen could add one, open one and forget one, and none could
  change one — so a wrong URL, a default branch that had moved from `master` to `main`, or a
  repository that had become private and now needed a credential could only be fixed by *forgetting*
  the row and registering it again. Forgetting takes the name with it, and the name is what every job
  authored from that repository recorded as where it came from. Since the job form's picker became the
  only way to choose a git source, an uncorrectable row had become an uncorrectable job.

  Two things the screen says out loud, because the intuitive reading is wrong in both places. The
  **name cannot change** — it is the jobs' provenance and the name of the mirrored ConfigMap — so it is
  shown as a fact with the reason beside it, rather than as a box that refuses. And an edit **does not
  reach the jobs**: a definition copies the URL, the revision and the resolved credential into its own
  spec when it is saved, which is what makes an emitted manifest reproducible, so this changes what the
  *next* job authored from the repository starts with and nothing already in the cluster. The
  repository's own page lists the jobs to save again. Ownership is not editable either: a transfer is
  not a correction, and `store.UpdateProject` has no column for it.

  One case the form is explicit about rather than papering over: a repository whose credential is no
  longer in the library — forgotten, or owned by an organisation the reader cannot see — cannot be
  offered by the picker, so the picker reads *None — public repository*. That is one save away from
  becoming true, so the form names the missing credential instead.

### Fixed — editing a credential

- **A credential's display name and description could not be edited on its edit screen.** They
  rendered through the form helper's non-editable branch — a greyed-out box plus a hidden field — which
  belongs to the definition form, where the same helper renders a name baked into every emitted object.
  Neither of these reaches a manifest, and the handler has always read both out of the submission, so
  the screen whose whole reason for existing is "this credential is wrong, here is the correction"
  collected two values nothing could change. A credential registered without a display name showed two
  empty grey boxes, which reads as a page that failed to load rather than as one refusing an edit.

  A **value** still cannot be edited, and that is not the same defect: krow cannot read back what it
  wrote, so there is nothing to edit *from*. It can only be replaced, and the form says so — dots mean
  a value is on record, and filling in any field rewrites the whole Secret, so every key the type
  requires has to be filled in. That refusal is unchanged.

- **The credential edit screen rendered nothing at all without `--allow-secret-creation`.** The whole
  form was inside that condition, while the handler's own refusal on that path says "The description
  and display name can still be changed". The screen and the handler disagreed and the screen was the
  pessimistic one: a typo in a description was permanent on any instance that could not write Secrets.
  Only the *Replace the values* half is gated now — which is the distinction that flag actually draws.

- **"Credential registered." after editing one.** Both edit paths reused the creation message, so the
  question somebody had just asked — did the material change? — went unanswered. A text-only save now
  says nothing reached the cluster; a rotation says the Secret was rewritten under the same name and
  needs no job to be re-pointed.

### Fixed — the 2026-08-03 audit pass

- **Forgetting a job or a repository deleted it from any organisation.** `deleteDefinition` and
  `deleteProject` deleted by id with no scope check, so an author in one team could destroy another
  team's definition or repository given its id. `deleteCredential`, in the same file, had always
  resolved through a scoped read first — which is why this survived two audit passes: every *read* in
  this product takes a `model.Scope` and omitting it does not compile, and the delete methods do not
  take one, so the compiler never asked. Both now resolve through the scoped read and answer
  "not found" rather than "forbidden", because "forbidden" confirms the row exists.

- **Creating a job could take over an existing `Definition` resource.** Only with `--crd-authoring`,
  and it was a defect in that feature as shipped hours earlier: publishing on the create path was an
  upsert, and krow's name-free check consults its own store — so a resource with no row passed it, and
  the names of exactly those resources are listed on the Definitions screen because refusals are shown
  there on purpose. Two clicks by any author replaced a spec declared in git, and the new row's marker
  then let the delete button remove the object. The create path now refuses an existing resource and
  says so on the name field.

- **A refused save no longer leaves the refused spec in the cluster.** Same feature, other end: the
  resource is written before the row so the recoverable half-state is the one that happens, which meant
  a store write that *failed* left the rejected spec in the resource — and the reconciler treats the
  resource as the source of truth, so it would have written that spec into the row and applied it within
  one informer event. The product would have undone its own refusal. A post-publish failure now puts the
  resource back.

- **A clone URL carrying a token is refused.** `https://<token>@host/repo` — what a forge prints beside
  "clone with a personal access token" — was accepted and then kept in SQLite, mirrored into a ConfigMap
  and handed to the clone container as a plain environment variable: five cleartext copies of a value
  this product's headline guarantee says it never stores. The refusal names the answer, which is a
  `git-token` credential. Over `ssh://` a bare `git@` is a login and is still fine; a password is not.

- **One clone-URL allowlist instead of two.** Audit SEC-6 anchored the definition side against git's
  remote-helper syntax — `ext::sh -c 'anything' x@y` executes a command in the clone container — and the
  library's own check kept the pre-SEC-6 "contains an @" test. That was survivable while a definition's
  URL was validated after being copied; it stopped being survivable when the library became the
  authoritative source of that URL. Both doors now call one exported checker.

- **Moving a job between organisations re-applied it under the previous owner**, so a job moved into an
  organisation that requires a NetworkPolicy got none — while its page, reading the new owner, called the
  egress enforced.

- **CI runs on pull requests again.** The trigger had been removed and the comment rewritten to argue
  against it. Every invariant this project enforces is enforced by a test in that pipeline; on `push`
  alone they are not gates, they are notifications that arrive once the code is already on main.

Eight findings are open and recorded in the audit of the time, none of them HIGH. The one to
read first is **SEC-19**: requiring a NetworkPolicy for an organisation makes its definition pages report
the egress mode as enforced immediately, while no already-applied CronJob has a policy object.

### Changed — a job clones a repository from the library, and can no longer clone anything else

- **The clone URL and the branch are gone from the job form.** Authoring a git-sourced job is now one
  choice: pick a repository. Its URL is read from that library row when you save, its revision comes
  from the branch or tag the row follows, and there is no box for either — so a job cannot clone
  something the library does not describe, and the two cannot be made to disagree. The URL is still
  **shown**, because what a job clones is the most consequential thing on that screen and must not be
  reduced to a name in a dropdown.

  The repository picker gains the same escape hatch the Secrets section has: *register one — it opens
  in a new tab — then reload the pickers*, which re-reads the library in place instead of costing you
  everything else you have typed. With no repository registered at all there is no picker, and the
  panel says why rather than offering a control that cannot be used correctly.

  **The revision needed an answer, not just a field removed.** The library row carries it and the
  definition copies it: the commit, where that repository pins one; the branch name, where it follows
  one. Nothing is asked of a forge — see *Three forges, one direction* above for why the pod is what
  resolves a branch, and for the commit the archive records once it has. The revision box is kept for
  the one case the library cannot answer, a repository declaring no default revision at all, and the
  form says which repository that is rather than refusing with an empty field.

  Two things deliberately do **not** happen. Saving a job never moves its commit: an edit to a
  schedule must not change what code runs, so re-pinning is an act you perform by picking the
  repository again. And editing a repository in the library still does not rewrite the jobs already
  authored from it — the URL and the commit are copied into the definition, and re-saving is what
  picks such a change up.

  **What this costs.** A job saved by an earlier version that clones a URL nobody registered keeps
  running untouched, but cannot be *saved* again until that URL is registered as a repository and
  chosen — the form says so, naming the URL, before you start editing. A `Definition` custom resource
  may still carry a bare `url`, because `Project` is not a resource yet and refusing one would leave
  GitOps with no way to name a repository at all.

### Fixed — nothing can be created without an owner any more, and three things could

- **A definition, repository or credential written with no organisation is invisible to everybody but
  an administrator, and cannot be fixed from any screen** — no scope admits an empty owner, so the row
  is in the database, its CronJob is in the cluster, and the form that could move it cannot see it.
  Three create paths could still produce one, each for a different reason:

  **Every definition arriving from a `Definition` resource.** The reconciler called the store with no
  organisation at all, so on an instance running `--crd`, `kubectl apply` reported applied and the
  Definitions screen was empty for every account that is not an administrator. The owner is now
  stamped from **`--crd-organisation` / `crd.organisation`**, by name, defaulting to `default`; an
  unknown name fails the start rather than being logged, because that is the only moment somebody is
  looking. A resource still cannot name its own organisation and that is deliberate: it would turn
  write access to one namespace of `Definition` objects into write access to every team's job list.
  Rows created by an older krow are **adopted** into the configured organisation on the next resync —
  and only if they belong to nobody, so a job an administrator moved is left where they put it.

  **A database error at the moment of a save.** The rule was "an empty owner is acceptable when there
  is nowhere to put things", and "nowhere" was decided by listing the organisations — a read that
  returns nothing both for an install that has none *and* for one that failed. So a single failed
  `SELECT` during one POST wrote a permanently unowned row on an install that had organisations and
  required them. That decision now comes from configuration and consults no query, and a save whose
  owner cannot be verified is refused rather than downgraded.

  **Authentication off.** With no accounts there is no picker and the form posts no organisation, so
  every row was unowned — invisible until the day somebody enabled authentication, at which point the
  whole install vanished from every screen at once. Those saves now land in the `default`
  organisation, which krow ensures exists on every start whether or not authentication is on. A save
  by a signed-in account is unaffected: it must still name an organisation, and one it belongs to.

  What has **not** changed: rows that already have no owner stay readable and editable, and the
  screens still say "not assigned" about them — the requirement is on creating one, not on tolerating
  the ones that exist. Observed executions still belong to no organisation, deliberately, because
  nobody can claim a pod that carries no krow definition. And `--demo` now seeds its library and its
  eleven definitions into the `default` organisation, so signing in as somebody other than the
  administrator shows the product rather than an empty one.

### Added — the screens can write the custom resources they used to only read (off by default)

- **`--crd-authoring` / `crd.authoring`.** A job created or edited on the screen is written back as a
  `Definition` object, and the custom-runtime generator gains an "Apply as a Runtime resource" button
  beside the file it produces. That makes `kubectl get definitions` describe the whole product rather
  than only the half that arrived from git — and it makes a CR-declared job **editable on the screen**,
  which it deliberately was not before, because there is now something for the save to change.

  **It is off unless you turn it on, and the default is the position rather than caution.** Without it
  krow is a compiler: something else owns the spec, krow owns nothing but the status, and its Role
  holds no write verb on `definitions.krow.dev` — so a compromised krow cannot author a job at all.
  Turning it on grants create/update/patch/delete on definitions *and* runtimes in the CR namespace,
  and a `Runtime` is the image arbitrary code runs in, which is a larger permission than authoring a
  job. Publishing a runtime is therefore an **admin** route while the generator beside it stays author.

  Three things hold the reversal down. A save cannot cause a reconcile that causes a save: an
  unchanged spec hash is never re-applied, which was already true and is what makes this safe. The
  resource is written **before** the row, because a resource with no row is healed by the next
  informer event whereas a row claiming a resource that does not exist is a job nothing owns and no
  screen will edit. And a resource declared in a git repository has a second writer that krow cannot
  detect — an Argo tracking annotation is a convention, not an API — so every form that would write
  one says so *before* the save rather than leaving somebody to find out from a reverted diff.

  Two things it refuses outright. A `Runtime` whose name a catalog file already defines: a file always
  wins, and a resource that could shadow one would silently repoint every job naming it at another
  image. And `--crd-authoring` without `--crd`, at startup, because writing resources nothing
  reconciles leaves the screens and the cluster describing different jobs.

  A published resource carries **no resolved Secret name**, in either direction. The schema has no
  property for those fields so the apiserver would prune them, but pruning happens after the request
  has crossed the wire and reached an audit log — so krow strips them from the object it sends, keys
  included, because two of them carry no `omitempty` and an emptied field still marshals as a present
  key.

### Changed — the runtime filter is one choice per technology, not one per version

- **"Show me the Python jobs" used to be two questions with two partial answers.** The Runtime filter
  on Definitions and on Activity offered every catalog entry separately — `python-3.12` *and*
  `python-3.14` — so the question people actually ask had no option to pick. The unit of the filter is
  now the technology. A version is what a definition pins, because reproducibility demands it; a
  technology is what a reader filters by, and the control was answering the wrong one.

  The grouping is the descriptor's own `metadata.language`, which every catalog file already carries,
  and deliberately not the runtime name's prefix: `node-22` is `javascript` and `bash-5.3` is `shell`,
  so a prefix rule would have split neither and mislabelled both. **A link saved while the filter was
  per-version still answers its question** — `?runtime=python-3.14` folds up to Python rather than
  being dropped, because dropping it would have answered "the Python 3.14 jobs" with every job in the
  archive under a filter bar claiming no filter.

### Changed — "Library" is now **Repositories** and **Credentials**, one screen each

- **Two entries in the navigation where there was one, and no Library screen or route.** "Library"
  was the code's word for the grouping and not a word anybody scans a menu for: somebody about to add
  a deploy key is looking for *credential*. The screen also carried two tables and two long prose
  sections, so the tables — the part people came for — were below the fold on a laptop.

  **The URLs moved with it**, to `/repositories/*` and `/credentials/*`, and nothing redirects from
  `/library`. That breaks a rule this code used to state ("splitting a screen must not move a route")
  and it was overruled on purpose: the URL is the screen in this product — filters are bookmarkable,
  paging carries them — so leaving `/library` as the address of a page headed **Credentials** would
  have made the address bar disagree with the navigation for ever. The cost is bounded in both
  directions that matter. Nothing has been released under the old paths, so no bookmark exists to
  break; and the authorisation table is checked against the router at build time, so a renamed route
  that kept a stale policy entry fails `go test` rather than quietly becoming an unreachable feature.

- **"What is stored where" is gone, and "The library and the cluster" is one sentence instead of a
  card.** The first was pure explanation and is in the README. The second was a *report*, so it was
  compressed rather than deleted: a credential whose Secret has vanished now carries a **Secret
  gone** badge on its own row, and one sentence above the table says what that costs
  (`CreateContainerConfigError`, for ever, on every job that mounts it) and how to fix it. Unclaimed
  Secrets get a second sentence naming them and their age.

  The three states are still three, and that is the part with tests on it: **checked and clean** is a
  plain positive sentence, **drifted** is a coloured box, and **could not check** — no cluster, or no
  `list` on secrets — is a warning that never renders as clean. Same rule the overview follows when
  it prints "—" rather than 100%. Nothing was traded away for the shorter screen.

- **The unassigned-organisation warning now counts the table it sits above**, and says something
  different on each: an unassigned repository is a clone URL everybody can read, and an unassigned
  credential is the production database password.

### Added — the credential edit form says whether a value is already set

- **Opening *Edit* on a credential used to show a form of empty boxes**, indistinguishable from a
  credential that had never been filled in — so the first question anybody asks on that screen ("is
  this set?") had no answer. Keys with material behind them now show a fixed run of dots and a line
  saying a value is on record; keys without show a line saying so, which is how you find out that the
  optional `known_hosts` you thought you filled in was never written.

  **Nothing is echoed.** krow cannot read back what it wrote, so a genuinely prefilled field would be
  a lie about what the product knows. What makes the indicator honest is that it comes from krow's
  *own* record of which keys the Secret carries, written when the material was written — no cluster
  read, no new method on the secret writer, and no route by which one could appear: that interface
  offers Create, Delete and Replace and a test fails the build if a fourth is added.

- **A partial rotation is refused before anything is deleted, naming the keys.** This is the bug the
  dots would have made common, and it destroyed credentials. Replacing the material is Delete then
  Create of the whole Secret, so filling in one field and leaving the rest blank does not rotate one
  key — it drops the others. For an SSH or basic-auth credential the apiserver then refuses the
  Create and the old Secret is *already gone*; for an opaque one the write succeeds and the key list
  silently shrinks to whatever was typed. Neither was reported. The submission is now refused up
  front, the Secret is untouched, and the message says which keys were left blank and that leaving
  every field blank still changes only the text.

  Merging is not on the table and the form says so rather than implying it: krow cannot read what it
  would merge with. An *optional* key may still be dropped, because moving to hosts verified from the
  image is a real thing to want — so the enforcement is exactly the keys the credential type cannot
  work without.

### Changed — the repository page is two lines of facts with a clickable clone URL

- **One repository's page was eight lines tall and its clone URL was not a link.** The height came
  from the card being one of two columns, which left the definition list about 420px wide so six short
  values wrapped into a column; it is now full width with two label/value pairs per line. The
  revision, path and entrypoint are shown even when unset — "not set" is a fact and an absent row is a
  question — and the default path says *repository root*, which is what an empty one means.

- **The clone URL is a link to the browse page, with `.git` stripped.** Only when a browser can open
  one: `ssh://` and scp-style `git@host:owner/repo` are clone URLs and not web addresses, so they stay
  as text with a note saying why, and anything else — `javascript:` above all — never reaches an
  `href` at all. The decision is a tested Go helper rather than template markup, because a
  repository's URL is operator input and this is the one place on these screens where getting it wrong
  is a security bug and not a cosmetic one. A token embedded in the URL is left in the displayed text,
  which is what was registered, and taken out of the link, which is what would put it in browser
  history.

- **A repository whose credential has been forgotten is badged on its own page.** The list has shown
  that badge since the field existed and the detail page never did — the field was there and nothing
  set it — so the one screen somebody opens to check a repository was the one screen that said it was
  fine.

### Added — an administrator can require a NetworkPolicy for one organisation's jobs

- **The Organisations screen has a per-organisation switch: "require a NetworkPolicy for this
  organisation's jobs".** With it on, every job that organisation owns is emitted with the policy —
  the same DNS floor, the same 443 for declared packages, the same SSH to a declared inventory —
  even on an instance where `--job-network-policies` is off.

  It exists because the instance-wide flag is off by default and that default is right for the wrong
  reason on a shared install: a NetworkPolicy is inert on a CNI that ignores it, so emitting one
  everywhere is sometimes decoration — but an instance serving several teams may well have one team
  whose cluster enforces them, or whose rules say every workload declares its egress. Until now that
  team could only be served by turning policies on for everybody.

  **It only ever tightens, and there is deliberately no per-organisation "off".** The emitter ORs the
  instance flag with the organisation's requirement, so no setting on this screen can take a policy
  away from an instance that emits them. A three-valued "inherit / on / off" would have been the
  usual shape and would have shipped, through an admin screen that looks like it only adds
  restrictions, a way to opt one group out of an instance-wide security decision.

  **It takes effect the next time each definition is applied**, and the screen says so. A CronJob
  already in the cluster carries the manifest it was rendered with — the same behaviour as editing a
  runtime descriptor — so a definition picks the change up when it is next saved, reconciled or
  launched. There is no sweep that re-applies everything: a background pass over the whole store
  writing to a cluster is the shape of work this product compiles rather than performs. The setting
  is read at apply time and never while a job runs, so nothing new sits on the critical path of a
  run; if the database were deleted, every scheduled job would keep running with the policy it was
  applied with.

  The screens changed with it, because the honesty rule is per job now rather than per instance.
  "Recorded, not enforced" on a definition page and the warning above the authoring form's egress
  picker are computed from *this job's owner*, and the wording names both ways enforcement is turned
  on. The authoring form has a third state for the case that has no honest definite answer — a new
  job whose organisation has not been chosen yet, where the offered organisations disagree — and says
  which way it depends rather than stating something that would be false for the choice about to be
  made. Nothing claims the *cluster* enforces a policy: emitted is still emitted, and a CNI that
  ignores NetworkPolicies still ignores this one.

### Added — a directory group can put somebody in an organisation, with a role

- **`auth.oidc.organisationMap` maps a group claim to an organisation and a role in it**, as
  `platform-sre=infra:admin,developers=apps:author`. The organisation, the account and the
  membership are all created at the first sign-in that needs them, so an operator who wrote the
  mapping into their values has done all the setup there is — no screen to visit, nothing to click
  before somebody can sign in and see their own team's jobs.

  It is the role map one scope down, and it inherits that mapping's whole point: **memberships are
  recomputed at every sign-in, removals included.** Being taken out of a directory group takes the
  membership away the next time that person signs in. A membership that outlived the claim
  justifying it would be stored authorisation, which is exactly what mapping from a claim rather
  than storing a decision exists to avoid.

  The thing to know before configuring it: **the mapping owns exactly the organisations it names.**
  Inside one of those the directory decides who is a member, so a membership an administrator adds
  on the organisations screen is reverted at that account's next sign-in — the screen now says so on
  the card rather than leaving somebody to fight it. An organisation left out of the string is
  managed by hand and is never touched by a sign-in, so both styles work in one install. There is
  no provenance column and deliberately none: remembering which membership came from where would be
  persisted state whose only purpose is to remember something the values already say.

  A local account is never touched, an unmapped group joins nothing (a membership has no default —
  inventing one would put a stranger from the directory inside somebody's scope), and an
  organisation name is **refused rather than slugified** at startup. A group called `Platform SRE`
  has to be written as `Platform SRE=platform-sre:admin`, because values that said one thing while
  the screens showed another would leave an administrator with nothing to explain the organisation
  they did not expect.

### Fixed

- **`helm upgrade --reuse-values` no longer fails the whole Deployment on an install that uses
  single sign-on.** The client-secret environment entry reached through `.Values.auth.oidc.issuer`
  directly, and `--reuse-values` renders a block added since the last install as nil — a field
  access through which fails the template rather than rendering empty, so the upgrade that first
  shipped any new `auth.oidc` key produced `nil pointer evaluating interface {}.issuer` and no
  Deployment at all. Nested `with`, which is what the args block beside it already did. Fourth
  occurrence of that trap; `TestNoOrganisationMapMeansNoFlag` covers this one.

### Added — a credential can be edited, and a repository says who clones it

- **Rotating a credential no longer means forgetting it.** A token that expired, a key that was
  reissued, a `known_hosts` that did not cover a host — all of them used to mean forget and re-add,
  and forgetting is *refused* while a definition still references the credential. So the only route
  through was to detach the job, forget, re-add and re-attach: four steps for one field.

  It is **Delete then Create**, never an update, and that is the design rather than an
  implementation detail. There is no `update` or `patch` anywhere in `port.SecretWriter` or in the
  Role, because either would let krow modify a Secret it did not make; `Delete` is label-scoped and
  refuses anything without krow's managed-by label, so composing the two inherits that refusal
  instead of working around it. Rotation therefore needs **no RBAC verb that forgetting did not
  already need**, and an instance with `secrets.allowDeletion` off cannot rotate — which the screen
  says rather than discovers. `Create` still fails rather than overwrites: an overwrite has to be
  something a caller asked for by name.

  Four fields cannot be changed and are shown as facts rather than inputs: the name (which the
  Secret's name is derived from), the type (which decides the key set and what it may be bound to),
  the Secret name, and the organisation. The values are blank because krow cannot read back what it
  wrote — a prefilled field would be a lie about what the product knows — so a rotation replaces
  every key rather than merging with what is there. Editing only the text touches the cluster not at
  all, and works on an instance that may not write Secrets: that switch is about material, not about
  correcting a typo in a description.

  **The two ways a rotation can fail now say opposite things**, which the first version got wrong in
  production within the hour. `Replace` is Delete then Create: a refusal at the *delete* — most often
  `secrets.allowDeletion` being off, which is the chart's default — changed nothing at all, and
  telling somebody their Secret "may now be missing" sent them to check a cluster that was fine while
  the real problem was a Helm value. Only a failure at the *create* leaves the credential without
  material, and that one is urgent because every screen still lists it. The distinction is carried in
  `port.ErrSecretMaterialLost` rather than guessed from the message.

  Both invariant tests caught the change and both were updated with the reason rather than the
  exception: `TestWriterOffersOnlyWrites` now admits `Replace` because it is Delete+Create and can
  return no value, and `TestOnlyTheResolverWritesAResolvedSecretName` admits the edit screen reading
  a credential's own derived Secret name back from storage.

- **A refused repository form comes back as the form, not as the library list.** Reported as "I got
  the error message after creating it", and that reading was the defect rather than a
  misunderstanding: nothing had been created — validation runs before the insert — but redirecting to
  the *list* with a message above it is exactly where a save that failed afterwards would have left
  you, and everything typed went with it. Now 422 with every field still filled in, so the one bad
  value is the only thing to fix. Same behaviour the job form has always had. The name's hint also
  says why the rule exists: the name becomes part of Kubernetes object names, which have no
  uppercase.

  Not redirecting exposed a second defect immediately: the credential picker had **no error slot at
  all**, so the one refusal it can produce — a credential that exists but cannot authenticate a
  clone — was computed, returned, and rendered nowhere. Invisible while a refusal became a redirect
  carrying the text in its URL; a blank 422 the moment it stopped. The e2e check now asserts the
  status, the message in the body and that the typed name survived, rather than a string in a
  redirect URL.

- **A repository in the library is now a screen, and it lists the jobs authored from it.** The data
  was recorded from migration 0002 — `git_project_ref`, with its own index — and never read back,
  so "which jobs use this repository?" had no answer anywhere in the product.

  The list is deliberately not framed as a dependency. A definition copies the repository's URL and
  credential into its own spec when it is saved, so changing the repository cannot break a job that
  already exists — it is the list of jobs to open and save again for a change here to reach a
  cluster. The page says exactly that, because the obvious reading is the wrong one.

  Scoped like every other read: the definitions listed are filtered to what the caller may already
  see, or a repository shared by two organisations would become a way to learn the names of another
  organisation's jobs.

### Fixed — every Ansible host was UNREACHABLE

- **`Failed to connect to the host via ssh: No user exists for uid 65532`**, on every host of every
  play. The descriptor pinned `runAsUser: 65532` — the distroless convention every other runtime
  here uses — and the Ansible image is Alpine, whose `/etc/passwd` ends at `nobody:65534`. OpenSSH
  calls `getpwuid()` on itself before it does anything else and exits 255 when that fails, which
  Ansible reports as UNREACHABLE. So the play looked like a network or a key problem and was
  neither. Now `65534`, verified against the pinned digest: under 65532 the image reproduces the
  message exactly, under 65534 ssh gets as far as resolving the hostname.

  The rule this leaves behind is not "pick a high uid", it is **pick a uid the image declares** —
  and it binds for any future runtime that shells out to ssh or anything else that resolves its own
  user. Nothing can check it from inside krow: the loader validates the descriptor and never opens
  the image, so it is a comment in the descriptor and a deployment away from being wrong again.

  Note for anyone upgrading: a descriptor change does not rewrite manifests already in the cluster.
  The ConfigMap has to be redeployed *and* affected definitions saved again (a CR-managed one picks
  it up at the next resync).

### Changed — the live view's two buttons

- **Stop is no longer offered over a run that has finished**, on either half of the problem: the
  page does not render it when the run had already ended before the page loaded — the live URL is
  bookmarkable, so reloading a completed run is ordinary — and `live.js` removes it when the stream
  reports `done`, because a run ending while somebody watches is the common case on that screen.
  Only on `done`, never on a transport drop: the run is still going there, and taking away a working
  control because a proxy hiccuped is the worse failure. The state is read fail-*open* — an error is
  not evidence the run ended, and an unreadable state is most often a pod that does not exist yet,
  which is exactly the ten-seconds-in case Stop exists for.

- **Stop and The definition now line up.** The misalignment was in neither button: the form wrapping
  Stop carried `.inline`, whose bottom margin gets centred along with the box in a flex row, lifting
  its button half a line above the link beside it. A form in `.headactions` is a wrapper around one
  button — it exists only because every mutation is a POST with a CSRF token — so it now contributes
  no box of its own.

### Fixed — every git clone failed on a real cluster

- **`fatal: detected dubious ownership in repository at '/krow/code'`.** The clone init
  container died there on every git-sourced job, on any cluster, from the first commit. The code
  volume is an `emptyDir`: the kubelet creates it owned by **root**, and `fsGroup: 65532` sets the
  group and never the owner. So the worktree belongs to uid 0 while the container runs as 65532,
  and git's ownership check covers the worktree and not only `.git` — which is why the message
  names the mount. The clone now declares that path safe through `GIT_CONFIG_*`, which is the
  command-line scope and one of the three protected scopes `safe.directory` is read from.

  Declared rather than repaired: chowning needs root, which the pod deliberately is not, and
  `git config --global` needs `HOME` to stay writable, which is one runtime descriptor away from
  being false. Nothing in the suite could have caught this — the goldens assert manifest text, the
  fake cluster runs no containers and CI runs no pods. It is the fourth bug in a week found by
  deploying rather than by testing, and the clearest argument yet for the `kind` job in the design notes.

  The `GIT_CONFIG_*` entries are now built as a list, because the index is shared: a credential
  adds a second entry, and a `GIT_CONFIG_COUNT` that disagrees with the keys present drops one of
  them in silence. `TestTheCloneDeclaresItsWorktreeSafe` pins both halves, with and without a
  credential.

  Not covered, and worth knowing: the **main** container is untouched. It mounts `/krow/code`
  read-only and would hit the same refusal if the job itself shells out to git. Left alone because
  its environment is the user's — a `GIT_CONFIG_COUNT` written there could collide with one a
  parameter set.

### Fixed — the e2e smoke checks, three of which were not checking what they said

The reported failure was `FAIL: execution page rendered no log block` — on a page that had three
of them, at 4487 bytes, byte-for-byte the size of a page that renders them. Nothing was wrong with
the product; the assertions were wrong, and fixing the first one uncovered two more behind it.

- **`curl … | grep -q` under `set -euo pipefail` turns a *found* match into a failure.** `grep -q`
  exits at its first match and closes the pipe while curl is still writing; curl takes EPIPE, and
  `pipefail` makes the pipeline report curl's status rather than grep's. Whether it fires is a race
  on how the body is chunked, which is why it passed for months and then did not. Every match now
  reads a file or a here-string, in both `pipefail` steps and in the one without — an exception
  whose safety depends on a `set` line three steps away is not worth keeping.

- **`| head -1` is the same bug** — head leaves after one line and closes the pipe on the grep
  feeding it. Now `| sed -n 1p`, which drains its input. (`grep -m1` is *not* the fix: it stops
  after one matching **line**, and templ emits the whole page as one line, so with `-o` it still
  prints every match on it.)

- **"Forgetting a credential a job still uses must be refused" was testing a different
  credential.** It located the Forget link with `grep -B40 'krow-cred-ci-cred'`, which assumes
  pretty-printed HTML; the page has no newlines at all, so the context match returned the whole
  document and `head -1` took the first Forget link on it — whichever credential sorts first. The
  rows are now split before matching, the link is found by the credential's own name cell, and an
  empty result fails instead of POSTing to nothing.

- **The launch assertion was stale.** `ui.launch` sends a follower-capable instance to
  `/live?job=…` and only one with no follower back to `?saved=launched`; the check asserted the
  second, and the compose stack has been the first since the live view shipped.

- **The occurrence was read in the same breath as the launch that produced it.** Archiving is
  asynchronous on purpose — the fake kubelet terminates the pod, the *real* watcher observes it —
  so the page was being asserted on a race the product never promised to win, measured locally at
  about a second. Now polled to a 30s bound.

### Fixed — single sign-on could never start

- **The OIDC client secret was never read.** `KROW_OIDC_CLIENT_SECRET` is environment-only by
  design — a secret on a command line is a secret in `ps` and in the pod spec — and the read that
  should have sat beside `KROW_GITHUB_TOKEN` was simply absent. The field was declared, documented
  and passed to `oidc.Discover`, so it compiled and the chart injected the variable into a binary
  that ignored it. Every instance started with `--oidc-issuer` died at boot on `oidc: issuer,
  client id, client secret and redirect URL are all required` — with all four set.

  Two things came with the fix, because the missing read was only half of why it cost an afternoon.
  The error now **names which values are missing**, by environment variable, instead of listing all
  four: an operator who has set all four reads that message and goes to look at their identity
  provider. And `TestEveryConfigFieldIsActuallyRead` walks the composition root's AST and fails for
  any `config` field nothing assigns — the generalised form of the bug, and the only kind of check
  that could have caught it, since the field type-checks and the failure needs `--oidc-issuer` to
  appear at all.

### Added — a definition krow refused is now visible

- **Definition custom resources that failed validation are listed on the Definitions screen**, with
  the reason and how long they have been failing.

  The report that prompted it: a job was applied, the credential it named had not been registered
  yet, there was an error in the log, and the UI showed nothing at all. That was exactly right — a
  CR that fails validation is never stored, and a definition that is not stored is on no screen. The
  reason existed only in `kubectl get definition` and in krow's own log.

  Not fixed by storing the invalid definition: an unlaunchable row is what validation exists to keep
  out of the store, and every other screen would then have to special-case it. The refusals are held
  in memory and rebuilt from the informer, so they are neither persisted state nor anything a
  running job depends on. Registering the missing credential clears the entry by itself at the next
  reconcile — nothing needs re-applying, and the screen says so.

  A CR that stored and merely failed to *apply* is not listed: it is already a row with a derived
  status on its own page, and reporting one problem in two places and two vocabularies is worse than
  reporting it once.

### Added — stopping a run

- **A run can be cancelled from the live view.** For the case it exists for: wrong parameters,
  caught ten seconds in. It deletes the **Job** and never the CronJob — the applier cannot express
  the second, so no route can reach it — and needs no RBAC verb krow did not already hold.

  Two things make it work rather than appear to. The delete carries
  `propagationPolicy: Background`, without which the Job object vanishes and its pods keep running:
  a cancel that orphans its pods is worse than none, because the run disappears from the screen and
  carries on. And the output is archived *before* the delete, because deleting destroys the
  evidence — the row is filed as `Unknown`, which is the archive's existing word for "deleted before
  a terminal state", and deliberately not `Failed`: nothing failed, a person intervened, and a
  cancelled run among the failures would spoil every success rate on the overview.

  Capture is best effort by contract, and the confirmation says which of four things happened —
  stopped with its output saved, stopped with the output lost and why, stopped before anything was
  printed, or already finished before the click. One "Cancelled." would collapse them, and each
  collapse sends somebody looking for something that is not there.

- **The username on a credential is no longer masked.** Every single-line field rendered as
  `type=password`, username included, which was a copy-paste rather than a decision. The cost is
  one-sided: nobody can check what they typed, so a transposed character in a login name surfaces
  hours later as "ssh connected as the wrong user"; the browser offers to save it as a password;
  a screen reader announces it as one. The field now carries a flag whose **zero value masks**, so a
  key added to the table without a thought stays confidential, and exactly one field is marked.

### Changed — two defaults, both towards showing less and claiming less

- **No NetworkPolicy is emitted unless an operator asks for one** (`--job-network-policies`,
  `jobs.networkPolicies` in the chart). This was an invariant and is deliberately no longer one.

  A NetworkPolicy is inert unless the cluster's CNI implements it — plain Flannel ignores them
  entirely — so emitting one beside every job shipped an object that looked like an egress control
  and, on a great many clusters, was decoration. A security control that is sometimes theatre is the
  one people stop checking. Many platform teams also own network policy centrally and would rather a
  workload did not ship its own.

  Nothing about the policy changed: turn it on and the DNS floor, the 443 for declared packages and
  the SSH to exactly a declared inventory's hosts are all byte-identical to what they were — the
  goldens did not move.

  What the new default costs is written into the screens rather than into a release note. A
  definition's egress mode is **recorded and not enforced** while policies are off: the definition
  page says so on the egress row, and the authoring form says so above the picker, *before* the
  field is filled in. A page reading "dns-only" over a job with unrestricted egress is the one
  failure this product is least willing to ship, so that is the part with tests on it.

  Also visible at `/debug/info`, because the absence is invisible from inside a cluster: a job with
  no policy behaves exactly like a job whose policy the CNI ignores, and that endpoint is the only
  place that says which of the two you have.

- **Help is hidden by default.** It shipped shown, on the argument that a beginner needs to read
  everything and an expert turns it off once. Not wrong, just outweighed: every screen carried
  several paragraphs nobody had asked for, the forms were twice as long as the fields in them, and
  the first impression of the product was a wall of prose rather than the thing it does. The reverse
  costs a beginner one click on a switch that says "Show help" in the header, and the choice is
  remembered. The restore logic gained the direction it was missing — it only ever handled "off",
  which was complete while the default was on and silently stopped honouring the preference the
  moment it flipped.

### Added — tests for two packages that had none

Both carry a claim the rest of the product makes about itself, and neither was checked at its
source. Chosen for that reason rather than for the coverage number, which they barely move.

- **`internal/ulid`.** `Derive` is the archive's idempotency key: the same terminated pod is
  delivered more than once and every delivery has to produce the same row id. The tests pin that,
  plus k-sortability — sorting ids as strings must recover chronological order, which is what makes
  an id a valid keyset cursor — and the Crockford alphabet, which omits I, L, O and U so an id
  cannot be misread aloud.

- **`internal/krow/cronspec`.** The package exists because robfig/cron's default parser accepts a
  seconds field and the CronJob controller does not, so a UI built on the default previews schedules
  the apiserver then rejects. That bug is now a test: six fields are refused, five are accepted, and
  the preview is rendered in the schedule's own zone rather than the machine's — the half that is
  wrong only twice a year, at a DST boundary.

### Added — the catalogue as cluster objects

- **A `Runtime` custom resource.** The catalogue was always data — a YAML file in `catalog/`, mounted
  as a ConfigMap — and `model.RuntimeDescriptor` has carried `apiVersion` and `kind` since the first
  commit, "so a descriptor can be applied as a CR unchanged the day the catalog moves into the
  cluster". That day arrived and the promise held: a catalog file is a valid `Runtime` object as
  written, and the decoder produces the same struct the loader parses into. Adding a runtime is now
  `kubectl apply` rather than editing a ConfigMap and restarting, descriptors are reviewable beside
  the definitions that use them, and RBAC can separate "may declare a runtime" — which is "may choose
  which image arbitrary code runs in" — from "may declare a job".

  Three things worth knowing. **A catalog file always beats a custom resource of the same name**, and
  that is a security ordering rather than a preference: a resource shadowing `python-3.14` would
  silently repoint every definition already using that name at a different image. The refusal is
  reported in `.status.message`, and `Loader.Get` and `Loader.List` resolve the same way so a screen
  cannot disagree with the emitter. **The same validator runs** — an OpenAPI schema can say a field
  is a string, it cannot say that `argsTemplate` parses against the closed variable set or that
  `injectEnv` does not collide with `env`. And **the catalogue is replaced wholesale on every event**,
  rebuilt from the informer's cache, so a delete needs no bookkeeping and a half-failed pass leaves
  the previous catalogue intact.

  A custom resource is stored in etcd, not on krow's volume: this moves the catalogue out of a
  mounted file and into the apiserver, and does not remove the volume, which exists for the log
  shards and `meta.db`.

- **The whole of a run's output is downloadable**, at `GET /executions/{id}/logs/{container}`. It
  exists because the run page now shows only the tail, and a page that hides part of the evidence has
  to say where the rest is. Streamed with `io.Copy`, so a 32 MiB log costs 32 KiB of memory however
  many people are fetching it, and behind the same per-row check as the page — a job can print its
  own mounted credential, and krow archives what a job prints.

### Fixed — three ways a log could cost more memory than it should

An audit of the read paths on 2026-08-02, prompted by the question "is the pagination fine, and are
there leaks?". The pagination was fine: keyset cursors, no `OFFSET`, page size fixed server-side and
not a query parameter. These three were not.

- **A single log line over 1 MiB looped the live view for ever.** `bufio.Scanner` returns
  `ErrTooLong` past its maximum token, and the handler could not tell that from a dropped connection
  — so it did what it does for a drop: waited two seconds, re-followed the pod from byte zero,
  skipped the lines already sent, reached the same line and failed again. Indefinitely, re-reading
  the whole log from the apiserver every two seconds and holding one of the eight stream slots until
  somebody closed the tab. One `kubectl get -o json` in a job's output was enough. `ReadLine` splits
  it instead, at a fixed byte count so that the exactly-once resume mark keeps working across a
  re-follow.

- **The run page read every captured section whole**, into a `[]byte` and then a string, per viewer.
  It now renders the last 2 MiB with a buffer that never grows with the input, says so above the
  output rather than below it — a log silently missing its first half reads as evidence that
  something did not happen — and links the rest.

- **The archiving informer kept every pod whole.** Measured on a real job pod: 18.5 KB of JSON, of
  which 8 KB was `managedFields`. At ten thousand jobs a day, with the TTL controller collecting
  after 24 hours, that is several hundred megabytes of resident memory for two fields nothing reads.
  A transform drops `managedFields` and kubectl's `last-applied-configuration`, and nothing else —
  the spec carries the containers, the node and the images the archiver reads, and the annotations
  carry the parameters a run was launched with.

- **The Hosts table no longer appears on runs that have no hosts.** It rendered on every run page,
  and on eleven runtimes out of twelve its entire content was that the question did not apply. There
  are three states and the middle one is why the section exists: rows present is a table; a runtime
  that declares a per-host summary and printed none is "—" and an explanation, because there the
  absence is the finding; a runtime that declares none renders nothing at all.

- **The account is at the right edge of the header again.** `.whoami`, the help switch and the demo
  pill each carried `margin-left: auto`, so the first took the gap and the rest queued behind it —
  which left the signed-in account stranded mid-bar with "Hide help" alone on the right. One cluster
  claims the gap now, and the right edge is the identity slot: it is where anybody looks to find out
  who they are signed in as and how to stop being.

- **A hint inside a `<dt>` collapsed the Runtimes page.** The help text is a block that wraps onto
  its own line, and inside a two-column grid that sized the label column to fit 78 characters of
  prose — leaving the value column one character wide. The hint is its own full-width row now, which
  is what it wanted anyway: it explains the pair, not the word on the left.

### Fixed — CI

Four checks in one job, three of which had never actually run: the job died at the first failing
step every time, so everything after it was silently unexercised. Fixing the first one revealed the
next, three times over.

- **The coverage floor was measuring generated code.** `_templ.go` accounts for 49% of every
  statement in the repository — templ emits a great deal of straight-line writing code from a small
  `.templ` file — so the denominator was double what anybody writes. The reported figure was 41.5%
  against a floor of 45; the hand-written code was at 54.6% the whole time. Generated output is now
  excluded and the floor is 50, which is strictly stronger than the 45 it replaces, and a drop in
  what somebody actually wrote is visible instead of averaged away.

- **`staticcheck` found ten real things**, none of them stylistic. Two tests wrote
  `!g.Enter() || !g.Enter()`, which reads as a typo and works only because `||` happens not to
  short-circuit past the second slot — correct today and silently wrong the moment somebody swaps
  the operands. Two functions in the emitter and one error value in the UI were dead. An `append`
  accumulated into a slice nothing read, a `fmt.Sprintf` had nothing to format, and three error
  strings ended in a full stop.

- **`staticcheck` also took ninety seconds before looking at a line of krow**, because
  `go run …@version` resolved, downloaded and compiled it on every run. It is a `tool` dependency in
  `go.mod` now — the pattern templ was already using — so the module cache has it and the version is
  pinned where the others are.

- **The chart render tests took over three minutes.** Thirty-one call sites over two renders meant
  roughly fifty `helm` subprocesses. The render is deterministic — that is what the goldens assert —
  so it is memoised by arguments. A slow check is one people stop running locally, which is how a
  red CI becomes the first time anybody hears about a change.

- **The image vulnerability gate had never run.** `aquasecurity/trivy-action@0.28.0` does not exist;
  the action's tags carry a `v`. Every other action in the file is written `@v7`, so the missing
  letter read as normal. GitHub does not fall back to a branch or a nearby tag — an unresolvable
  reference fails the step — so the gate was not passing quietly, it was absent. Now `@v0.36.0`, and
  all eight action references in both workflows were checked.

- **The chart render test was cacheable and wrong.** `go test` validates a cached result by replaying
  the files the test binary opened, and everything that matters there is read by `helm`, a
  subprocess. Editing a template changed the rendered chart, changed nothing the cache could see, and
  `go test ./...` reported a pass over a stale golden — green locally, red in CI, on the machine where
  the change was made. The test reads the chart's own files now so the cache tracks them.

### Added — Ansible is now usable end to end, and the four gaps that stopped it

The theme of this release is READY_2_PROD: a critical review of krow against AWX, and the work it
called for. Read the entries in this order, because each one is what made the next cheap.

- **Runtime *contributions*: the descriptor now declares the rest of the command line.** The
  catalog's rule says that if the emitter has to know which runtime it is rendering, a field is
  missing from the descriptor schema. `inventoryArgs` was that field, added for one runtime, and it
  worked — then four more arrived at once (where an SSH key mounts, which variable carries the remote
  user, `--vault-password-file`, `--limit`/`--tags`/`--check`), and four more Ansible-shaped fields
  would have made the descriptor schema an Ansible schema that the other runtimes tolerate.

  So the generic shape was decided before the fourth was written. A contribution is *a name, a
  condition, and the argv and environment it adds when that condition holds* — the conditions being
  "an inventory is declared", "a credential is bound" and "an option is set". `inventoryArgs` is now
  shorthand the catalog loader desugars into exactly such a contribution, so there is one mechanism
  rather than two. Everything below is a YAML file in `catalog/`, which is the rule tested at the
  moment it counted.

- **The machine credential reaches the pod.** The type existed, the form collected a username, a key
  and `known_hosts` — and nothing connected any of it to a container. An author had to add a
  file-mode secret reference, invent a mount path, and set `ANSIBLE_PRIVATE_KEY_FILE` and
  `ANSIBLE_REMOTE_USER` by hand: four decisions the descriptor already knows the answers to, each one
  an authentication failure at the first run when guessed wrong. `machine_credential_test.go` guarded
  the *shape* of the credential; nothing guarded its *arrival*.

  Now the author picks a credential and nothing else. The key is projected at a derived path with
  mode 0400 and named by `--private-key`; the login user arrives through a `secretKeyRef`, so it
  never passes through krow; a become password becomes `ANSIBLE_BECOME_PASSWORD_FILE` when the
  credential carries one. `internal/krow/emit/testdata/ansible-machine-credential.yaml` is the review
  surface.

- **Host key checking has something to check against.** The descriptor sets
  `ANSIBLE_HOST_KEY_CHECKING=True`, which is the only defensible default — and nothing supplied a
  `UserKnownHostsFile`, so the first run against a real inventory failed on *every* host with "Host
  key verification failed" and no issue visible from any screen. A machine credential bound to
  Ansible now has to carry `known_hosts`, refused at authoring with `ssh-keyscan` named in the
  message, and the path reaches the pod through `ANSIBLE_SSH_COMMON_ARGS`.

- **`vault-password` is a credential type.** A playbook repository with encrypted `group_vars` did
  not run badly without `--vault-password-file`; it did not run. Projected as a 0400 file and never
  as an environment variable, because every process in a pod can read another's environment through
  `/proc`.

- **`--limit`, `--tags`, `--skip-tags`, `--check`, `--diff`, `--forks`, verbosity — and
  prompt-on-launch.** "Replay this play on those three hosts, in check mode" is *the* operational
  gesture of Ansible, and before this it meant overriding Command/Args — which meant losing the
  inventory flag and the rendered parameters, i.e. giving up the inventory in order to limit it. An
  option is frozen in the definition (and therefore in the spec hash and the CronJob) and, when the
  descriptor marks it promptable, offered pre-filled on the Run screen where changing it affects that
  run alone. A launch value never enters the spec hash — the same rule the inventory's resolved
  addresses follow.

- **PLAY RECAP, parsed into a per-host table.** The largest perceived gap against AWX: a run over two
  hundred hosts has two hundred outcomes and krow stored one. What people read after such a run is
  the ok / changed / unreachable / failed table, not forty thousand lines — and that table is in the
  log, so recovering it costs no state on the path of a running job. It is read while the output
  streams to the day shard, so there is no second pass over 32 MiB.

  Two properties are load-bearing. The rows upsert on `(execution_id, host)`, because delivery to the
  watcher is at-least-once and a redelivery must not double the table. And **no recap means no rows**
  — a play killed by `activeDeadlineSeconds` prints nothing at the bottom, and the run page shows
  "—" rather than a table of zeros. The recap informs; the outcome is still the pod's exit code, so a
  clean recap over a failed run stays visible instead of being smoothed away.

- **Galaxy collections must be pinned, and what was installed is archived.** The image was pinned by
  digest — an invariant with a test — and then an init container installed, at every run, whatever
  the author had typed. For a five-minute cron that meant the content of a run was decided afresh by
  `galaxy.ansible.com` every five minutes, and the supply-chain work next on the roadmap would have
  signed an image whose effective content is not in the image. `namespace.collection:==1.2.3` is now
  required, with a message that distinguishes a range from a bare version from no version at all —
  the bare version being the nastiest, because ansible-galaxy reads it as a minimum and a human reads
  it as a pin. Pinning the declaration is half the answer; the other half is that the installer's own
  output is read into the archive, so the transitive set a pinned collection dragged in is on the run
  page too.

- **`Definition` as a custom resource — the GitOps door.** Argo CD applies, krow compiles, Kubernetes
  executes. This is what rejecting a JSON API had also rejected: job templates in git, reviewed in a
  pull request, applied by a pipeline — how mature Ansible shops already work with the `awx.awx`
  collection. The CR goes through the *same* validation, credential resolution and apply path the
  authoring form uses, so a definition cannot mean one thing through the screen and another through
  kubectl; the screen renders a CR-managed job read-only rather than accepting an edit the next
  reconcile would revert.

  The CRD declares **no property for a Secret name** — not on a secret reference, not on a git
  credential, not on a credential binding. The apiserver prunes what the schema does not declare, so
  "a job can only mount a Secret you registered" becomes a property of the API rather than of krow's
  care. `TestTheSchemaCoversTheModel` walks the Go model by reflection and fails the build for a
  field the schema forgot, which is the failure that would otherwise be silent: a pruned field
  applies cleanly and does nothing.

  Off by default (`crd.enabled`), because it needs a CRD installed and RBAC on a group nothing else
  touches, and an instance that has not asked for GitOps must not log a watch error every few seconds
  for a resource it will never use.

- **Single sign-on (OpenID Connect).** Not a razor question — every organisation large enough to run
  this has an identity provider and a policy against local accounts, so it is an entry condition.
  Authorization-code flow with PKCE, state and nonce; groups mapped to roles with the *strongest*
  match winning, and the role recomputed at every sign-in so removing somebody from a group in the
  directory takes their access away here.

  It carries **no JWT verification and no JOSE dependency**, which is the spec's own position rather
  than a shortcut: OIDC Core 3.1.3.7 permits TLS server validation in place of checking the ID
  token's signature when the token is received by direct communication with the token endpoint. The
  three conditions that makes true are enforced — code flow only, nothing ever read from the front
  channel, and an https token endpoint checked at startup — and `iss`, `aud`, `exp` and `nonce` are
  still verified, because those defend against a token that is perfectly authentic and still the
  wrong one. Local passwords stay enabled alongside it unless `--oidc-only` is set: the bootstrap
  administrator is the way back in when the provider is unreachable.

### Changed

- **`passphrase` is gone from both SSH credential types.** It was collected and discarded:
  `ansible-playbook` has no option to supply a key passphrase, the clone container sets
  `GIT_SSH_COMMAND` with no way to answer a prompt, and OpenSSH reads one non-interactively only
  through `ssh-agent` or `SSH_ASKPASS` — neither of which exists in a job pod. Its own hint admitted
  the difficulty, and travelling with the key turned out not to be enough. A dead field is worse than
  an absent one because it looks like support; `CredentialType.Projection` now says on the form that
  a key used by a batch job must have no passphrase, and that what protects it is the Secret's RBAC.

- **`Applier.Launch` takes a `LaunchRequest`.** Parameters and options are both "values typed at
  launch" and are emphatically not the same thing, so passing them positionally was a matter of time.

- **The pod carries `krow.dev/runtime`.** The archiving watcher reads the pod alone and needs to know
  how to read the output it is capturing; resolving the CronJob would make archiving depend on an
  object that may already be gone.

- **The seeded demo shows all of it.** `configure-fleet` binds a machine credential and a vault
  password instead of mounting two secret references at invented paths — which is the worked example
  of the difference, because the old shape mounted a key ansible was never told about. Its generated
  output now covers three hosts with a `PLAY RECAP`, so the per-host table on the run page has
  something to be.

### Rejected, written down so nobody re-opens it by accident

- **Narrowing the dependency-install rule from "TCP 443 to public addresses" to the index's own
  address.** Considered once requirements became pinned, and refused: NetworkPolicy cannot express a
  hostname, so it would mean resolving `pypi.org` or `galaxy.ansible.com` at apply time and writing
  the answers as ipBlocks — the inventory's mechanism applied to a CDN. An inventory host is a
  machine with a stable address; a package index is a set of anycast edges that rotate within hours.
  The policy would go stale between two occurrences of the same CronJob and present as an index
  outage. A rule that is narrower and intermittently wrong is worse than one that is wide and honest.

- **Deleting the emitted CronJob when a `Definition` CR is deleted.** Stopping scheduled work is an
  explicit act rather than a side effect, and the UI's delete leaves it running for the same reason.
  This is a real cost for GitOps and is named rather than softened: the log line says which object is
  still installed. The tidier answer is an ownerReference from the CronJob to the CR, which needs the
  CR's UID threaded into the emitter and makes the golden output conditional — worth doing, not worth
  doing halfway.

### Fixed — bugs that would have reached a cluster

- **A repeated environment variable made the apiserver refuse the whole job.** Kubernetes
  merges a container's `env` by name, so two entries under one key are not last-wins — the
  object is rejected entirely. Two runtimes shipped that way: `go-1.26` declared `GOMODCACHE`
  in both `spec.env` and `dependencies.injectEnv`, and `ruby-3.4` did the same with `GEM_HOME`
  and `GEM_PATH`. Both repeated the *same value*, which is the trap: it reads as harmless
  duplication and is fatal anyway. The emitter had asserted this could not happen — "names
  cannot collide, because Validate rejects that" — and nothing rejected it. Now
  `catalog.validate` refuses a descriptor whose two lists overlap, naming the variable and
  both places it could be removed from, and the shipped catalog is covered by tests that load
  it. The same defect was reachable from the form, where a secret reference could take a
  variable its runtime already sets; `ui.checkSecretEnvNames` refuses that at the save, since
  the handler is the only layer holding the definition and the catalog at once. No dedupe was
  added to the emitter: choosing between two declared values is exactly the guessing this
  validation exists to make unnecessary.
- **Activity never paged past its first 50 rows.** The last row asked for the next page on
  htmx's `revealed` trigger, which watches scroll events on the element's scrolling ancestor —
  and `.gridwrap` sets `overflow-x: auto`, which per CSS computes `overflow-y` to `auto` too. The
  wrapper was therefore a vertical scroll container that never scrolled, because the page is what
  moves, so the events htmx waited for did not exist. Nothing looked wrong: the request was
  always correct and firing the trigger by hand paged perfectly, so the archive simply appeared to
  hold exactly 50 runs. Now `intersect once`, which uses an IntersectionObserver and does not care
  which element scrolls.
- **`ssh://` clones could never have worked.** The clone container was configured with
  `StrictHostKeyModes`, which is not an ssh option; ssh treats an unknown option as a fatal
  configuration error, so every SSH clone failed with *Bad configuration option* before it
  reached the host key it was meant to be checking. Now `StrictHostKeyChecking=yes`, plus
  `IdentitiesOnly=yes`.
- **HTTPS clones with a token could never have worked either.** The git credential helper
  read `.git-credentials`, a file a `kubernetes.io/basic-auth` Secret cannot contain — it
  carries `username` and `password` as separate keys. The helper now answers git's protocol
  from those two files, and stays silent for git's `store` and `erase` calls so credentials
  cannot reach `GIT_TRACE`.
- **Two file-mounted secrets in the same directory emitted an invalid pod.** One Secret
  volume per reference meant two `volumeMounts` on the same `mountPath`, which the apiserver
  refuses — accepted at the form, rejected hours later at apply time, naming a duplicate path
  the author never typed. Secrets sharing a directory are now one projected volume with one
  source each.
- **A 48-character definition name produced a CronJob the apiserver refuses.** The limit for
  a CronJob is 52 characters rather than the usual 63, so `krow-` + 48 was one over. The
  maximum is now 47, the refusal explains which object and which limit, and the arithmetic is
  covered by a test. The on-demand run suffix went from 10 characters to 8 for the same
  reason.
- **Library references were dropped by storage, causing permanent phantom drift.**
  `GitSource.ProjectRef` and the credential references are part of the spec and therefore of
  its hash, and had no columns: the hash written onto emitted objects came from the spec as
  submitted, the hash compared against it from the spec as read back, and the two could never
  agree. A drift signal that fires on definitions nobody touched is one people learn to
  ignore. Fixed by `schema/krow/0002_provenance.sql` and asserted by
  `TestSpecHashSurvivesStorage`.
- **Migrations are now version-aware.** `sqlitex.Migrate` skips versions already recorded in
  `schema_migration`. Previously every migration had to be spellable idempotently, which
  `ALTER TABLE ADD COLUMN` cannot be in SQLite — the second start would have been a crash
  loop.
- **A repository could be registered against a credential that did not exist**, or against
  one that cannot authenticate a clone. Both are refused at the form now, rather than
  reported on the library screen after the fact and discovered at the first run.
- **Starting outside a container failed on paths that only exist in one.** `--demo` now falls
  back to the OS temporary directory and the checkout's `catalog/`, both logged. The
  temporary directory rather than the working tree because SQLite's WAL index is a shared
  memory mapping: on a network share `modernc.org/sqlite` *faults* rather than erroring, and
  the process dies before it can say why.
- Smaller: a Secret name is now URL-escaped into the redirect that mentions it; a file at a
  repository's root is printed as `run.py` rather than `/run.py`; the catalog reports a
  missing directory in a sentence naming the flag to set.

### Added

- **The Activity and Definitions filters apply as you type**, without a button. Selects act on
  change, the job name after a pause in typing. The URL is still what the screen is — the request
  goes to the same address the form would have submitted, and the address bar is updated — so a
  filtered view is still something to bookmark and send to someone, and paging still carries the
  filter. The submit button now renders only inside `<noscript>`: with scripting on it could do
  nothing but re-run the query already on screen, and without it, it is the only way to filter.
- **Definitions has the same two filters as Activity** — job name and runtime — sharing the same
  matcher, because the two screens are read against each other and a term that narrowed one
  differently would make the pair quietly disagree. There is deliberately no outcome filter here:
  an outcome belongs to a run, and a definition that failed yesterday and succeeded today would
  have to be in both sets or neither. A filtered list matching nothing says so, rather than
  offering to create the first job to someone who has fifty and mistyped a search.
- **A favicon**: a white "k" on a rounded square, as `.ico` and `.svg` from the same geometry. It
  carries its own background because a tab strip may be light or dark and an icon cannot ask which.

- **Log retention runs, as a CronJob.** `Drop` had been implemented, documented and never
  called: shards accumulated for the life of an install, and the first symptom of a full volume
  is log capture failing with no reason attached. The chart now installs a CronJob that runs
  `krow -retain` from the same image, on by default at **30 days**.

  **Upgrading with the default will delete log shards older than 30 days.** Set
  `retention.logDays: 0` to keep everything — past days are then still sealed, which is
  bookkeeping rather than deletion. What is dropped is the *output* of an old run and never the
  fact that it ran: the execution row stays and reports its logs as `expired`, which the UI shows
  as a date rather than as a loss. `expired` was until now a state only the demo seeder could
  produce.

  A CronJob rather than a loop inside the server, and not only because the README forbids a
  reaper: deleting old things on a schedule is precisely the shape of work krow exists to compile
  into a CronJob, so a ticker in here would have obliged the chart to document an exception to the
  product's own rule.

  The ordering inside a pass is the part worth knowing. Unlinking the file and marking its rows
  expired are not atomic — one is a filesystem call, the other a SQL UPDATE — so one half-state
  had to be chosen. Expiring first leaves a file nothing references and no later pass can find,
  because the index says the day is fine; a leak that grows until someone reads the disk by hand.
  Unlinking first leaves rows pointing at output that is gone, which is wrong but visible: the
  shard is already marked dropped, so the next pass repairs it and says how many rows it had to
  fix. That is why the pass needs no queue and no attempt counter.

  Also: the retention pod runs as its own ServiceAccount with nothing bound to it and no token —
  it talks to a volume and never to the apiserver — and it is pinned by `podAffinity` to the node
  running krow, because the archive PVC is ReadWriteOnce. Without that pin the pod is scheduled
  anywhere and waits for a volume it cannot attach, which presents as a retention job that times
  out rather than as a scheduling error.

  Not included, and split out as its own finding rather than skipped quietly: **metadata
  retention** — deleting the execution rows themselves. `docs/step0/01-sql-schema.md` specifies
  it, a row is ~300 bytes so it is not what fills a volume, and `execution_parameter` lives in
  krow's schema with no foreign key to `execution` in the archive's, so deleting rows would
  orphan their parameters.

- **An overview screen, and it is now the landing page.** Success rate, failures, runs, median
  and p95 duration over a switchable window (24 hours, 7 days, 30 days); a stacked column chart
  of runs per bucket; the definitions that need attention, ranked by what is wrong rather than by
  rate; the slowest jobs; the recent failures; the archive's own capture losses; and what it all
  costs on disk. Definitions keep their own URL at `/definitions`.

  Four rules shaped it, and they are the difference between a dashboard and a decoration:

  - **Nothing that cannot be computed is rendered as a number.** No runs in the window is "—",
    never 100% — a success rate of 100% from zero runs reports a broken scheduler as perfect
    health.
  - **Every rate carries its denominator.** "0% of 1 run" and "0% of 400" call for different
    actions, and a tile showing only the percentage cannot tell them apart.
  - **Doubt is never drawn as a fact.** An `Unknown` execution is the archive admitting it could
    not tell; it gets its own colour and is never folded into the failure count.
  - **A quiet bucket is a drawn column, and a single failure is never drawn as nothing.** SQL
    returns only buckets that have rows, so a chart built from those alone deletes the quiet
    hours and an outage renders as ordinary spacing. And one failure among six hundred successes
    is 0.17% of its column — which rounds to invisible, and is the pixel someone opened the page
    for. Both are guarded by tests.

  The archiving state sits above the numbers rather than beside them, because every figure on the
  page is downstream of it: a reader who sees "94% success" without knowing the watcher stopped
  yesterday has been misled by a true number.

  Three new aggregates in the archive (`Totals`, `Timeline`, `LogStates`) do the work in SQL. A
  dashboard is the screen most likely to be left open on a wall display and refreshed every
  thirty seconds, so it is the last place that can afford to stream a month of rows into the
  process to count them. No charting library and no SVG: percentage heights in a flex row are
  responsive without a second set of breakpoints, and an air-gapped cluster gets no CDN.

- **The archive can now say that it stopped.** It is half the product and the half nobody is
  looking at: a UI failure is reported by whoever is on the screen, while a watcher that died is
  reported by nothing. Three states — starting, running, stopped — and they are split across the two
  probes by one question, *can a restart fix this*.

  `/healthz` fails only for **stopped**. Nothing supervises the watcher, and that is deliberate: a
  supervisor would be state on the path between a run happening and a run being recorded. So a new
  process is the only remedy, which is what a liveness probe is for, and the body names the
  component because a probe failure otherwise reads as a bare 503.

  `/readyz` also reports **starting**, and starting deliberately does not fail liveness. A Role
  without `list pods` leaves the informer retrying a forbidden LIST for ever; a liveness probe wired
  to that would restart the pod every 45 seconds and hide the RBAC error behind a crash loop. It is
  a readiness matter instead, because the UI renders a definition with no rows as one that never
  ran — and until the initial list finishes, that is not an answer.

  Also counted: successful writes, failed writes and the last failure reason, on `/readyz` and
  `/debug/info`. That covers the silence the states do not — a watcher that is running and failing
  *every* write, where the informer keeps delivering, each resync retries, the log fills with
  identical lines and no aggregate exists. Reported without failing readiness: with `replicas: 1`,
  leaving the Service over a full disk would take away the screen that explains it, and Kubernetes
  is still running the jobs either way.

- **Ansible.** The runtime krow borrows its vocabulary from is now a catalog entry — which is the
  test of whether that catalog is really declarative, because adding it changed no emitter, no
  store and no form. A playbook is a git source, its inventory is a file in that repository, its
  SSH key and vault password are credentials projected as files, and its extra vars are the
  survey. `ansible-playbook` runs with host key checking left **on**: Ansible's own default is to
  prompt, which in a batch pod means hanging until the deadline fires, and disabling it would
  trust whatever answered the DNS lookup.

  Two paths that were declared in the model from the beginning and had never run: parameters as
  argv (`--extra-vars=name=value`, one element each, so a value containing a space cannot become
  two arguments) and a package manager whose packages are collections.

  This did need one code change, and it was not small: `ansible-galaxy` meant a new
  `DependencyManager`, that enum is mirrored as a SQL CHECK, and SQLite cannot alter a CHECK. The
  rebuild that a new value requires would — with foreign keys enabled — have cascade-deleted every
  parameter, environment variable, secret reference, dependency, argv token and egress rule in the
  database, because `DROP TABLE` performs an implicit `DELETE`. A probe against this schema
  confirmed it: one child row became zero. So `sqlitex` gained a rebuild mode for migrations
  marked `-- krow:rebuild-table`, which runs them on a dedicated connection with foreign keys off,
  restores them on every path, and verifies with `PRAGMA foreign_key_check`. Five tests hold it
  down, including one that proves cascades still work afterwards.

- **Log capture.** The watcher now streams a terminated pod's output into the day's shard: one
  section per container, init containers first, so the execution page reads top to bottom as the
  pod happened — a clone that failed is the most useful section on it.

  What happened to the *capture* is recorded separately from what happened to the *run*, because
  they fail independently and mean different things to whoever is reading. A pod the TTL
  controller collected before its logs could be read is `missing`: nobody can recover it, and it
  is not a fault. A read or write that broke is `failed`, and carries the reason on the row so the
  page can say why rather than showing an empty box. A pod whose containers never started is
  `none` — there was nothing to capture, which is not the same as having lost something.

  Re-capture is skipped when the output is already accounted for, keyed on the *log state* rather
  than on the row existing: a resync therefore retries exactly the captures that failed and skips
  the ones that worked, which is the whole of the watcher's retry mechanism and the reason it
  still needs no queue.

- **The archiving watcher.** The loop the product exists for is closed: a pod terminates, an
  informer notices, and the run appears in the history. It observes rather than tracks — an
  occurrence of a CronJob applied months ago by a krow that has since restarted is archived
  exactly like one launched a second ago. There is no work queue, no attempt counter and no
  backoff: a failed write is retried by the next resync, and the archive upserts on the pod UID
  so a duplicate delivery is a no-op. A queue would have been persisted state between a run
  happening and a run being recorded, which the product's own rule forbids.

  What it records: phase, exit code, which container failed, reason and message, duration
  measured from container start, node, restart count, the requested image and the digest the
  kubelet actually pulled, and the parameters the occurrence ran with. What it distinguishes:
  failed from never-started (a deleted Secret leaves no exit code at all, and nil is how the
  archive says that), and an unknown outcome from either.

  Not yet: the log stream. Every execution reports that nothing was captured, which is true
  and is the honest thing to say until it is not.

- **A fake kubelet for demo mode**, replacing the applier that used to write archive rows
  itself. The fake cluster is an object tracker with no controllers, so a Job never became a
  pod and nothing ever terminated. `demo.Kubelet` supplies that one cluster behaviour — and
  nothing else — so the **real** watcher does the archiving. Demo mode now exercises the
  component that matters instead of standing in for it, and a watcher bug shows up on a laptop.

- `ulid.Derive`, a ULID whose random half is a function of a seed. The watcher needs the same
  pod to produce the same row id on every delivery: the archive upserts on the pod UID, and a
  fresh id per delivery would file the second delivery's parameters under an id nothing reads.
  Caught by its own test, which is the only reason it is not still a comment claiming otherwise.

- A container health check. The image is distroless with no shell or curl, so the binary probes
  its own `/readyz` via `krow -healthcheck` — which is what makes `docker compose up --wait`
  release when the UI works rather than when the process exists.

- **ConfigMap pruning.** Immutable content-addressed ConfigMaps meant every edit left the
  previous one behind for ever. After a successful apply, krow now deletes the ones nothing can
  reach — where "reach" includes every existing Job and the live CronJob's next occurrence,
  because deleting what a running pod mounts would turn a tidy-up into an outage.

- **A job can only use a secret you registered.** Secret references are now a picker over the
  Library plus a picker over that credential's declared keys. There is no field for a Secret
  name in the form or in the POST body, and `ui.LibraryResolver` is the only writer of the
  resolved name — so a crafted request has nowhere to put one. Forgetting a credential a job
  still references is refused, and the refusal names the jobs.
- **Authoring a job from a registered repository.** A repository in the Library has a *Create
  a job* button; picking one in the form fills in the URL, revision, paths and credential
  server-side, from the same rows the save path reads.
- **Demo mode has an in-process Kubernetes** (`internal/krow/fakecluster`). Registering
  credentials, applying manifests and launching jobs all work with nothing installed. Nothing
  schedules and nothing runs: a launch records the occurrence a kubelet would have produced,
  says so in the run's own output, and every screen states that the data is generated.
- **The demo seeds the library too**, with the credentials and repositories its ten
  definitions were authored from — a test fails if the two lists drift apart.
- **Current runtime majors in the catalog**: Python 3.14, Node.js 24, Java 25, Bash 5.3,
  alongside the versions already there. Every image digest re-verified against the registry.
- Tests for the parts that had none: the store (where the drift bug lived), the library rule,
  the name budgets, and the demo fixtures' internal consistency.
- Repository groundwork for outside contributors: `CONTRIBUTING.md`,
  `DEFINITION_OF_DONE.md`, `SECURITY.md`, `CODE_OF_CONDUCT.md`, `the design notes`, issue and pull
  request templates, `CODEOWNERS`, CI on pull requests, and a Renovate configuration that
  tracks the catalog's image digests.

### Changed

- **The chart's default NetworkPolicy no longer admits every pod in the cluster.** Reaching the UI
  is equivalent to running code in the jobs namespace, and the chart gated only one of the two ways
  in: it refuses to render an Ingress without authentication, but the Service is a ClusterIP any pod
  can dial, and `networkPolicy.ingressFrom: []` rendered an ingress rule with no `from` — which in
  Kubernetes means every source. `values.yaml` described that default as confining access to the
  release namespace, so an operator reading it concluded they had already made a decision they had
  not.

  Empty now *is* the release namespace, which makes the sentence true rather than corrected. Getting
  the old behaviour needs `networkPolicy.allowIngressFromAnySource=true`, so admitting the cluster
  has a name and appears in a diff.

  **Two things to know before upgrading.** Enabling an Ingress while leaving `ingressFrom` empty is
  now refused outright, because the narrow default blackholes a controller running in another
  namespace — a 503 at the controller with nothing in krow's logs is a worse afternoon than the hole
  it closes, so the refusal names the value to set. And if probes start failing after narrowing
  this: kubelet traffic arrives from the node rather than from a pod, whether a NetworkPolicy
  applies to it is up to the CNI, and the fix is an `ipBlock` for the node network.

- **A credential now exists only if krow created the Secret behind it.** Pointing a credential at
  a Secret that already existed was the other half of the credential form, and it made the
  guarantee weaker than it read: with adoption available, "registered in the library" meant only
  that somebody had typed a name into a box, so the library could vouch for material krow had
  never written — a Secret made by another operator, or by a job, or holding a token for something
  the author was never granted. All of those registered identically.

  The Secret's name is now derived from the credential's name (`model.CredentialSecretName`) and
  is not submittable anywhere, so the set of Secrets a credential can name is exactly the set krow
  wrote. `TestTheCredentialFormCannotNameASecret` fails the build if a name, a mode switch or a
  key list becomes readable from a request again.

  The consequence is deliberate and worth knowing before upgrading: with
  `--allow-secret-creation` off there are now **no credentials at all**, rather than a library you
  can only add pre-made Secrets to. An instance that cannot write a Secret cannot register one,
  and the Library screen says exactly that instead of offering a form every submission would
  refuse. Credentials already recorded keep working, and one that points at a Secret krow did not
  create is now shown with a warning rather than silently treated as equivalent.

- The demo's fake kubelet now assigns pod UIDs and reports init container statuses, because a real
  apiserver and kubelet do. Both omissions were hiding real behaviour: the archive upserts on pod
  UID, so every simulated run was collapsing onto a single row; the kubelet deduped Jobs on a UID
  that was likewise always empty, so only the first launch after a restart ever produced a pod; and
  without init statuses the demo only exercised single-section capture. The watcher now refuses a
  pod with no UID outright — a real cluster always sets one, so an empty UID means the pod did not
  come from one, and archiving it would corrupt the history rather than extend it.

- A catalog file declaring `parameters.style: file` is now refused at load. The style was in the
  model with a comment reading "e.g. Ansible extra-vars" and was implemented nowhere, so a
  descriptor using it would have had its parameters silently vanish — a survey the user fills in
  that reaches the process as nothing.
- A dependency cache claim is refused against a runtime that declares no cache directory. It used
  to be accepted and ignored, so someone could provision storage, attach it, and get no speed-up
  with nothing to explain why. `ansible-galaxy` is the case that surfaced it: installing *is* the
  download, so there is no cache to point at.

- `port.Store` no longer composes `ProposalStore`, which nothing implements yet; it composes
  the library interfaces, which the UI now depends on rather than on the concrete store.
- `--allow-secret-creation` is forced on in demo mode, where values reach an in-process fake
  apiserver and go no further.
