# Try it locally

A guided tour of the local stack: what to click, what to look for, and what is deliberately
fake. Everything below runs with nothing installed but Docker.

```sh
docker compose up -d --build --wait
```

`--wait` blocks until the container reports **healthy**, which for krow means `/readyz` passes:
database reachable, migrations applied, runtimes loaded. Without it the command returns while
the first boot is still seeding a week of history.

Then open **<http://localhost:18080>**.

To start over from an empty database:

```sh
docker compose down -v && docker compose up -d --build --wait
```

---

## What is real and what is not

Demo mode attaches an **in-process fake Kubernetes**. It is the fake clientset from client-go —
a real object tracker — so the production apply, secret-write and mirror code paths run against
it unchanged.

| Real | Not real |
|---|---|
| The store, the archive, the log shards (same schema, same zstd blobs) | The cluster: it is in-process and vanishes on `down` |
| Manifest compilation — the emitter is the shipping one | Execution: nothing schedules, no image is pulled, no pod ever starts |
| The apply: CronJobs, Jobs, ConfigMaps and NetworkPolicies really land, and are countable | The runs in the history: all generated, including the ones you launch |
| Credential creation: a Secret really is written | Apiserver validation: the fake accepts objects a real one would refuse |
| The archiving watcher — the same component a cluster gets | The kubelet: a fake one gives each Job a pod and terminates it, so the watcher has something to observe |

The last row matters if you are evaluating the emitter: a working demo is **not** evidence that
a manifest is valid. The golden tests are (`go test ./internal/krow/emit`), and they strict-decode
every document into the real `k8s.io/api` types.

`curl -s localhost:18080/debug/info | jq` prints the configuration, the loaded runtimes, the
schema versions, and — in demo mode — a count of what is actually in the fake cluster.

---

## 1. The seeded data

The landing page is the **overview**: success rate, runs per bucket, what needs attention,
what is slowest, and whether the archiving watcher is actually recording — every figure
labelled with the window it covers. *Definitions* has **eleven definitions**, chosen so that every shape the model can express
appears at least once: all six code × runtime combinations, every package manager and parameter
type, a suspended job, and one that has never run.

One of them, **Configure the edge fleet**, is an Ansible playbook — the runtime krow borrows its
vocabulary from. Open it and note what is *not* there: no inventory service, no credential vault,
no callback receiver. The inventory is a path inside the cloned repository
(`--inventory=inventory/edge.ini`), the SSH key and the vault password are credentials projected
as files, and the extra vars are the survey. It reached the catalog as one YAML file, which is the
claim "Ansible is one runtime among many" being true rather than asserted.

**Executions** has a week of history. Look for the awkward states, which are the point:

- a run that **succeeded with no logs** — the pod was collected before its output was captured
- one whose logs **aged out of retention**, distinct from the above
- one where **log capture itself failed**, on a run that succeeded
- a **truncated** bundle from a runaway loop (head and tail kept)
- a pod that **never started** because a referenced Secret was missing — no exit code at all
- a **retried failure**: one occurrence, four rows, because each retry is a fresh pod

Two states that differ are displayed differently. "No logs" and "logs we lost" are not the same
fact, and conflating them is how an archive starts lying about itself.

## 2. The flow the product is built around

**Repositories** and **Credentials** — the two things you register before authoring a job, one
screen each.

**a. Add a credential.** *Add a credential* → type the value in. It goes straight to the
(fake) apiserver and is never written to SQLite, never logged, and never rendered back — not
even into the form after a validation error, which is why a rejected submission makes you
retype it. Search the page for your value afterwards; it is not there.

**b. Use it to register a repository.** The **Credential** field is a picker, and it only
offers *git* credentials — attaching a database password to a clone URL is a job that fails on
its first run for a reason nobody connects back to the field. Try it: register a credential of
type *"Something the job needs at run time"* and it will not appear in the repository picker.

**c. Author a job from that repository.** The repository row has a **Create a job** button. The
URL, the paths and the credential arrive from the library — resolved server-side from the same rows
the save path reads, so what you see is what would be saved. There is no box for a clone URL and no
box for a branch: a job clones a repository the library describes, at the revision that row
declares, and it follows that row: when the repository's branch or URL changes, the job takes it. krow
asks no forge for anything — the clone container fetches the branch on every run and the archive
records which commit it checked out.

**d. Add a secret to the job.** Step 5, *Secrets*. Two pickers: a credential from the
Credentials screen, then one of **that credential's declared keys**. Change the credential and the key list changes
with it.

There is no field for a Secret name. That is the rule you can test from outside:

```sh
# A credential that was never registered: refused, and the message says where to fix it.
curl -i -X POST localhost:18080/jobs \
  --data-urlencode name=probe --data-urlencode codeKind=snippet \
  --data-urlencode snippetFilename=main.py --data-urlencode 'snippetContent=print(1)' \
  --data-urlencode runtimeKind=catalog --data-urlencode runtimeRef=python-3.14 \
  --data-urlencode scheduleMode=on-demand \
  --data-urlencode secret.name=x --data-urlencode secret.credentialRef=never-registered \
  --data-urlencode secret.key=token --data-urlencode secret.target=env \
  --data-urlencode secret.destination=STOLEN \
  --data-urlencode cpuRequest=100m --data-urlencode cpuLimit=1 \
  --data-urlencode memoryRequest=128Mi --data-urlencode memoryLimit=512Mi \
  --data-urlencode ttl=86400 --data-urlencode serviceAccount=krow-job-default
# -> 422, "no credential named ... in the library"
```

Now try to smuggle a Secret name past the picker by adding
`--data-urlencode secret.secretName=krow-cred-my-github`. It is **not** rejected as forbidden —
it is simply not read. The field does not exist on the wire, so the reference is left without a
credential and refused for that instead. The same applies to `gitCredentialsSecret` on a clone.

**e. Save it.** Watch the fake cluster:

```sh
curl -s localhost:18080/debug/info | jq .fakeClusterObjects
# {"configmaps": 1, "cronjobs": 1, "jobs": 0, "networkpolicies": 1}
```

The CronJob, its content-addressed ConfigMap and its NetworkPolicy are there. Press **Run now**
and `jobs` becomes 1.

**f. Read the run.** It appears in the history a couple of seconds later, and the page says
*no container ran* — because none did.

The path it took is worth knowing, because it is the product's own: krow created a Job, the fake
kubelet gave that Job a pod and marked it Succeeded, and the **real** archiving watcher noticed
the termination and wrote the row. Nothing in that chain is a demo shortcut except the kubelet.
Watch it happen:

```sh
docker compose logs -f | grep -E "launched|simulated pod|archived an occurrence"
```

The output is there too, one section per container in the order they ran — for a git job, the
clone and the dependency install before the main container. It says, in the output itself, that
nothing executed.

What the sections contain is generated, because client-go's fake clientset answers every log
request with the literal string "fake logs". Everything around them is real: the watcher's
sectioning, the ordering, the size cap and the compression into the day's shard all run exactly as
they would against a cluster.

## 3. Things worth deliberately breaking

- **A dependency cache on the Ansible runtime.** Put anything in *Cache PVC* with
  `ansible-2.21` selected. Refused: `ansible-galaxy` has no cache directory to mount it at, so it
  would be attached and never written to. `python-3.14` accepts the field, because pip does — with
  `krow-pip-cache`, which the demo provisions labelled for its organisation.
- **Somebody else's cache.** Put any other name in *Cache PVC* on a pip job. Refused: the claim does
  not exist, and one that existed would have to carry `krow.dev/organisation` set to the template's
  organisation, because it is mounted read-write in a namespace every organisation shares.
- **A branch instead of a commit.** Put `main` in the revision field. Refused: with a floating
  ref, the same spec hash would run different code on different days.
- **A six-field cron.** `*/30 * * * * *` is valid for most cron parsers and invalid for
  Kubernetes. Refused, and the message says there is no seconds field.
- **`1 GB` as a memory limit.** Refused as a quantity, at the form rather than at apply time.
- **A 48-character job name.** Refused, and the message explains that a CronJob name caps at 52
  characters because the controller appends the occurrence suffix.
- **Delete a credential a job uses.** It asks first: the question names the jobs it would break,
  and the delete goes through only once you type the credential's name. Nothing running breaks —
  a job copied the Secret name into its own spec — but those jobs fail to start at their next run,
  and each says so on its own page.
- **Type a time zone that does not exist.** The next-run preview uses the same restricted parser
  the save path does, so a preview never shows run times for an expression the apiserver would
  refuse.

## 4. Convert between the two availability regimes

Open any job with no schedule and press **Turn into a scheduled job**. Then convert it back.

That works in both directions and cannot get stuck halfway because there is no job *type* to
migrate — a schedule is one nullable field on the spec, so the conversion is a plain update. The
notice afterwards states what changed about availability: a scheduled job survives krow being
down, because the CronJob is in the cluster and `kube-controller-manager` triggers it. Launching
on demand does not.

## 5. Edit the runtime catalog without rebuilding

Adding a runtime is a YAML file, never a code change. On a local disk, uncomment the bind mount
in `docker-compose.yml`:

```yaml
- ./catalog:/etc/krow/catalog:ro
```

Copy `catalog/python-3.14.yaml`, change the name, version and digest, and it appears in the
picker within a minute — the **Runtimes** screen shows when the catalog was last loaded.

> On a mapped network drive this bind mount silently resolves to an empty directory and would
> leave krow with no runtimes at all, which is why it ships commented out.

## Troubleshooting

```sh
docker compose logs -f            # structured JSON on stdout
docker compose ps                 # healthy / unhealthy
curl -s localhost:18080/readyz    # names the failing component, if any
```

If the container is `unhealthy`, `/readyz` says which of database, schema, catalog or
Kubernetes is the problem. The health check is the binary probing its own `/readyz` — the image
is distroless and has no shell or curl to do it with, which is deliberate.
