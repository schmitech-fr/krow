# krow Helm chart

Deploys the whole product: one Deployment, one Service, one PVC, and the RBAC.
There is no database server, no Redis, no scheduler and no worker pool to
deploy, because Kubernetes already provides scheduled triggering, retries,
timeouts, concurrency policy and cleanup — and every one of those must keep
working while krow is down.

```sh
helm upgrade --install krow deploy/helm/krow -n krow --create-namespace
```

## Read this before exposing it

**krow's own authentication is off by default.** With it off, anyone who can
reach the UI can create a Job that runs arbitrary code in the cluster, as the job
ServiceAccount: reaching this Service is equivalent to running code in the cluster.

krow has accounts, roles, organisations and OpenID Connect single sign-on; turn
them on with `auth.enabled` (see the `auth:` block in `values.yaml` for the first
administrator's password, `secureCookie`, `trustedProxyCIDRs` and `oidc`):

```yaml
auth:
  enabled: true
  existingSecret: krow-bootstrap   # key KROW_BOOTSTRAP_ADMIN_PASSWORD
  secureCookie: true               # any install behind TLS
ingress:
  enabled: true
  host: krow.internal.example.com
```

The chart **refuses to render an Ingress** unless authentication is on, an
authentication middleware is attached, or you state that it is handled elsewhere:

```yaml
ingress:
  enabled: true
  host: krow.internal.example.com
  annotations:
    traefik.ingress.kubernetes.io/router.middlewares: infra-forward-auth@kubernetescrd
```

```yaml
ingress:
  enabled: true
  acknowledgeNoAuth: true   # a VPN, a mesh, or an authenticating proxy handles it
```

This is a guard against a mistake with no symptom, which is the kind worth a
hard failure. A proxy in front can say who may reach krow; only krow's own
accounts can say who may launch a given job or read a given credential, which is
why it grew them.

### The other door

An Ingress is not the only way to reach the UI. The Service is a ClusterIP, so
every pod in the cluster can dial it, and "reaching the UI is equivalent to
running code" is true of that route too. `networkPolicy.ingressFrom` is what
gates it, and **empty means the release namespace only** — not "no restriction".

Enabling an Ingress while leaving it empty is refused for the same reason as the
guard above, except the symptom here is the opposite kind: not a silent hole but
a silent blackhole. The controller lives in another namespace, so its requests
never arrive, and krow's logs show nothing because there is nothing to show. Name
the namespace instead:

```yaml
networkPolicy:
  ingressFrom:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: traefik
```

Or `networkPolicy.allowIngressFromAnySource: true` to admit the whole cluster
deliberately. If probes start failing after narrowing this, the cause is kubelet
traffic arriving from the node rather than from a pod — whether a NetworkPolicy
applies to it is up to the CNI, and the fix is an `ipBlock` for the node network.

## The namespaces

| Namespace | Holds |
|---|---|
| release namespace (`-n krow`) | the product: Deployment, Service, PVC, its ServiceAccount |
| `jobs.namespace` (default `krow-jobs`) | nothing but the workloads krow emits |
| `arc.namespace` (default `<release>-arc`) | ARC's runner pods, which krow watches and archives — only when `arc.enabled` |

krow's Role is scoped to the **second** one, and to the third — read-only — when it exists. So the credentials the product
holds cannot touch its own Deployment, its own storage, or anything else in the
release namespace. The blast radius of a compromised krow is one namespace
containing only generated Jobs.

The jobs namespace enforces the `restricted` Pod Security Standard, because the
code that runs there is supplied by whoever can reach the UI. The emitter
already sets every field `restricted` requires, so enforcement should never
reject a krow-generated pod — and if it ever does, that is a bug surfacing
loudly rather than a workload quietly running with more privilege than intended.

Both the namespace and the archive PVC carry `helm.sh/resource-policy: keep`.
`helm uninstall` must not delete running Jobs, scheduled CronJobs, or the record
of what ran.

### The ARC namespace is a containment boundary, not filing

krow runs no self-hosted runners of its own. It **observes**: ARC scales runner
pods in `arc.namespace`, krow lists and watches them and reads their logs, and a
workflow run lands in the same archive as every other run — the history and the
retained output ARC does not keep. Set `arc.enabled=true` and that containment
exists whoever installed ARC.

**ARC itself is optional.** Its two halves are installed differently.

*The controller* — once per cluster — can come from this chart:
`arcController.install=true` installs GitHub's `gha-runner-scale-set-controller`,
vendored **unpacked** under `charts/` and pinned at 0.12.1. Leave it off if ARC is
installed anywhere in the cluster already: it is cluster-scoped and a singleton,
and two controllers reconcile the same CRDs and fight (workflows queue for ever,
pods appear and vanish). **Helm never upgrades a subchart's CRDs**, so moving
versions means `kubectl apply --server-side -f charts/gha-runner-scale-set-controller/crds/`
by hand, first.

*The runner scale sets* — one per repository, the shape GitHub forces — are
installed with GitHub's own `gha-runner-scale-set` chart, **into `arc.namespace`**,
and listed in `arc.repositories` so their runs link back to the repository. They
used to be vendored here as `arcRunnerSet` / `arcRunnerSetSecond`, one copy-pasted
values block per repository; that was removed. `docs/RUNNERS.md` has the commands.
Three things the removed guard enforced are now yours to set on that chart:

- `--namespace` equal to `arc.namespace`. Anywhere else, every ephemeral runner pod
  — running whatever a pull request says — lands without this containment.
- `githubConfigSecret` as the **name** of a Secret you created, never the inline
  token or App key, which would put a credential into Helm's release history.
- `template.spec.containers[0].resources` with **limits**: the quota below is on
  `limits.*`, so the apiserver refuses a runner pod that declares none, and from
  GitHub's side that is a job queued for ever. Leave `containerMode` unset —
  `dind` needs a privileged container `baseline` rejects, and `kubernetes` needs
  the apiserver egress the NetworkPolicy excludes.

The controller needs no RBAC of krow's making in the runner namespace: with
`flags.watchSingleNamespace` empty it gets a ClusterRole, and the scale set chart
binds it a Role in the runner namespace. Setting that flag to anything but
`arc.namespace` is refused, because a controller with no permission on the
`AutoscalingRunnerSet` reconciles nothing and logs a forbidden error on every
pass — which reads as ARC being broken rather than as one string being wrong.

What krow may do there is read: `list`/`watch` on pods and `get` on `pods/log`,
which is exactly what the archiving watcher calls. No create, no update, no
delete — a compromise of the product cannot reach into the namespace running a
pull request's code, and cannot forge history there either.

A runner pod executes arbitrary code from a repository — whoever can open a pull
request writes it. An ordinary krow job had an author who got through the UI, and
it mounts real credentials: machine SSH keys, vault passwords. Those two must not
share a namespace, a ServiceAccount, a NetworkPolicy or a quota, which is why
this is a third namespace rather than the second.

The containment is krow's, because ARC ships none of it. The namespace enforces
`baseline` while the jobs namespace stays `restricted`: a runner writes to its own
filesystem and, in the modes that build images, needs privileges `restricted`
forbids. `privileged` is the line this will not cross, at any level.

Two more controls come with it: the NetworkPolicy denies **all** ingress and
allows egress to `0.0.0.0/0` **minus** the RFC1918 and link-local ranges, because
a pull request must not be a route into your network; and a ResourceQuota bounds
what a runaway matrix can consume, since neither krow nor a scale set's own
`maxRunners` bounds the namespace as a whole.

That quota has a consequence worth knowing before the first job queues: a quota on
`limits.*` means the apiserver refuses any pod that declares none, and ARC's
default runner spec declares none. The failure is quiet from GitHub's side —
jobs queue, no pod ever appears, and the only explanation is an event on ARC's
`AutoscalingRunnerSet`. Set `template.spec.containers[0].resources.limits` in the
scale set's values.

Unlike the runner namespace this replaces, it carries
`helm.sh/resource-policy: keep`. Its tenant is another product now, and deleting
the namespace would take ARC's AutoscalingRunnerSets and listeners with it —
`helm uninstall krow` must not uninstall somebody else's release.

## What the RBAC cannot do

Verified by `TestRoleCannotEscalate` in `deploy/helm/render_test.go`, not just
asserted here:

- **No verbs on `rbac.authorization.k8s.io` at all.** krow can create a
  ServiceAccount and can never grant it anything, so there is no path from
  "krow creates an identity" to "that identity has permissions".
- **No `update`, `patch` or `delete` on Secrets.** krow can write a credential's
  Secret once and can never change or remove it afterwards. (Reading is a different
  matter and RBAC cannot prevent it — see the caveat below.)
- **No `pods/exec`, no `pods/attach`, no `pods/portforward`.** It cannot get a shell
  in a workload it created.
- **No Deployments, StatefulSets or DaemonSets.** It cannot create anything that
  outlives a job.
- **No wildcards, no `deletecollection`, nothing cluster-scoped.**

One honest caveat, stated because the Role alone does not carry it: RBAC cannot
express "metadata only", so `list` on secrets does permit reading values over
the wire. The guarantee that krow never reads a secret value is enforced by the
client (a metadata-only informer returning `PartialObjectMetadata`, whose Go
type has no `Data` field) and by `model.SecretRef` having nowhere to put one.
`corev1.Secret` appears nowhere in the codebase — grep for it.

Check the result yourself:

```sh
SA=system:serviceaccount:krow:krow
kubectl auth can-i create cronjobs    -n krow-jobs --as=$SA   # yes
kubectl auth can-i create rolebindings -n krow-jobs --as=$SA  # no
kubectl auth can-i delete secrets      -n krow-jobs --as=$SA  # no
kubectl auth can-i patch secrets       -n krow-jobs --as=$SA  # no
# `list` is yes and returns values — see the caveat above. The Role cannot narrow it.
kubectl auth can-i create pods/exec    -n krow-jobs --as=$SA  # no
```

## Storage

The archive is `meta.db` plus one zstd log shard file per day.

**ReadWriteOnce, and do not change it to ReadWriteMany.** SQLite over a network
filesystem is a corruption path: advisory locking is unreliable over NFS, and
WAL mode needs shared memory a network client cannot get. Point
`storage.className` at a block class. If the cluster's default class is
NFS-backed and you have no other option, set
`storage.acknowledgeNetworkFilesystem=true` and know what you accepted.

Retention deletes whole per-day shard files rather than running a bulk `DELETE`,
so the volume needs no headroom for a `VACUUM`. Size it for the logs you keep,
not twice that.

### Retention

**On by default, at 30 days.** It runs as a CronJob this chart installs, calling
`krow -retain` from the same image — not as a timer inside the server, because
deleting old things on a schedule is the shape of work krow exists to compile
into a CronJob, and a loop in here would need an exception to the product's own
rule.

```yaml
retention:
  enabled: true
  logDays: 30        # 0 keeps everything; past days are still sealed
  schedule: "17 3 * * *"
```

**Upgrading with the default deletes shards older than 30 days.** What goes is
the *output* of an old run, never the record of it: the execution row stays and
reports its logs as `expired`, which the UI shows as a date rather than as a
loss.

Two properties of the pod, both load-bearing. It runs as its own ServiceAccount
with nothing bound to it and no token — retention talks to a volume and never to
the apiserver, so a bug in the deletion path cannot reach a CronJob or a Secret.
And it carries a required `podAffinity` onto the node running krow, for two
reasons that apply to different volumes. On a block volume the PVC is
ReadWriteOnce, which means one *node* rather than one pod: several pods there
may mount it, while a pod scheduled anywhere else sits `Pending` until its
deadline fires — which looks like a retention job that timed out rather than a
scheduling problem. On a network filesystem the volume mounts anywhere, and
that is the danger: `meta.db` is in WAL mode, the WAL index is an mmap of
`meta.db-shm`, and NFS does not keep that mmap coherent between two clients. A
pass on a different node from the server works from its own picture of the
index and tears the file. The pin is therefore unconditional — until 2026-09-22
`storage.acknowledgeNetworkFilesystem=true` dropped it, and that is how one
install lost `log_shard` twice. Your own `affinity` is merged around the pin,
so a nodeAffinity you set still applies to these pods.

Deleting the execution *rows* — metadata retention — is not implemented. A row is
about 300 bytes, so it is not what fills a volume; see
`docs/step0/01-sql-schema.md` for the open question.

`fsGroup: 65532` is set because a fresh block volume mounts root-owned and the
distroless image runs as 65532 — without it the process cannot create `meta.db`.
NFS-backed volumes ignore `fsGroup`; chown the export instead.

### Backup

Off by default, because it needs an NFS export that exists.

```yaml
dbBackup:
  enabled: true
  schedule: "0 1 * * *"
  retentionDays: 15
  nfs:
    server: nas.example.com
    path: /mnt/nas-backup/backup
```

`helm.sh/resource-policy: keep` protects the PVC from Helm and from nothing else
— a corrupt volume, a deleted PV, a fat-fingered `kubectl delete pvc` all still
lose the one thing here that cannot be regenerated. This is the copy that
survives those.

**`sqlite3 .backup`, not `cp`.** The archive is open in WAL mode by a running
krow, and copying the file out from under a live writer yields a database that
restores as far as the last checkpoint and loses everything after it — silently,
because the result is a valid SQLite file. The backup API takes a consistent
snapshot of a database being written to, which is the entire reason it exists.

**The log shards are not copied.** They are the bulk of the volume, `retention`
above already bounds them, and their loss degrades to a state the product
already defines: an execution whose logs are gone reports them as `expired`. So a
restore gives back every definition, every account and the full record of what
ran, with the output of old runs missing.

This is the one pod in the chart that is not the krow image, and the one that
runs as uid 0. Both follow from the same place: the runtime is
`distroless/static`, which has no shell and no `sqlite3` — that is the point of
it — and the binary has no backup pass, so the work goes to a small image
carrying the CLI, pinned to a version rather than a moving tag. uid 0 is needed
to read the `-wal` and `-shm` files beside a database owned by 65532 while it is
being written, and to write an export mounted `no_root_squash`. The capability
set is still empty and privilege escalation is still refused; it is uid 0, not a
privileged container.

Like retention, it carries the required `podAffinity` onto krow's node — same
ReadWriteOnce reasoning — and its own tokenless ServiceAccount.

## Single sign-on

`auth.oidc.*`, and it needs `auth.enabled` — an SSO sign-in ends in a krow session, and sessions
exist only when accounts do.

```yaml
auth:
  enabled: true
  secureCookie: true
  oidc:
    issuer: https://login.example.com/realms/main   # the base, not the discovery document
    clientID: krow
    clientSecret:
      existingSecret: krow-oidc                     # carrying KROW_OIDC_CLIENT_SECRET
    redirectURL: https://krow.example.com/login/sso/callback
    roleMap: admin=platform-sre,author=developers
    label: Sign in with Keycloak
```

Four things worth knowing before you set it:

- **The issuer must be https.** krow validates the ID token by the TLS connection it arrived over
  rather than by its signature — which OIDC Core 3.1.3.7 permits for the authorization-code flow,
  and only for it. Plaintext would mean trusting an unverified token from an unauthenticated peer,
  so startup refuses it.
- **`redirectURL` is configured, never derived from the Host header.** A redirect_uri built from a
  header is one an attacker can aim, and the provider would send the code wherever it was told.
- **The role is recomputed at every sign-in.** That is the point of mapping it from a group rather
  than storing it: removing somebody from the admins group in the directory has to take their admin
  away here. The consequence is that an administrator cannot promote an SSO user from krow's own
  screens — the directory is the source of truth, which is what an organisation with a directory
  asked for. When no group matches, `defaultRole` applies, and it is `viewer`: authenticating says
  who somebody is, never what they may do.
- **Local passwords stay enabled** unless `auth.oidc.only` is set. The bootstrap administrator is
  the way back in when the provider is unreachable, misconfigured or has just rotated a secret.

An issuer whose certificate an **internal CA** signed is refused at startup (unknown authority)
until krow is given that CA. Put it in a Secret and name it:

```sh
kubectl -n krow create secret generic keycloak-ca --from-file=ca.crt=internal-ca.pem
```

```yaml
auth:
  oidc:
    caSecret:
      name: keycloak-ca
      key: ca.crt          # the default
```

The key is mounted read-only at `/etc/krow/oidc-ca/ca.crt` and named to krow by `KROW_OIDC_CA_FILE`.
It is added to the system roots, never substituted, and used for discovery and the token exchange
alike; there is no setting that skips verification. A file holding no PEM certificate fails startup.
The egress rule is unchanged — the destination is still the issuer (`networkPolicy.oidcEgressCIDRs`).

For any other file krow should see, `extraVolumes` and `extraVolumeMounts` take raw pod-spec entries.

Signing out of krow ends krow's session and not the provider's, so the next sign-in may ask for
nothing. When the provider publishes an `end_session_endpoint`, an SSO account is told so after signing
out and offered a link to sign out there too. The link sends `client_id` only: krow keeps no ID token,
so a provider that requires `id_token_hint` (Okta does) answers it with its own error page. Offered and
not automatic, because ending that session ends it for every application behind the provider.

## Project and Inventory custom resources

`crd.enabled: true`. Argo CD applies a `Project` (a repository) or an `Inventory` (a fleet and its
host keys), krow stores it and keeps it in step: add a host in git, sync, and the inventory has it.
On the screens such a row is read-only and carries a GitOps badge. See `examples/library-crs.yaml`.

The chart can declare them itself: `projects:` and `inventories:` in values, empty by default, each
entry a name plus the spec as the CRD declares it. Rendering refuses an entry when `crd.enabled` is
off (nothing would read it) or when the cluster does not serve the kind (the sync would fail with
"no matches for kind"). Offline, pass `--api-versions krow.dev/v1alpha1/Project --api-versions
krow.dev/v1alpha1/Inventory`.

The CRDs live in `crds/` and Helm installs them on `helm install`. **Helm never upgrades or deletes a
file in `crds/`** — apply a newer one with `kubectl apply -f deploy/helm/krow/crds/`.

The reconcilers read the CRs from `crd.namespace` (the release namespace by default) and get a
second Role there: `get, list, watch` on `projects` and `inventories`, `update` on their status, and
nothing else.

**`crd.organisation` decides who can see them**. Empty means `default` — the organisation krow
ensures exists on every start. The organisation must already exist: an unknown name fails the start.
A resource cannot name its own organisation; the instance decides once, here.

Job templates are not custom resources. They are authored on the screen only since 2026-11-17, when
the `Definition` and `Runtime` CRDs were removed; see CHANGELOG.md for the upgrade order.

## One replica, Recreate, and why it is not configurable

Two independent reasons, either of which is sufficient:

- the archive PVC is ReadWriteOnce, so two pods cannot mount it — which a
  rolling update requires;
- v1 has no leader election, so a second replica would duplicate every apply.
  Archiving would stay correct (`Put` upserts on pod UID); applies would not.

See [docs/step0/06-failure-modes.md](../../../docs/step0/06-failure-modes.md)
#10. Leases would be a small change later; claiming HA today would not be
honest.

The cost is a few seconds of downtime on redeploy. During it, on-demand launches
fail and **scheduled runs are entirely unaffected** — kube-controller-manager
triggers those.

## Probes

Readiness is `/readyz`, which turns 503 when the database, the schema, the
runtime catalog or the apiserver is unusable, and names which one. Liveness is
`/healthz`, which checks nothing else on purpose: restarting cannot fix an
unreachable apiserver, and a liveness probe wired to a dependency turns someone
else's outage into a crash loop.

## The runtime catalog

The image ships defaults at `/etc/krow/catalog`. `catalog.runtimes` mounts a
ConfigMap at that path, which **replaces** the baked-in defaults rather than
merging with them — that is how mounting over a directory works, and pretending
otherwise would silently drop runtimes. Copy forward the entries you still want
from the repo's `catalog/` directory.

```yaml
catalog:
  runtimes:
    python-3.12.yaml: |
      apiVersion: krow.dev/v1alpha1
      kind: Runtime
      ...
```

krow re-reads the directory periodically, so `helm upgrade` picks up a new
runtime without a restart. The pod rolls anyway (checksum annotation) so the
change is visible in the rollout rather than silent.

## State of the write path

**Manifest emission is not implemented yet.** Definitions can be created,
edited, validated and stored; nothing is applied. Saving a scheduled job does
not install a CronJob, and Run now returns 503. The UI states this on every
page and so does the post-install output — a chart that deploys a product should
not let you discover that in production.

`secrets.allowCreation` is refused for the same reason: the write-only secret
path depends on
[gray area 1](../../../docs/step0/README.md#1-the-ui-creating-git-credential-secrets-contradicts-the-secrets-rule-decision-needed),
which is awaiting a decision, and granting the permission now would create a
grant nothing uses.

## Testing the chart

`helm lint` checks that the templates produce parseable YAML. It does not check
that the YAML is a valid Kubernetes object — a `Deployment` with
`readOnlyRootFileSystem` (wrong case) lints clean, renders clean, and is
silently ignored by the apiserver.

So `deploy/helm/render_test.go` strict-decodes every rendered document into the
real `k8s.io/api` types with unknown-field rejection on, and asserts the
invariants that matter by value: the two identities are distinct, the job SA
carries no token, the Role cannot escalate, the replica count is exactly one,
the security context is `restricted`, and both guards refuse their dangerous
input while their escape hatches still work.

Two golden renders are committed (`ci/rendered-default.yaml`,
`ci/rendered-full.yaml`) so a template change has to be reviewed as a diff:

```sh
go test ./deploy/helm            # verify
go test ./deploy/helm -update    # accept an intended change
```

## What this chart deliberately does not deploy

No Postgres, no Redis, no scheduler, no queue, no worker pool — and no
ServiceMonitor, because `/metrics` is not implemented yet and shipping a scrape
target for an endpoint that does not exist produces a permanently red alert
rather than observability.

The test to apply to anything you are tempted to add: **if the product being
switched off would break it, it belongs to Kubernetes.**
