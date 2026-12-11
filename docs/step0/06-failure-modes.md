# 6 — Failure modes and their treatment

Every one of these is a thing that will happen, not a thing that might. The column
that matters is the last one: what the user is told.

---

## 1. The product is down

**What still works.** Every scheduled run. The CronJob is in the cluster,
kube-controller-manager triggers it, krow is not consulted. Retries, deadlines,
concurrency and cleanup are all Kubernetes fields and all keep working.

**What stops.** Launching on demand — there is no button. Note the precise wording:
a run *already launched* survives fine, because the Job is an ordinary cluster
object. What stops is starting new ones.

**What is lost.** Archiving. Terminations that occur while krow is down are recovered
on restart only as far as the Kubernetes objects still exist.

**Treatment.** On startup the informer's initial LIST gives every pod still present, and
those are archived normally. That is the whole of the recovery, and it is worth stating
plainly because this section used to claim more: it said krow wrote a metadata-only row
from the **Job's** own status for pods the TTL controller had already collected. **It does
not, and never did — there is no Job informer.** `watch.Watcher` builds pod informers only,
and `archive.Execution`'s unique key is the pod UID, which a Job's status cannot supply.
Corrected 2026-09-04. A reader who believed the old paragraph believed downtime cost them
logs when it costs them the run.

While krow *is* running, a pod deleted before its output could be read is recorded with
`log_state = 'missing'` — that is the `DeleteFunc` path, and it is real. It cannot help
here, because an event that arrives while the process is down arrives nowhere.

**Residual.** A Job deleted entirely — TTL expired, or `successfulJobsHistoryLimit`
rotated it out — leaves nothing to recover from. A downtime longer than the shortest
`ttlSecondsAfterFinished` in the namespace produces a permanent hole in the history.
That is inherent to not being on the critical path, and it is the correct trade.

---

## 2. RBAC is insufficient

**Treatment.** `SelfSubjectAccessReview` at startup and before each apply-class
action — it needs no grant, `system:basic-user` provides it to everyone. The UI shows
a banner naming **the exact missing verb and resource**, e.g. "cannot `create`
`networkpolicies` in `krow-jobs`", not "permission denied".

Saving a definition krow could not then apply is refused up front, rather than
half-applying: emitting the ConfigMap and failing on the CronJob leaves an orphan
object and a definition that looks live and is not.

---

## 3. The pod is collected before its logs are captured

The race between whatever deletes a pod and the archiving watcher, which captures logs
*after* observing termination. This is the one requirement 20 asks to be documented
rather than solved.

**Treatment.**
1. **Event-driven, never polled.** The watcher archives on the informer's terminal
   status update, which arrives before deletion in the overwhelming majority of cases.
2. **A floor on TTL, for the pods krow emits.** `ttlSecondsAfterFinished >= 120`,
   enforced by both `Validate` and a SQL `CHECK`. Not a guarantee — the point below
   which the race stops being rare.
3. **Single-flight and a bounded capture pool.** `maxConcurrentCaptures` slots, keyed by
   pod UID, so one slow kubelet cannot stall every other capture behind it.
4. **The row is written outside that bound.** With every slot busy the execution is
   recorded inline, without its sections, as `log_state = 'none'` — "not tried yet" — and
   a later delivery upgrades it. This is new on 2026-09-04 and it is the treatment that
   matters most: until then `Put` ran *behind* the slot, so a delivery dropped for want of
   a slot lost **the whole run**. Measured against a real apiserver at ~3.6 MB of log per
   pod and 50 pods, three runs in four were never archived at all. See the design notes' gotcha
   for why neither a longer-lived pod nor a bigger bound fixes that.
5. **A DELETE handler, for the pod that goes before capture.** It records the run with
   `log_state = 'missing'`. This section used to argue the opposite — that a deletion
   "tells us nothing new, either it already terminated and was archived or it never
   terminated" — and the middle case is what that missed: it may have terminated and *not*
   been archived. Corrected 2026-09-04, when the ARC work made the difference matter.

**ARC's runner pods have no TTL floor, and treatment 2 does not reach them.** krow does
not create them and cannot set a field on them: ARC's `EphemeralRunnerSet` removes a
runner pod once its job completes, on its own schedule. So for an observed namespace the
race is not rare-by-construction, it is simply a race — won often, lost sometimes, and
lost more often the more runners finish at once. What makes that acceptable rather than
broken is that the outcome is *honest*: the run is archived, `log_state = 'missing'`, and
the Runners screen says the output is gone rather than rendering an empty log. What is not
acceptable and must not be built is anything that makes krow hold the pod — a finalizer on
somebody else's object, or a delete-blocking webhook, would put krow on the critical path
of ARC's reconciliation, which section 0 of the Definition of Done forbids outright.

**Residual, documented.** The kubelet can rotate or garbage-collect container logs
independently of the pod; a node can die between termination and capture. A runner that
finishes while krow is down may be deleted before krow restarts and lists, in which case
the run is absent rather than logless — the informer's initial LIST is what recovers a
restart, and it can only recover what still exists. `log_state` records which of
`stored` / `truncated` / `missing` / `failed` / `expired` applies, because a successful run
with unreadable logs is a real outcome and conflating it with failure would make the
archive lie.

**What this race does *not* cost, and why.** An observed runner also carries a link back to the forge
— and it survives a lost capture, because it is read from configuration rather than from the cluster.
The precise per-run link was available: ARC records the workflow run on its `EphemeralRunner`, which
it deletes with the pod, so it would have been subject to exactly this race. It was refused for a
different reason entirely — that object also carries the runner's registration credential, and RBAC
cannot grant less than all of it. See `04-rbac.md`. The link is therefore set on the row before it is
written, is never absent because of a race, and is absent only when nobody configured a repository
for that scale set.

---

## 4. The ConfigMap would be too large

**Treatment.** Rejected at save time, not at apply time. `model.MaxSnippetBytes` is
900 KiB — the apiserver caps ConfigMap `data` at 1 MiB and the rest is object
overhead — enforced in `Validate` and again as a SQL `CHECK`. The error names the
**actual size** and points at the git source as the alternative. Content is never
silently truncated: a script cut in half runs and does the wrong thing.

---

## 5. The digest is absent from the registry

**Treatment, split by when it happens.**

- **At definition save.** `ImageResolver` returns `ErrImageUnresolvable` and the save
  is refused, naming the exact reference.
- **At apply time for an existing scheduled definition.** The CronJob already exists
  with the last-known-good digest. krow **keeps it running** and raises a UI warning.
  It never rewrites a working CronJob because a resolver call failed — a registry
  outage must not stop the nightly report.
- **`ResolvedImage.Verified = false`** is recorded when a reference was accepted
  without confirmation, because it changes what a later `ErrImagePull` means.

---

## 6. A referenced Secret is deleted

**Treatment.** The metadata-only Secret informer delivers the DELETE; a single
indexed lookup (`ix_secret_ref_secret_name`) finds every affected definition. They
get a `MissingSecrets` badge — derived state, computed in memory, never persisted.

**What krow deliberately does not do: suspend the CronJob.** That would be the
product taking control of execution, which is precisely the line the whole design is
drawn around. The job runs, the kubelet cannot resolve the reference, and the pod
fails with `CreateContainerConfigError`.

**The subtlety that needs a second trigger.** Such a pod never *terminates* — it sits
in `Pending`, so a pod-termination-only watcher would never archive it and the failure
would be invisible in the UI. So the watcher also observes **Jobs**, and archives on
`Failed` (backoff exhausted, `DeadlineExceeded`) as a secondary source. Still an
independent watcher, still event-driven, still ignorant of who created the object.

---

## 7. ArgoCD or Flux reverts a managed object

**Detection.** Three signals, none of which requires cooperation from the other
controller:
- our owned object is deleted while its definition is enabled and unsuspended;
- `managedFields` shows another manager (`argocd-controller`,
  `kustomize-controller`) owning fields we set;
- the object carries a tracking label we did not write
  (`argocd.argoproj.io/instance`, `app.kubernetes.io/instance`).

**Treatment: apply once, then stop.** krow marks the definition `Contested`, names
the competing field manager in the UI, and **does not re-apply in a loop**. The loop
is the silent fight — two controllers writing the same object forever, each looking
correct in its own logs.

**Coexistence strategies, documented rather than assumed.**
- *Preferred:* a dedicated namespace that no Argo `Application` covers. Argo only
  prunes what its inventory tracks, so the real hazard is an Application with
  `directory recurse` or a namespace-wide selector plus `prune: true`.
- Emitted objects carry `argocd.argoproj.io/compare-options: IgnoreExtraneous` and
  `app.kubernetes.io/managed-by: krow`, and deliberately carry **no**
  `argocd.argoproj.io/instance` label.
- Flux prunes only its own inventory, so it is a hazard only if someone commits a
  krow-emitted object into a Flux-managed path.

---

## 8. Spec drift is detected

**Treatment.** Every emitted object carries `krow.dev/spec-hash`. A mismatch against
the definition's current hash means something outside krow edited the object. The UI
shows a **diff** and offers an explicit "re-apply"; krow never auto-reapplies. Auto
re-apply plus a GitOps controller is failure mode 7 by another route.

Drift status is derived from the informer cache at read time and never stored. It is
not on the critical path of anything.

---

## 9. The archive volume fills

**Treatment.** Degrade, do not block. Log capture stops and rows are written with
`log_state = 'failed'`; metadata inserts continue because they are tiny. A metric and
a UI banner fire. krow could not block a job even if it wanted to — which is the
point of not being on the critical path.

Prevention: `MaxLogBytesPerExecution` (32 MiB, head and tail kept, middle dropped,
bundle marked truncated) means one runaway loop cannot fill the volume by itself.

---

## 10. Two replicas run at once

**Treatment.** v1 ships `replicas: 1`, `strategy: Recreate`, no leader election. If
someone scales up anyway, archiving stays *correct* — `Put` upserts on `pod_uid` — but
applies are duplicated and wasteful. Leases would be a small change later; claiming
v1 is HA would not be honest.

---

## 11. The schedule preview disagrees with reality

`robfig/cron` parses a superset of what the Kubernetes CronJob controller accepts
(optional seconds field), so an unconstrained parser would happily preview a schedule
the apiserver rejects. The parser must be built as
`cron.NewParser(cron.Minute|cron.Hour|cron.Dom|cron.Month|cron.Dow|cron.Descriptor)`.

The preview must also render in `spec.timeZone`, not the product's zone, or the UI
will disagree with the cluster twice a year at DST boundaries. `spec.timeZone` is the
authority; the preview is decoration.

---

## 12. The dependency cache PVC cannot be shared

A `ReadWriteOnce` claim is mountable by pods on one node only, so any definition
whose jobs can be scheduled elsewhere hangs on volume attachment. And pip's cache is
not safe for concurrent writers, so `concurrencyPolicy: Allow` plus a shared cache is
a corruption path.

**Treatment.** The cache is off by default and opt-in per definition. When enabled,
krow checks that the claim exists and carries `krow.dev/organisation` equal to the
template's organisation, refusing to apply or launch otherwise (SEC-43: the claim is
mounted read-write in a namespace every organisation shares), and warns when the
definition also sets `concurrencyPolicy: Allow`. The access modes are not checked: the
check reads metadata only.


## 13. A Definition CR is deleted and its CronJob keeps firing — no longer possible

Removed on 2026-11-17 with the Definition CRD itself: a job template is authored on the screen only,
so no custom resource can disappear from under one. What deleting a template does to its CronJob is
the screen's delete, and nothing else decides it.

The entry stays, under its number, because other documents cite §14 onwards.


## 14. A published custom resource and its row disagree

**No longer reachable.** `--crd-authoring` was removed in 2026-11 and krow writes no custom resource
any more. Kept as the record of why the ordering below was chosen while it existed.

**What happens.** A save writes two things: the `Definition` object and the row. Either write can
fail on its own, so there are two half-states, and they are deliberately not symmetric.

**A resource with no row** — the create succeeded at the apiserver and `store.Create` failed. This
is the half-state the ordering was chosen to produce: the reconciler is already watching that
object, so the next informer event creates the row and the state repairs itself with no operator
action. Cost: the job is missing from every screen for up to one resync.

**A row with no resource** cannot happen on a create, because the resource is written first. It can
happen on an *update* whose store write succeeded and whose resource write did not — and there the
next reconcile reverts the row to the resource's older spec. That is the silent revert this product
dislikes most, which is why the update path checks the stored generation *before* writing anything:
the window is one store round trip wide rather than one form submission wide, and a conflict is
reported instead of published.

**A resource whose name a UI-authored definition already owns.** If the resource is written and the
row creation then fails on the unique name, the reconciler refuses to adopt the existing row — by
design, so that write access to the CR namespace cannot take over somebody else's job. The refusal
is **visible**: it is listed above the table on the Definitions screen with the reason, not only in
a log line. Cost: an object in the cluster that will never compile until somebody deletes it or
renames it. Recovered by `kubectl delete definition <name>`.

**A save that a GitOps controller reverts.** Not a failure of krow's and not detectable by it — an
Argo tracking annotation is a convention rather than an API — so it is stated on every form that
would write a resource rather than guessed at. Cost: the change appears to save and is gone at the
next sync. The fix is to make the change in the repository that owns the object; the form says so
before the save, which is the only point at which saying it helps.

**Deleting a job whose resource cannot be removed** refuses the delete and keeps the row, because a
row deleted alone is one the next informer event puts straight back — a delete button that undoes
itself is worse than one that reports an error.

**The same shape now applies to `Project` and `Inventory`**, which the screens have published since
2026-09-07 under the same flag: the resource before the row, the marker on the row it produces, and
the resource removed before the row on a delete. Two differences are worth knowing, and both are
about where a failure becomes visible.

A refused `Project` or `Inventory` is **not listed on any screen**. `Refusals` is fed by the
`Definition` reconciler alone, so a resource the library reconcilers would not store reports itself
in `.status.message` and in the log and nowhere else — `kubectl get projects` shows `STORED false`
with the reason in the `Message` column, which is why that column is a printer column.

And the two disagree on deletion, deliberately. Deleting a `Project` CR deletes the row even while
jobs name it: a definition *copies* a repository's URL into its own spec when it is saved, so every
job already in the cluster keeps cloning exactly what it cloned yesterday, and what is lost is only
the ability to author a *new* job from it — the definitions are named in the log. Deleting an
`Inventory` CR is **refused** while a job names it, and the row is kept, because a definition
*references* an inventory: a play with no inventory does not fail, it runs against an implicit
localhost and reports success having touched nothing.

## 15. A `known_hosts` that verifies nothing

**What happens.** An Ansible job reaching hosts over SSH fails against *every* host with
`Host key verification failed`, while its credential carries a known_hosts whose fingerprints are all
correct. Two causes, both reported from real clusters, and neither is visible from inside the product:
the file arrived with CRLF from a `<textarea>` (fixed 2026-08-05 in `ui.secretValue`), or its entries
are keyed on the wrong string.

The keying is the interesting one. An entry is looked up by the address ssh **connects** to, so with
`edge-01 ansible_host=10.42.7.11` in the inventory the key must be filed under `10.42.7.11` — and
`ssh-keyscan edge-01`, the obvious command to run, produces one filed under `edge-01` that nothing ever
looks up. A trap one layer out compounds it: `apply` resolves inventory names to addresses for the
NetworkPolicy and ssh does not, so a job can have port 22 open to exactly the right address and still
fail verification.

**Why it stayed invisible.** krow never reads back a secret it wrote, so no screen can say a stored
known_hosts is malformed or misfiled. Every diagnosis therefore landed on the operator's file, and the
doc they were following was right.

**What was done about it first, and why that was replaced.** The 2026-08-06 answer was not to read
the Secret but to record, at the one boundary where the bytes were visible, the non-secret fact the
file asserted — its host patterns — and compare those at authoring against the addresses the play
connects to. It worked, and it had to *abstain* wherever no patterns had been recorded, which was
every credential predating the recording.

**2026-08-10 withdrew the question instead.** A host key was never secret: every client is handed one
on connect, so keeping it somewhere krow could not read it bought nothing and cost the only thing
that mattered. It now lives with the object that knows the host — `model.Inventory` for a play's
targets, `ProjectSpec.KnownHosts` for the forge a repository clones from — in ConfigMaps. Four
consequences:

- **The scan takes no host list.** It reads the object's own targets (`InventorySpec.ScanTargets`,
  `model.CloneHost`), so the entry is keyed on the string ssh will look up by construction. Nobody
  types the host twice, so nobody types it differently the second time.
- **Coverage has two answers, not three.** `ui.checkInventoryCoverage` compares two readable files:
  it passes, or it names the machines nothing speaks for. The abstention is gone, and an abstention
  on a security check is one people stop reading.
- **A screen can show the file**, which is what made both original reports unanswerable.
- **A clone over ssh is refused without a host key for its own URL**, at the form and again at the
  emitter — the same class of failure, one layer out, which the first answer never covered.

A scan is still trust-on-first-use and the screen still says so: the fingerprints are shown for
out-of-band comparison, which is the only step that verifies anything.

**Cost, and what is still open.** Migration 0017 converts each definition's inventory into an
object and **cannot carry the host keys over** — they were in Secrets. So every converted inventory
arrives empty and every ssh repository needs its forge key scanned once, which is one button each and
the first time the product can show what it wrote. A Secret written before the CRLF fix still holds
those bytes and has to be rotated once. A host on a non-standard SSH port cannot be scanned, because taking the port from
the form is what would turn this into a general-purpose probe. And krow's own egress is open on TCP 22
(`networkPolicy.allowHostKeyScanEgress`, on by default) because the addresses come out of a form;
narrowing it to a declared set is a follow-up, and until then the chart says so rather than rendering a
rule that looks narrow.
