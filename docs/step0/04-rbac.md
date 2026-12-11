# 4 — Minimal RBAC

File: `deploy/rbac.yaml`. One page, two namespaces, one Role, one RoleBinding, no
cluster-scoped grant of any kind.

```
krow-system   the product runs here and needs nothing from the API server in it
krow-jobs     the product writes here; the jobs run here
```

Duplicate the Role and RoleBinding per namespace krow may write to. That duplication
is the feature: the blast radius of this product is a list of namespaces someone had
to type out.

## What it grants, and why each verb exists

| Resource | Verbs | Why |
|---|---|---|
| `batch/cronjobs`, `batch/jobs` | get, list, watch, create, update, patch, delete | Emit and manage workloads. `update`/`patch` is a definition edit rewriting its one CronJob; `delete` removes a definition's CronJob and cancels a run. **No verb here fires on a schedule** — writes are caused by user actions only. |
| `pods` | get, list, watch | The archive watcher. Read-only: it observes terminations, it does not cause them. |
| `pods/log` | get | Log capture and the live SSE view. |
| `configmaps` | get, list, watch, create, patch, delete | Code and parameter ConfigMaps. **No `update`**: they are immutable and content-addressed, so a change is a new object. `patch` is for re-labelling one krow already wrote — the library mirror once called `Update` against a grant without it, so every repository edit was refused and swallowed. `delete` garbage-collects the ones no live workload references. |
| `secrets` | list, watch | Existence checks only — see below. **No `get`**, which is the verb that returns a named Secret's `data`. This table said `get` until 2026-09-06 and the chart has never granted it. |
| `serviceaccounts` | get, list, watch, create | Validate, and offer to create, the per-definition job identity. |
| `persistentvolumeclaims` | get, list | A dependency-cache claim's owner (SEC-43): at apply and launch, `get` through the metadata-only client checks that the claim exists and carries `krow.dev/organisation=<template's organisation>`, and refuses otherwise. krow does not provision storage, and does not `watch`: this is asked once, about one named claim. `list` has no caller. |
| `networking/networkpolicies` | get, list, watch, create, patch, delete | The restrictive default policy shipped with every workload. `patch` and not `update`, matching configmaps: the applier patches, and a verb no method issues is one nobody can justify later. |
| `events` | get, list, watch | **Read, not write.** krow emits none; it reads the namespace's own — the scheduler's, the kubelet's, the Job controller's — so a definition page can explain a pod that never started. `FailedScheduling` and `ErrImagePull` are answers only Kubernetes has. This table had it backwards until 2026-09-06. |

## The observed namespace, which is a different Role and a smaller one

The table above is the namespace krow **writes** to. There is a second Role, in the namespace ARC
runs its ephemeral runners in, and it exists to archive what another controller creates and destroys.

| Resource | Verbs | Why |
|---|---|---|
| `pods` | list, watch | The archiving watcher observes terminations here. No `get`: the informer's cache is the read. |
| `pods/log` | get | The runner's output, captured on its way out — ARC deletes the pod with the job, so this is the only chance. |

**No `create`, no `delete`, no `secrets`, and no verb outside those two rows.** krow neither creates
these pods nor reaps them, and a cancel control over another controller's workload would be a button
that lies about who is in charge — ARC would reconcile the runner straight back.

### The grant this Role deliberately does not have

ARC records the exact workflow run a pod served on its own `EphemeralRunner`:
`status.jobRepositoryName` and `status.workflowRunId`. Reading them would give the Runners screen a
link to the precise run rather than to the repository's Actions list, and the object has the same
name as the pod, so it would cost one `get`.

**It was refused on 2026-09-06.** The same object's `status.runnerJITConfig` carries the just-in-time
registration config GitHub mints for that runner — ARC's `ephemeralrunner_controller.go` writes it
there and `resourcebuilder.go` builds the runner's Secret *from that field*, so the custom resource
is the primary copy and the Secret is the derivative. RBAC's unit is the verb on a resource: it
cannot express "the spec and three status fields", `ephemeralrunners/status` is not a separate read,
and a plain GET returns the whole object. **A `get` there is worth exactly what a `get` on that
Secret is worth**, and holding it while a runner is still pending means registering as that runner
and taking its job.

krow never stores or reads a secret value. That invariant had just been restored by handing runners
to ARC, and a link one click more precise is not worth writing an exception to it. The Runners screen
links to the repository instead, from `-arc-repositories`, which is configuration and reaches
nothing.

> **This table and `deploy/rbac.yaml` are now pinned to the chart by a test.**
> `TestTheReferenceManifestGrantsExactlyWhatTheChartDoes` compares the reference manifest's rules
> against the rendered ones and fails in **both** directions — including the one that produced the
> drift above, where the document is *wider* than the grant and nothing breaks. The table here is
> prose and cannot be pinned, so it is kept beside the manifest that is.

## The custom-resource namespace, which is the largest grant in the chart

A third Role, `<release>-definitions`, rendered only when `crd.enabled` is set. It lives in
`crd.namespace` — defaulting to the **release** namespace, not `krow-jobs`, and that split is the
point: authoring a job means write access *there* rather than to the namespace jobs run in, and
those are two different permissions on purpose.

Four kinds, read-only. There is no switch that widens this: `crd.authoring` used to add create, update
and delete so the screens could write the specs, and it was removed (2026-11), because a screen and a
GitOps controller both writing one object is a fight krow could not detect. A release that still sets
it renders the same Role, and NOTES.txt says the value is ignored.

| Resource | Verbs |
|---|---|
| `definitions`, `runtimes`, `inventories`, `projects` | get, list, watch |
| `*/status` (all four) | get, update |

**This is the position, not caution.** krow is the compiler: something else owns the spec, krow owns
nothing but the status, and with these verbs a compromised krow cannot author a job at all. The
status subresource is the one thing it writes — a subresource precisely so that a controller
reconciling the spec and krow reporting on it are two endpoints with two resourceVersions. Without
that split every status write would look to Argo CD like drift it should revert, and the two would
fight for ever.

**There is no `patch`, on any of the eight rows.** `internal/krow/crd` issues `Get`, `List` and
`Watch` on the resources and `UpdateStatus` on the subresources; `grep -rn "\.Patch("
internal/krow/crd/` returns nothing. The grant and the method have to be read together, which this
chart learnt the expensive way on `configmaps` — it granted `create`/`patch`/`delete` and
deliberately not `update` while the library mirror called `Update`, so every repository edit was
refused, logged and swallowed for a month. The lesson runs both ways, and the second direction is
this row: a verb no method issues is one nobody can justify later.

**`credentials` is absent and always will be.** A credential *is* a Secret krow created, so a
`Credential` CR would have to either name that Secret or carry its value. GitOps over credentials
belongs to External Secrets or Sealed Secrets, beside krow — and this Role is where an exception
would first have to appear, which is what `TestTheCRDRoleNeverGrantsAnythingOnSecrets` exists to
catch.

> **The verb lists are pinned by a test.** `deploy/helm/crd_role_test.go` decodes the rendered Role
> and compares verb lists with `slices.Equal` — by value, not by substring, because
> `strings.Contains(out, "create")` passes over a Role that grants create on something else entirely —
> once with the CRDs on and once more with the removed `crd.authoring` still set.

## What it deliberately does not grant

This list matters more than the one above.

**It was materially incomplete until 2026-09-08**, and the omission is worth keeping visible: it
described the two namespaces above and said nothing about `krow.dev` at all, so the section a
reviewer reads to bound this product's authority did not mention that under one chart value krow may
create, update and delete its own input — including a `Runtime`. The list below now ends with that
grant rather than ignoring it.

- **No verbs at all on `rbac.authorization.k8s.io`.** krow can create a
  ServiceAccount but cannot bind a Role to one, so an account it creates has exactly
  zero permissions. **There is no privilege-escalation path through this product.**
  This is what makes granting `create` on serviceaccounts safe rather than reckless.
- **No `create`/`update`/`delete` on secrets** in the default configuration.
- **No `pods/exec`, `pods/attach`, `pods/portforward`.** krow executes nothing.
- **No Deployments, StatefulSets, DaemonSets.** It emits batch workloads only.
- **Nothing cluster-scoped.** Multi-cluster and cluster-wide reads are KubeCron's
  job. krow is in-cluster, single-cluster, and its config comes from
  `rest.InClusterConfig()` — no kubeconfig is stored anywhere.
- **No write verb on any `krow.dev` kind**, and no grant at all unless `crd.enabled` is. That is the
  section above, listed here too because this is where somebody looks for the ceiling: krow reads its
  own input and writes only the status of it — no `patch`, no `secrets`, no `credentials`.

`SelfSubjectAccessReview` needs no grant: the built-in `system:basic-user`
ClusterRole gives it to every authenticated identity. krow uses it at startup and
before each apply-class action to report *exactly which verb is missing* in the UI,
rather than failing at apply time with a 403 nobody can act on (failure mode 2).

## The secrets grant, stated honestly

Requirement 15 wants "does this Secret exist?" answered when a definition is saved.
Kubernetes has no "exists" verb, and **RBAC cannot express "metadata but not data"**.
So the rule as written does technically permit reading secret values.

The restriction is enforced one level up, in the client. krow accesses Secrets only
through a metadata-only informer, which requests `PartialObjectMetadata` — the
apiserver strips everything but metadata, and the Go type it decodes into has no
`Data` field. **`corev1.Secret` appears nowhere in the codebase.** That makes the
README's claim checkable by grep rather than by trust: there is no variable in the
process that a secret value could be assigned to.

The RBAC file says this in a comment instead of pretending otherwise, and offers the
way out: drop the rule, start with `--secret-validation=off`, lose the save-time
error and the "a Secret you reference was deleted" badge. The job then fails at pod
creation with `CreateContainerConfigError`, which the archive still records.

## The optional secret-writer Role

Commented out in the file, off by default, and only relevant if you enable
`--allow-secret-creation` — the resolution to gray area 1 (a UI form that creates git
credentials). It grants `create` on secrets and nothing else: **no `update`, no
`delete`**, so krow can add a credential but never overwrite or destroy one it did
not create. Rotation stays a deliberate act outside the product.

With it enabled, the README guarantee weakens from *"krow never handles a secret
value"* to *"krow never stores or reads a secret value; at your explicit request it
can forward one, once, to the API server."* That downgrade must be written down, not
discovered.

## Job identity

`krow-job-default` (and per-definition accounts like `krow-job-nightly-report`) have
**no RoleBinding at all**, and every emitted pod sets
`automountServiceAccountToken: false` — the token is not even mounted. A job that
could reach the API server with krow's own token could create CronJobs, which would
make every job a potential scheduler. The separation is not hygiene, it is the thing
that keeps requirement 23 true.

The `krow-jobs` namespace carries `pod-security.kubernetes.io/enforce: restricted`.
Emitted pods are `runAsNonRoot` + `readOnlyRootFilesystem` + drop ALL + seccomp
`RuntimeDefault`, so the restricted profile is enforceable rather than aspirational —
if the emitter ever regressed, the namespace would reject the pod.
