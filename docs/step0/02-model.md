# 2 — The Go model, and why it promotes to a CRD without a rewrite

Files: `internal/krow/model/definition.go`, `internal/krow/model/runtime.go`.
`go build ./... && go vet ./...` clean.

## Shape

```
Definition
├── ObjectMeta            name, namespace, uid, generation, labels, annotations
└── Spec DefinitionSpec
    ├── Code    CodeSource       ── axis 1: snippet | git | in-image
    ├── Runtime RuntimeSelector  ── axis 2: catalog | custom-image
    ├── Command []string, Args []string
    ├── Parameters   []ParameterSpec    the AWX survey
    ├── Env          []EnvVar           non-secret
    ├── SecretRefs   []SecretRef        pointers only
    ├── Dependencies DependencySpec     explicit, never inferred
    ├── Schedule     *ScheduleSpec      nil = on-demand only
    ├── Execution    ExecutionPolicy    backoffLimit, deadlines, ttl
    ├── Resources    ResourceRequirements
    ├── ServiceAccountName
    └── Network      NetworkPolicySpec

DefinitionStatus            ── derived, in memory, never persisted
```

## The CRD-promotion argument

Not "it looks declarative". Five concrete properties, each of which would be a
rewrite if absent:

**1. Nothing in `Spec` is derived, and nothing is computed by the product.**
No timestamps, no counters, no last-status, no next-run, no applied/drifted flag, no
product-minted identifiers. Two definitions with identical `Spec` produce
byte-identical manifests — which is simultaneously what makes `SpecHash` a valid
drift signal and what makes `Spec` legal as a CRD spec. Everything the product
computes lives in `DefinitionStatus`, which is exactly the split a CRD makes between
`spec` and the `status` subresource. Today it is recomputed on every read from the
informer caches and the archive; promotion turns it into a status subresource written
by a controller. No field moves.

**2. `ObjectMeta` is a field-for-field subset of `metav1.ObjectMeta`.**
Same field names, same types, same JSON tags. Promotion is a type substitution
(`model.ObjectMeta` → `metav1.ObjectMeta`, plus embedding `metav1.TypeMeta`), not a
translation layer. The reason the model does not simply import apimachinery today is
rule 1 of the package: the model must not depend on how it is stored or transported,
and dragging in the k8s scheme would make it depend on both.

**3. Unions are tagged structs, not Go interfaces.**
`CodeSource{Kind, Snippet *…, Git *…}` maps directly onto a `oneOf` with a
discriminator. A Go interface would be unrepresentable in an OpenAPI v3 schema and
would force a custom `UnmarshalJSON`, which is the usual reason "we'll make it a CRD
later" turns into a rewrite.

**4. Repeated fields carry a `name` key.**
`Parameters`, `Env`, `SecretRefs` are lists of structs with `Name`, marked
`// +listMapKey=name` in the source. That is what lets server-side apply merge them
element by element instead of replacing the list — the difference between a CRD two
controllers can share and one they fight over.

**5. Every enum is a closed string type with a `CHECK` behind it.**
`CodeSourceKind`, `RuntimeSelectorKind`, `ParameterType`, `ConcurrencyPolicy`,
`SecretTargetKind`, `DependencyManager`, `EgressMode` — each is a named string type
with an exhaustive const block, mirrored by a `CHECK` in SQL. Those become
`+kubebuilder:validation:Enum` markers mechanically. The validation rules that are
not expressible as enums (a git revision must not be a branch, `custom-image` must be
digest-pinned, `in-image` requires `Command`) become CEL `+kubebuilder:validation:XValidation`
rules, which is why they are written as pure predicates over the spec and never
reach outside it.

The step that is *not* free: SQLite gives optimistic concurrency via
`expectedGeneration`, the API server gives it via `resourceVersion`. `Store` already
takes a generation argument, so the change is confined to one adapter.

## The two axes, and the coupling between them

All six combinations are valid and reachable from one form — not three wizards:

| | `catalog` | `custom-image` |
|---|---|---|
| **snippet** | The common case. Code → immutable ConfigMap, mounted read-only. | Same delivery, operator-supplied image. |
| **git** | Init container clones a pinned revision. | Same, operator-supplied image. |
| **in-image** | Catalog image supplies the runtime and its security defaults; `command` selects what to run. | Fully opaque. The air-gap escape hatch. |

The coupling that is **not** orthogonal, and must be enforced by the form rather than
discovered at save time: `Dependencies` requires a runtime descriptor declaring a
package manager, an install command and a deps image. `custom-image` declares none,
so `custom-image + dependencies` is rejected with a message naming the two ways out
(bake them in, or pick a catalog runtime). Likewise `in-image` has no code file to
point at, so `Command` becomes mandatory for that kind.

## The runtime descriptor: data, not code

`RuntimeDescriptor` is what makes the catalog declarative in the sense that matters —
**adding Ruby 3.4 is a new YAML file and a restart, never a code change.** The test:
if the emitter ever needs to know *which* runtime it is rendering, a field is missing
from the descriptor. There is no `switch runtime.Name` anywhere and there must never
be one.

The fields that exist specifically to avoid such a switch:

- **`dependencies.image` separate from `spec.image`** — a distroless runtime ships no
  package manager, so the install step needs the `-dev` variant. Hard-coding
  "python images have pip" would break on Chainguard and on `gcr.io/distroless/python3`.
- **`security.writableDirs`** — `readOnlyRootFilesystem` is fixed on by the emitter,
  so anything the runtime needs to write gets an `emptyDir`. pip needs a real
  `TMPDIR`; Go needs `GOCACHE`; Node needs `/tmp`. That is per-runtime knowledge and
  it lives in the runtime file.
- **`parameters.style`** — `env` for Python, `args` for a CLI-shaped runtime, `file`
  for Ansible-style extra-vars. Three shapes, one emitter.
- **`logs`** — a *hint* for the viewer. A wrong regex makes the UI less pretty, never
  the archive wrong: the blob is always kept verbatim.

Templating uses `text/template` with **`TemplateVars`, a closed struct rather than a
map**. A typo in a catalog file then fails at load time with a field name, and catalog
data can never reach for something the emitter did not intend to expose. Rendered
output always lands in a single argv element — krow never builds a shell string, so a
parameter value can never become a shell token.

The catalog is loaded from a directory (a mounted ConfigMap in cluster,
`--catalog-dir` locally), cached in memory, reloaded on mtime change via a polling
ticker. No fsnotify dependency for a directory checked once a minute.

**krow does not build or host images.** Each descriptor points at upstream by digest;
the project owns the metadata only. There is no code path that writes a catalog file:
a new digest means a human edits the YAML. (A digest-refresh mechanism proposing rows
into `runtime_digest_proposal` was designed here and never built; the table was dropped
in migration 0028.)

## Language detection is suggestive, and says why

> **Not built.** The `Catalog.Suggest` port described below never had an implementation or
> a caller, and was removed with migration 0028. The section is kept as the design record.

`Catalog.Suggest` takes `DetectionEvidence` (filenames present, first line, snippet
extension) and returns ranked `Suggestion`s carrying **`Reasons []string`** — the
human-readable evidence, shown verbatim next to the pre-filled field:
*".python-version found at the repository root"*. The UI pre-fills; it never selects.
An empty evidence struct yields no suggestion rather than a default, because a wrong
default that looks confident is worse than an empty field.

## Where the secrets guarantee lives in the type system

`SecretRef` carries `CredentialRef`, `SecretName`, `Key`, `Target`, `EnvName`, `MountPath`.
**There is no field capable of holding a secret value.** That is what makes the README claim
checkable rather than asserted: there is nowhere to put one. The same applies at the next
level down — `corev1.Secret` appears nowhere in the codebase outside
`internal/krow/secretwrite`, because everything else reaches Secrets through a metadata-only
client whose type has no `Data` field.

The two exceptions, both named honestly: gray areas 1 and 2 in [README.md](README.md).

## Where the *second* secrets rule lives

The model expresses "a job may only reference a credential registered in the library" as a
pair of fields rather than a check, and the pairing is the mechanism:

- `SecretRef.CredentialRef` and `GitSource.CredentialRef` name a library `Credential`. They
  are what a form submits.
- `SecretRef.SecretName` and `GitSource.CredentialsSecret` name the Kubernetes object. They
  are what the emitter reads, and they are written **only** by `ui.LibraryResolver`, from the
  credential named above.

So the operative field is not submittable and the submittable field is not operative. A
request that names a Secret directly is not rejected by a rule that could be forgotten — it
has nowhere to put the value. `model.Validate` then refuses a reference whose credential did
not resolve, so the store cannot receive one even from a caller that skipped resolution.

Keeping *both* fields is what lets the library answer "which definitions use this
credential" before it lets anyone forget one. Matching on Secret names could not: two
credentials may legitimately point at the same Secret.

`GitSource.ProjectRef` names a library `Project`, and `GitSource.URL` is derived from it by
`ui.LibraryResolver` — the same shape as the credential pair above, arrived at for the same
reason. It was provenance only until 2026-08-03, when the form's free-text clone URL was
removed: a URL beside a picker that had just filled it in was a way to make a job clone
something the library does not describe, so `gitURL` stopped being a field the decoder reads
at all. `GitSource.Revision` is derived the same way, one step further out, because a library
repository declares a *branch* and a spec must hold a commit — the authoring layer asks a
forge, which is I/O and therefore neither `model`'s business nor the emitter's.

Still a **copy** and not an indirection the emitter resolves. That is what keeps the spec
self-contained, keeps its hash meaningful, and means editing a repository cannot silently
change what an existing job clones; re-saving the definition is what picks such a change up.

A `Definition` CR may still carry a bare `url` with no `projectRef`, and the reason under
that exemption changed on 2026-09-07. It used to be the only GitOps path there was:
`Project` was not a custom resource, so refusing a bare URL would have left a declared
definition with no way to name a repository at all. `Project` is one now —
`deploy/helm/krow/crds/krow.dev_projects.yaml`, same mechanism as `Runtime` and
`Inventory` — so `projectRef` is what a definition declared in git should use, and the
exemption is kept for the definitions already applied against the older schema rather than
for want of an alternative. It is expressed by `ValidateSpec` not calling
`ui.checkGitProject`, never by that function reading the URL and guessing which door a spec
came through.


---

## Added 2026-08-01: contributions, options and credential bindings

Three additions to `DefinitionSpec`, and one to `RuntimeSpec`. They are described here rather than
woven in above, because the reason they exist is a decision worth reading as a decision.

### `RuntimeSpec.Contributions` — the conditional half of a command line

`inventoryArgs` was added for one runtime and it was the right escape hatch: the catalog's rule says
that if the emitter has to know which runtime it is rendering, a field is missing from the descriptor
schema. Then four more wanted adding at once — where an SSH key mounts, which variable carries the
remote user, `--vault-password-file`, `--limit`/`--tags`/`--check` — and four more Ansible-shaped
fields would have made the descriptor schema an Ansible schema the other runtimes tolerate.

A `Contribution` is a name, a condition, and the argv and environment it adds when that condition
holds. The conditions are closed: `always`, `inventory`, `credential`, `option`. `inventoryArgs` is
now shorthand that `RuntimeDescriptor.Normalise` desugars into a contribution, so there is one
mechanism and not two — the catalog loader is the only caller, which is what keeps a descriptor from
reaching the emitter unnormalised.

A credential contribution wires its keys one at a time (`ContributionKey`), because presence is per
key: a machine credential always carries a private key and a username, and may or may not carry a
become password. A key marked `required` refuses the binding by name when it is absent — which is
what turns "the play failed against every host with Host key verification failed" into a form error
naming `ssh-keyscan`.

That covered "there is no known_hosts" and, as of 2026-08-06, is the easier half. The same report came
back with a known_hosts *present and keyed on the wrong string*: an entry is looked up by the address
ssh connects to, so `ssh-keyscan edge-01` records the inventory alias while ssh looks up whatever
`ansible_host=` says. Every fingerprint correct, every host failing. The model's part of the answer is
`CredentialSpec.HostPatterns` — the host patterns the file vouches for, derived when the value is
written and never re-read, which is admissible precisely because a host key is public: every client
receives one on connect. `model.HostsWithoutHostKey` matches them against `model.InventoryHosts` and
returns a second value saying whether it is *certain*, because the caller refuses saves with it and
"nothing covers this host" must never be confused with "krow has no record" — the latter is true of
every credential registered before the patterns were.

### `DefinitionSpec.Options` — AWX's prompt-on-launch

Values for the option contributions the runtime declares. Frozen here, therefore in the spec hash,
therefore in the emitted CronJob — because a scheduled occurrence has nobody to prompt. An option the
descriptor marks `promptOnLaunch` may be overridden for one on-demand run, and that value reaches the
pod as an annotation and **never** the spec hash: same rule as the inventory's resolved addresses,
and for the same reason — a one-off run must not read as an edit.

The filter is applied twice on purpose. `ui.LaunchView` offers only promptable options, and
`model.EffectiveOptions` ignores an override for anything else even when the view is bypassed. The
interesting option to tamper with is the one that decides which hosts a play touches.

### `DefinitionSpec.Credentials` — a binding, not a mount

`CredentialBinding` names a runtime contribution and a library credential, and nothing else. There is
no path, because where the material lands is the runtime's business — which is the whole point:
before this, using a machine credential meant adding a file-mode `SecretRef`, inventing a
`MountPath`, and setting two environment variables by hand.

`SecretName` and `Keys` are derived at save time by `ui.LibraryResolver`, exactly as
`SecretRef.SecretName` is. `Keys` is copied into the spec rather than read from the library at emit
time for two reasons: the emitter is pure and cannot see the library, and a key added to a credential
must not silently change what an existing job mounts.

### `LogParsingHint.HostResults` — the rule, one layer further out

The archiving watcher does not know that Ansible exists either. A runtime declares how its output
summarises per host (`startPattern`, `linePattern` with named groups), and `model.RecapParser` reads
it while the log streams to the day shard. `DependencySupport.ResolvedPattern` is the same shape on
the installer's output, and is what makes "which code ran on 12 March" answerable — a pinned
collection still pulls in its own requirements at whatever version they allowed, and that set appears
in no definition anywhere.
