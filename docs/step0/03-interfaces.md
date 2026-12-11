# 3 — Boundary interfaces, and the shared/private line with KubeCron

Files: `internal/archive/port.go` (shared), `internal/krow/port/port.go` (krow).

## The line

```
internal/                        SHARED — krow and kubecron both import
  archive/       model.go        Execution, LogBundle, Shard, Phase, LogState
                 port.go         ExecutionStore, LogSink, LogSource, ShardStore,
                                 Watcher, TerminationHandler
  sqlitex/                       DSN + pragmas, migration runner, day-shard open
  kube/                          in-cluster config, informer factory, metadata client
  logstream/                     pod log stream → SSE frames
  httpx/                         SSE writer, request-id middleware, error rendering

internal/krow/                   KROW ONLY
  model/                         Definition, RuntimeDescriptor
  port/                          Store, Catalog, ImageResolver, CodeDelivery,
                                 ManifestBuilder
  emit/                          the manifest builder — the core of the product
  catalog/                       YAML loader + digest-refresh proposer
  resolve/                       ImageResolver implementations
  store/                         SQLite implementations of Store
  ui/                            templ components, handlers
```

**What makes the archive shareable.** It does not know what a Definition is. The link
back to whatever produced a workload is an opaque pair — `SourceKind` +
`SourceKey` — written by whoever owns it. krow writes `"krow.definition"` and a
definition ID; KubeCron writes `"observed"` for workloads it merely watches. Neither
imports the other's model, and the archive schema in SQL is a separately-versioned
migration component (`archive`) that KubeCron ships and the `krow` component that it
does not.

That is also why `execution_parameter` (a krow table) has no foreign key into
`execution` (an archive table): a cascade across that line would be a claim about
ownership that is not true.

**What is deliberately *not* shared.** `emit/` is the whole point of krow and
KubeCron must never gain it — KubeCron is read-only, and a shared "apply" helper is
how read-only products stop being read-only. `resolve/` stays private for the same
reason: KubeCron reads digests off running pods, it does not resolve them.

## Interface catalogue

### `archive.ExecutionStore` — metadata half, shared

`Put` is idempotent on `PodUID`. The watcher may deliver the same terminal pod
several times — informer resync, product restart, a second replica — and the archive
must not grow a row each time.

`List` takes a **cursor, not an offset**. `OFFSET` on a feed that grows while you page
through it skips rows; the cursor is derived from `(CreatedAt, ID)` and is opaque to
the caller.

`SetLogState` is separate from `Put` because the two happen at different times and
fail independently: the metadata row is written the moment the pod terminates, the
blob lands afterwards and may fail on its own. A run that succeeded with logs we
could not capture is a real outcome and the schema records it as one.

`Stats` exists as a method rather than a caller-side loop so the aggregation stays in
SQL. A "success rate over 24h" widget that streams a day of rows into the UI process
is how a dashboard takes down its own product.

### `archive.LogSink` / `archive.LogSource` — split on purpose

`LogSink.Store` takes `[]LogSectionReader` — lazily-opened streams, one per container
in run order — rather than a `[]byte`. Large output is compressed as it arrives and
never fully materialises in the heap; the sink enforces `MaxLogBytesPerExecution`
(32 MiB) by keeping head and tail and marking the bundle truncated, so a runaway loop
cannot fill the archive volume and take the product down with it.

They are two interfaces because KubeCron's UI needs reads with no ability to write,
and the retention job needs neither.

### `archive.ShardStore` — the only thing allowed to destroy data

Separate interface, deliberately. `Drop` unlinks the file, then the caller calls
`ExecutionStore.ExpireLogs` for the same day. The ordering matters and is documented
at the call site: a crash between the two must leave rows claiming logs that are gone
(recoverable: the next pass fixes them) rather than a file nobody references
(unrecoverable: it leaks until someone notices the disk).

### `archive.Watcher` / `archive.TerminationHandler` — the independence property

`Watcher` is **not** a callback from the apply path, and this is the single most
consequential design decision in the archive. An occurrence of a CronJob applied once,
months ago, by a process that has restarted since, must still be archived. So the
watcher discovers work by observing the cluster and never by being told. It follows
that it also archives pods carrying no krow label at all, under `SourceKindObserved`
— which is exactly the behaviour KubeCron wants for free.

`TerminationEvent` arrives fully resolved: everything read out of the informer caches
already, so the handler makes no API calls of its own except to stream logs. That
keeps the handler testable without a cluster, and keeps the apiserver load
proportional to terminations rather than to events.

`PodDeleted` distinguishes a status update from a DELETE — the case where logs are
already unreachable and the row must be written with `LogStateMissing` rather than
dropped. Losing the logs is acceptable; losing the fact that something ran is not.

`HasSynced` exists so the UI can distinguish "no executions" from "we have not
finished listing yet". Those look identical and mean opposite things.

### `port.Store` — composed from narrow parts

`DefinitionReader`, `DefinitionWriter`, `LibraryReader`, `LibraryWriter`. `Store` composes them
(a `ProposalStore` for digest proposals was designed here, never implemented, and removed
with migration 0028)
and exists for the composition root only; consumers depend on the narrowest one that
works. A single fat interface would force any read-only consumer to implement writes
it must never perform.

`DefinitionWriter.Delete` removes the definition and **does not** delete the emitted
objects. Deleting a CronJob stops scheduled work; that must be an explicit act, never
a side effect of tidying up a UI list.

### `port.ImageResolver` — narrowed from the spec, on purpose

The spec calls for `JobSpec -> image digest`. The implemented input is `ImageRequest`
= `{Runtime, Code, Dependencies, Purpose}` — the subset that can influence the answer.

The narrowing is deliberate and is what keeps the phase-2 build-on-demand resolver
implementable: a builder needs the code and the dependency list, which are present,
and nothing else, which is not. Handing it the whole definition would let it reach
for the schedule or the secret refs, and then `ImageResolver` is no longer a boundary.

`Purpose` (`main` | `deps`) selects which image of a descriptor is wanted, because
the dependency-installer image is usually a different variant of the same runtime.

`ResolvedImage.Verified` records whether the digest was actually confirmed to exist in
the registry. Recorded rather than hidden, because it changes what a later `ErrImagePull`
means — an unverified reference that fails was probably always wrong; a verified one
that fails means something changed in the registry.

Three implementations: `catalog` (descriptor lookup), `passthrough` (user-supplied
digest, optionally verified), and later `building`. The registry probe uses
`google/go-containerregistry` v0.21.7 — pure Go, no cgo, and confined to this package
so it can be dropped if the auth-token handling proves not worth the dependency.

### `port.CodeDelivery` — pure, and returns Kubernetes types

`Plan` computes; it does not call the API server. Applying the returned `Objects` is
the caller's job, in the caller's order. Pure means the whole of manifest generation
is testable with golden files and no cluster.

It returns `corev1.Container` / `corev1.Volume` because that is what it produces.
Wrapping them in a parallel vocabulary would buy nothing and lose fidelity. But
`Objects` is typed as `[]ConfigMapObject`, **not** `[]client.Object`: a code-delivery
implementation must be structurally unable to smuggle in a Secret, a Role, or
anything else the apply path is not meant to create.

Three implementations, one per `CodeSourceKind`, chosen by a factory.

### `port.ManifestBuilder` — the core

Pure and total. Same definition + descriptor + resolved images → byte-identical
output. That is what makes golden-file tests meaningful and what makes `SpecHash` a
valid drift signal; both properties are lost the moment the builder does I/O or reads
a clock.

`BuildInput` arrives fully resolved — images already looked up, parameters already
merged with defaults and type-checked — so resolution failures surface before
generation rather than halfway through it.

`BuildOnDemand` emits a full standalone `Job` built from the same input, **not** a
copy of the CronJob's template. A manual run can carry different parameter values,
which `kubectl create job --from=cronjob` cannot express.

`Manifests` carries both the typed objects and the rendered `YAML`, because golden
tests compare the bytes and the UI's "show me the manifest" panel displays them —
both must see exactly what would be sent.

## Error handling across every boundary

Sentinel errors per package (`archive.ErrNotFound`, `ErrShardDropped`,
`ErrShardSealed`; `port.ErrNotFound`, `ErrConflict`, `ErrRuntimeUnknown`,
`ErrImageUnresolvable`), matched with `errors.Is`. Implementations wrap with
`fmt.Errorf("...: %w", err)` and never return them bare, so a failure carries the
definition name, the pod UID or the shard day by the time it reaches a log line.

`ErrShardDropped` is deliberately distinct from `ErrNotFound`: "expired on
2026-06-01" and "we lost your logs" are different statements and the UI must not
conflate them.

No `interface{}` / `any` in any signature above. Every filter is a closed struct
whose fields correspond to controls on a screen — adding one is a deliberate act
that must be matched by an index.

## New dependencies, justified

| Module | Why | Pure Go |
|---|---|---|
| `klauspost/compress` v1.19.1 | zstd. The only mature Go implementation; stdlib gzip costs ~30% ratio on log text. `LogBundle.Codec` is per-row, so falling back to gzip is a one-line change and no migration. | yes |
| `google/go-containerregistry` v0.21.7 | Digest verification and the refresh proposer. The registry auth-token dance is the annoying 150 lines this replaces. Confined to `resolve/`. | yes |
| ULID | **Not** a dependency. ~40 lines of `crypto/rand` + Crockford base32 in `internal/ulid`, because k-sortable IDs are worth having and a module is not. | — |
| `sigs.k8s.io/yaml` | Catalog loading. Already in the tree transitively via client-go, so net-new cost is zero, and it decodes YAML through the same `json` tags the CRD promotion will use. | yes |
| `golang.org/x/crypto` | `internal/krow/keyscan`, added 2026-08-06. Reaching a host key means the version exchange, KEXINIT and a curve25519 exchange; the alternative was several hundred lines of protocol whose failure mode is a *wrong fingerprint* — a security feature that looks like it works. `govulncheck` reports GO-2026-5932 against the module from here on, for `x/crypto/openpgp`, which krow does not import and which has no fixed version, so it cannot be resolved by a bump. | yes |

All of them satisfy the distroless / CGO_ENABLED=0 constraint.
