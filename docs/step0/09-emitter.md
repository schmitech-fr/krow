# 9 — The emitter and the apply path

The compiler. A definition goes in, Kubernetes manifests come out. This is the whole
product in one sentence, so this document is mostly about the things that are *not*
inputs.

## What is a constant, and why

Three properties are hard-coded in `internal/krow/emit`, unreachable from a catalog
file, a definition, or a caller:

| Fixed | Why it cannot be a field |
|---|---|
| `restartPolicy: Never` | With `OnFailure` the kubelet restarts the container in place, and every earlier attempt's output becomes unreachable. The archive keys on **pod UID** precisely so each retry is its own row with its own logs. |
| The container security context | non-root, read-only root filesystem, all capabilities dropped, seccomp `RuntimeDefault`, no privilege escalation. Applied identically to the main container, the dependency installer and the git clone — there is no case where one should be laxer. |
| `automountServiceAccountToken: false` | A batch job needs no API access. A projected token is a credential for a compromised script to steal — not a useless one, *none*. |

The runtime descriptor may choose the UID/GID and which directories are writable. It
may not choose whether the root filesystem is writable. `podSecurityContext` refuses a
`runAsUser` of 0 even if a catalog file asks for it.

`TestSecurityInvariants` asserts all of it by value across every scenario, because each
one is a field a refactor could silently drop.

## Purity, and what that buys

The emitter performs no I/O. Images are resolved before it runs, the catalog entry is
handed to it, and it never touches the API server. Same input, byte-identical output —
which is what makes the golden files meaningful and the spec hash a valid drift signal.

`TestDeterministic` builds each scenario nine times and compares bytes. Map iteration
order is the usual way this breaks, and it breaks *intermittently*, which is the worst
way to find out. Every map that reaches the output goes through sorted keys or through
`encoding/json`, which sorts them for us.

Six golden files cover all six code × runtime shapes plus both egress extremes:

```
snippet-catalog-scheduled.yaml   snippet-catalog-ondemand.yaml
git-catalog-credentials.yaml     in-image-custom.yaml
deny-all-egress.yaml   allow-all-egress.yaml   https-egress.yaml   ansible-inventory.yaml
```

`TestEmittedObjectsStrictDecode` decodes every document into `k8s.io/api` types with
unknown-field rejection on. That is not ceremony: a `Deployment` with
`readOnlyRootFileSystem` (wrong case) marshals fine, applies fine, and is **silently
ignored** by the apiserver — the pod runs with a writable root filesystem and nothing
ever says so.

## Injection, twice over

Two places take user input into something that could execute it.

**Parameters never become shell tokens.** The emitter produces exec-form argv only.
The runtime's `argsTemplate` is rendered **element by element** — never joined and
re-split, because splitting is where quoting bugs live and an argument containing a
space has to survive as one argument.

**The git clone is the one shell script the emitter produces**, and it contains no user
data at all:

```sh
set -eu
git init --quiet .
git remote add origin "$KROW_GIT_URL"
git fetch --quiet --depth "$KROW_GIT_DEPTH" origin "$KROW_GIT_REVISION"
git checkout --quiet FETCH_HEAD
```

The URL, revision and depth arrive as environment variables. A repository called
`https://x/y.git"; touch /tmp/pwned; echo "` is then just a repository that does not
exist. `TestGitCloneNeverInterpolatesIntoTheScript` submits exactly that and asserts
the string appears in `env` and nowhere in `command`.

`git init` + `fetch` rather than `git clone`, because clone cannot fetch an arbitrary
commit SHA — only a branch or tag. Fetching the exact object is the only way to honour
a pinned revision, and pinning is the whole point.

## Content addressing

Code and parameter ConfigMaps are named by content hash and marked `immutable: true`.
Together those mean an edit is safe: changing the script produces a **new** ConfigMap
and a new CronJob revision, so a running occurrence can never have its file swapped
underneath it. Immutability also lets the kubelet skip the watch.

`TestContentAddressedConfigMapsChangeWithContent` asserts both halves — a changed
snippet gets a new name, and identical content gets the same name, or every apply would
churn the CronJob for nothing.

## Parameters are in two places on purpose

They go into the parameter ConfigMap (consumed with `envFrom`) **and** into a
`krow.dev/parameters` annotation on the pod template. The duplication is deliberate:
the archive watcher is independent and must be able to record what an occurrence ran
with by reading the pod alone — without resolving a ConfigMap that may already have
been garbage-collected, and without consulting krow's database.

## Egress

**DNS (port 53, to the cluster resolver) is the floor under every mode.** This reversed an
earlier decision: `deny-all` used to emit an empty egress list, and the failures it produced —
"Temporary failure in name resolution", five retries deep in an installer's output — blamed
everything except the policy. `deny-all` is now a legacy value that reads as `dns-only`
everywhere; `TestTheEgressFloorIsDNSAndNothingElse` pins both the floor and its narrowness.

**Declaring a need opens its port.** Declared packages open TCP 443 to public addresses (the
install must reach its index; `TestDeclaredPackagesOpenTheIndexPort`), and a declared inventory
opens TCP 22 to exactly the hosts' resolved addresses
(`TestTheInventoryReachesArgvTheMountAndThePolicy`). The declaration is the opt-in; there is no
separate network field to remember. The widening is pod-wide for the pod's lifetime, because a
NetworkPolicy selects pods and cannot give an init container a different network than the
container beside it — a job that must run sealed bakes its dependencies into a custom image and
declares none.

`https` sits between the floor and everything: DNS plus TCP 443 to public addresses, for jobs
that call APIs without declaring packages.

`allow-all` emits `0.0.0.0/0` with RFC1918 and `169.254.0.0/16` in `except`. "Allow the
internet" must not also mean "reach every other service in the cluster and the cloud
metadata endpoint" — that is the SSRF that turns a batch job into cluster credentials.
`TestAllowAllExcludesPrivateRanges` pins the exclusions.

Ingress is always empty: nothing should ever connect *to* a batch job.

## The apply path

`internal/krow/apply` does the I/O the emitter refuses: resolve images, build, send.

**Order is correctness, not tidiness.** ConfigMaps, ServiceAccount and NetworkPolicy
first; the workload last. A partial apply then leaves prerequisites without a workload —
harmless and re-appliable — rather than a workload referencing objects that do not
exist, which surfaces as a pod stuck in `ContainerCreating` with a message nobody
connects back to the save.

**Server-side apply with `force: false`.** A conflict means another field manager owns
fields krow set. It is reported and the apply stops; forcing is how two controllers
fight forever, each looking correct in its own logs. This is failure mode 7 made
executable, and `TestConflictSurfacesRatherThanBeingForced` pins it.

**Nothing waits for a workload.** Blocking until a Job finishes would put a product
goroutine on the critical path of an execution — the tripwire the whole design is built
around. The archive learns what happened from the watcher, independently.

**Saving an on-demand definition creates no Job.** It applies the prerequisites and
stops, so a later launch is a single create. `TestApplyOfAnOnDemandDefinitionInstallsNoWorkload`
pins that, because creating one would make "on demand" mean "once now, plus whenever
you press the button".

### Errors that name the fix

An RBAC denial says which permission is missing and which file grants it. "Permission
denied" sends someone to read logs; naming the verb, the resource and
`rbac.yaml` sends them to edit a Role.

## Resolution

`internal/krow/resolve` reads the digest the catalog file already recorded. No registry
call, so saving a definition works in an air-gapped cluster and does not depend on
Docker Hub being reachable.

Both resolvers set `Verified: false`, and that is the honest answer rather than
laziness: neither contacted a registry, so neither knows the digest still exists.
Recording "verified" for an unchecked reference would make a later `ErrImagePull`
inexplicable. A verifying resolver is a registry client and goes behind the same
interface — as does the phase-2 building resolver, which is why `ImageRequest` already
carries the code and the dependencies it would need.

## Known gaps

- **The archiving watcher is not written.** A real cluster runs the emitted jobs and
  nothing new appears in the history. That is the next milestone.
- **`Verified` is always false.** See above; the fix is a resolver, not a change here.
- **Compiled languages have no catalog runtime.** `command` + `argsTemplate` is a
  single exec, and Rust needs compile-then-run. Shipping a `rustc` entry that compiles
  and never executes the binary would be worse than not shipping one, so Rust, C# and
  C++ are `in-image` cases: build in CI, point krow at the image. The clean fix is an
  optional `prepareCommand` rendered as an extra init container, which the emitter's
  existing init-container machinery would carry unchanged.
- **Java is single-file-source only** (`java Foo.java`), and PHP has no Composer step,
  for the same reason: resolving a dependency tree at job start is a build, and krow
  does not build.
