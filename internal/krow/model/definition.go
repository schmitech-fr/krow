// Package model holds the krow definition model.
//
// Three rules govern every type in this file, and they are the reason the model
// can be promoted to a CRD later without a rewrite:
//
//  1. No storage, transport or Kubernetes types. Nothing here imports database/sql,
//     net/http, templ or client-go. The model is the contract; the Store, the UI
//     and the manifest emitter all depend on it, never the reverse.
//  2. No UI-only fields and no derived state in Spec. Anything the product computes
//     (next run time, drift, last status, whether a referenced Secret still exists)
//     lives in Status, which is recomputed in memory and never persisted as part of
//     the definition. This is the same split a CRD makes between `spec` and the
//     `status` subresource.
//  3. Flat and declarative. Repeated fields are lists of structs carrying a `name`
//     key so they can be declared `+listType=map +listMapKey=name` in CRD schema,
//     which is what lets server-side apply merge them per element.
//
// Promotion path, concretely: move this package to api/v1alpha1, embed
// metav1.TypeMeta and swap ObjectMeta for metav1.ObjectMeta (the field names and
// JSON tags below are already identical), add // +kubebuilder markers derived from
// the Validate methods, run controller-gen. No field renames, no restructuring.
package model

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ObjectMeta is a field-for-field subset of metav1.ObjectMeta.
//
// It exists so this package does not import apimachinery, not because we intend a
// different shape: every field name, type and JSON tag matches upstream, so the
// promotion to a CRD is a type substitution rather than a translation.
type ObjectMeta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace"`
	UID               string            `json:"uid,omitempty"`
	Generation        int64             `json:"generation,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
	CreationTimestamp time.Time         `json:"creationTimestamp,omitzero"`

	// Organisation is the id of the organisation that owns this object, or "" for unowned.
	//
	// **On the envelope and deliberately not in Spec.** Spec is what the emitter reads and what
	// SpecHash covers: putting ownership there would mean moving a definition between
	// organisations changed its hash, re-emitted its manifests and registered as drift — an
	// administrative act rewriting what reaches the cluster. Ownership decides who may *see* the
	// object, not what it does.
	//
	// "" means unowned, and unowned means governed by the global role alone rather than hidden.
	// That is the reading forced by the upgrade path: organisations arrived after definitions did,
	// so every pre-existing row is "", and making that mean "invisible" would empty the screen of
	// every install that upgrades. See Scope.
	Organisation string `json:"organisation,omitempty"`

	// ManagedBy names the custom resource that declares this object, as namespace/name, or "" for
	// one authored on the screen. Only a Project or an Inventory can be declared that way: a
	// Definition is authored on the screen only since 2026-11-17, its store writes "" whatever this
	// says, and migration 0033 cleared every row the removed Definition reconciler had marked.
	//
	// On the envelope for exactly the reason Organisation is: SpecHash covers Spec, so a fact about
	// *who declares* a definition must not change what its hash is — importing a job into GitOps
	// would otherwise re-emit its manifests and register as drift.
	//
	// It carries the CR's name rather than a boolean because the UI has to say *where* to make a
	// change it will not accept. "Managed elsewhere" without saying where is a dead end.
	//
	// It was an annotation first, and that was a bug the first real deployment found: nothing
	// persists ObjectMeta.Annotations, so the marker was written in memory, dropped by the store,
	// and the next reconcile treated its own definition as somebody else's. See
	// schema/krow/0013_managed_by.sql.
	ManagedBy string `json:"managedBy,omitempty"`

	// Tags are the short names a reader groups and filters templates by — "labels" on the screens,
	// after AWX. On the envelope and not in the spec: grouping a template changes nothing it does, so
	// it must not move the spec hash, and stays out of what the cluster is told. Definitions only today.
	Tags []string `json:"tags,omitempty"`
}

// Definition is a reusable, parameterised description of something to run.
// It is the AWX "Job Template" and the only object a user authors.
type Definition struct {
	ObjectMeta `json:"metadata"`

	Spec DefinitionSpec `json:"spec"`
}

// DefinitionSpec is everything the manifest emitter needs and nothing else.
//
// It contains no timestamps, no status, no counters and no identifiers minted by
// the product: two definitions with the same Spec must produce byte-identical
// manifests, which is what makes SpecHash a meaningful drift signal.
type DefinitionSpec struct {
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`

	// Suspend maps 1:1 to CronJobSpec.suspend. It is the only "off switch", and it
	// is enforced by kube-controller-manager, not by us: a suspended definition
	// stays suspended even if the product is down.
	Suspend bool `json:"suspend,omitempty"`

	// The two orthogonal axes. All six combinations of Code.Kind x Runtime.Kind are
	// valid; see docs/step0/02-model.md for the one coupling that is not orthogonal
	// (dependencies require a runtime that declares a package manager).
	Code    CodeSource      `json:"code"`
	Runtime RuntimeSelector `json:"runtime"`

	// Command and Args override the runtime descriptor's command template. Required
	// when Code.Kind is CodeSourceInImage, since there is no code file to point at.
	// Always exec-form argv: krow never builds a shell string, so a parameter value
	// can never become a shell token.
	Command []string `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`

	// Parameters are the AWX "survey": declared here, filled at launch time for
	// on-demand runs, frozen into the CronJob for scheduled ones.
	Parameters []ParameterSpec `json:"parameters,omitempty"` // +listMapKey=name

	// Env holds non-secret environment variables. Values are materialised into an
	// immutable ConfigMap and consumed with envFrom; they are visible to anyone who
	// can read the namespace, which is exactly why SecretRefs exists separately.
	Env []EnvVar `json:"env,omitempty"` // +listMapKey=name

	// SecretRefs point at pre-existing Kubernetes Secrets. krow stores the pointer,
	// never the value. See docs/step0/02-model.md and README.md.
	SecretRefs []SecretRef `json:"secretRefs,omitempty"` // +listMapKey=name

	Dependencies DependencySpec `json:"dependencies,omitzero"`

	// InventoryRef names the library Inventory an Ansible-shaped runtime runs against. Empty for
	// every other kind of job, and refused at authoring on a runtime that declares no inventory
	// contribution.
	//
	// A reference and not the file, since 2026-08-10. The file used to live here, which put the
	// host list in the spec and therefore in the spec hash — self-contained, and the same argument
	// that made a Project's URL get *copied* into the definition. It stopped being the right trade
	// when host key verification moved to the inventory: an inventory and its known_hosts have to
	// be scanned, corrected and re-scanned together as machines are added, and copying that into
	// every definition would mean re-saving every job to add one host. The same reasoning as a
	// Credential, which has always been referenced rather than copied for exactly this reason.
	//
	// What it costs is honest and worth writing down: editing an inventory now changes what already
	// scheduled jobs connect to, without their spec hash moving. That is deliberate — it is the
	// property that makes one fleet list serve fifty definitions — and the definition page's
	// derived status is where a manifest that no longer matches its inventory becomes visible.
	InventoryRef string `json:"inventoryRef,omitempty"`

	// Options are values for the option contributions the selected runtime declares — Ansible's
	// --limit, --tags, --check. Frozen here, and therefore in the spec hash and in the emitted
	// CronJob; an option the runtime marks promptOnLaunch may be overridden for a single on-demand
	// run without touching either.
	Options []OptionValue `json:"options,omitempty"` // +listMapKey=name

	// Credentials bind library credentials to the credential contributions the runtime declares:
	// the SSH identity a play logs in with, the ansible-vault password. One binding per
	// contribution.
	//
	// Distinct from SecretRefs, and the distinction is the point. A SecretRef is "put this key
	// somewhere I choose"; a binding is "this is the machine credential", and where it lands is the
	// runtime's business. See CredentialBinding.
	Credentials []CredentialBinding `json:"credentials,omitempty"` // +listMapKey=contribution

	// Schedule is nil for a definition that only ever runs on demand. When set, the
	// emitter produces one CronJob, applied once.
	Schedule *ScheduleSpec `json:"schedule,omitempty"`

	// Trigger is which forge deliveries may launch this definition, and whether one of them chooses
	// the commit. The zero value is what every definition did before it existed: accept any delivery,
	// run the frozen revision. Nothing is emitted from it — a trigger is not a Kubernetes concept,
	// and the object it produces is an ordinary on-demand Job.
	Trigger TriggerSpec `json:"trigger,omitzero"`

	Execution ExecutionPolicy      `json:"execution,omitzero"`
	Resources ResourceRequirements `json:"resources"`

	// ServiceAccountName is the identity the *job* runs as. It is never the
	// product's ServiceAccount; Validate rejects that value explicitly.
	ServiceAccountName string `json:"serviceAccountName"`

	Network NetworkPolicySpec `json:"network,omitzero"`

	// Placement is where the pod may run: node selector, tolerations, required node affinity.
	// omitzero, and that is load-bearing: a template that sets none must hash exactly as it did before
	// the field existed, or every CronJob would be re-applied on the upgrade that adds it.
	Placement PlacementSpec `json:"placement,omitzero"`

	// Notify is the per-definition notification policy: when to tell somebody, and which
	// configured target to tell. It holds no URL — see internal/krow/model/notify.go for why a
	// webhook URL is instance configuration rather than a field on a definition.
	Notify NotifySpec `json:"notify,omitzero"`
}

// CodeSourceKind is the "where does the code come from" axis.
type CodeSourceKind string

const (
	// CodeSourceSnippet stores the code in the definition; the emitter materialises
	// it as an immutable ConfigMap named by content hash.
	CodeSourceSnippet CodeSourceKind = "snippet"
	// CodeSourceGit clones a pinned revision in an init container.
	CodeSourceGit CodeSourceKind = "git"
	// CodeSourceInImage runs code already baked into the image; Command is required.
	CodeSourceInImage CodeSourceKind = "in-image"
)

// CodeSource is a tagged union. Exactly one of Snippet/Git is set, matching Kind.
// A tagged union rather than an interface: CRD schemas cannot express Go
// interfaces, and this shape maps directly to a oneOf with a discriminator.
type CodeSource struct {
	Kind    CodeSourceKind `json:"kind"`
	Snippet *SnippetSource `json:"snippet,omitempty"`
	Git     *GitSource     `json:"git,omitempty"`
}

// SnippetSource is code pasted into the UI.
type SnippetSource struct {
	// Filename is the name the code gets inside the mount, e.g. "main.py". It
	// doubles as the ConfigMap key.
	Filename string `json:"filename"`
	// Content is bounded by the etcd object limit; see MaxSnippetBytes.
	Content string `json:"content"`
}

// MaxSnippetBytes is the hard ceiling on a snippet, checked at save time.
//
// etcd refuses objects over ~1.5 MiB and the apiserver enforces 1 MiB on
// ConfigMap data. We reserve ~124 KiB for the rest of the object (metadata,
// managed fields, the key name) and refuse anything larger with a precise error
// naming the actual size, rather than letting the apply fail hours later.
const MaxSnippetBytes = 900 * 1024

// GitRefKind says how to read GitSource.Revision.
//
// Two modes, and the difference is what the archive can promise afterwards.
//
// **commit** is the original and remains the default. The revision is a full SHA, the emitted
// manifest is reproducible, and the spec hash means what it says: the same hash runs the same
// code, today and in a year.
//
// **branch** follows a moving ref. `git fetch origin <branch>` in the clone container resolves
// it afresh on every occurrence — including a scheduled one, where krow is not running and
// could not resolve anything even if it wanted to. That is the point: the behaviour belongs to
// Kubernetes and the clone container, not to this product being alive.
//
// What it costs is stated rather than hidden: for a branch source the *manifest* is still
// byte-identical for a given definition (it pins the branch name, not the commit), but the
// *run* is not reproducible from the spec hash alone. What replaces that guarantee is the
// clone container reporting the commit it actually checked out, which the archive records —
// so the question "which code did this run" is still answerable, from ground truth rather
// than from krow's intention. See emit.MarkerRevision.
type GitRefKind string

const (
	// GitRefCommit pins exactly. The zero value, so a definition written before this field
	// existed keeps the behaviour it was saved with.
	GitRefCommit GitRefKind = "commit"
	// GitRefBranch follows the branch named in Revision.
	GitRefBranch GitRefKind = "branch"
)

// FollowsBranch reports whether the revision is a moving ref. The zero value is commit, so
// this is the only place the empty string has to be thought about.
func (k GitRefKind) FollowsBranch() bool { return k == GitRefBranch }

// Valid accepts the empty string, which means commit.
func (k GitRefKind) Valid() bool {
	return k == "" || k == GitRefCommit || k == GitRefBranch
}

// GitSource clones either a pinned revision or the head of a branch, per RefKind.
//
// Pinning was once the only option, and the reason still holds for everything that keeps it:
// a floating ref makes a spec hash mean less than it appears to, because the same hash would
// run different code. Following a branch is now allowed because it is what a person often
// actually wants, but it is opt-in per source and it is disclosed on screen — never the
// default, and never silent.
type GitSource struct {
	// ProjectRef names the library Project this clones, and is where URL comes from.
	//
	// Still a copy and not an indirection the emitter resolves: ui.LibraryResolver reads the project
	// and writes URL, and RefKind and Revision unless Pinned, into this spec, so the emitter needs no
	// library and the spec hash names the revision that actually runs. What changed is who re-copies.
	// A template follows its repository, as in AWX: saving the repository (or syncing its Project CR)
	// re-resolves every template that follows it and re-applies their CronJobs — see package follow.
	//
	// The authoring form has no URL field at all, so on that path this is the only way a URL
	// can arrive.
	ProjectRef string `json:"projectRef,omitempty"`

	URL string `json:"url"`
	// Pinned freezes this template at its own commit: Revision is the SHA typed on the form, and the
	// repository's revision no longer reaches it. False — the default, and what every template with a
	// ProjectRef was migrated to by 0035 — means RefKind and Revision are the repository's, copied
	// each time it changes. Meaningless without a ProjectRef.
	//
	// omitempty keeps the hash of a following template what it was before the field existed.
	Pinned bool `json:"pinned,omitempty"`
	// RefKind says how to read Revision below. Zero value is GitRefCommit.
	RefKind GitRefKind `json:"refKind,omitempty"`
	// Revision is a full 40-hex commit SHA or an annotated tag when RefKind is commit —
	// Validate rejects branch names and short SHAs there. When RefKind is branch it is a
	// branch name, and what runs is whatever that branch points at when the clone container
	// starts.
	Revision string `json:"revision"`
	// Path is the subdirectory inside the repository to use as the working dir.
	Path string `json:"path,omitempty"`
	// Entrypoint is the file to run, relative to Path.
	Entrypoint string `json:"entrypoint,omitempty"`

	// CredentialRef names the library Credential the clone authenticates with. Empty
	// for a public repository.
	//
	// This is the operative field for the rule stated in README.md: krow will not mount
	// a Secret that was not registered in the library. CredentialsSecret below is
	// *derived* from this one at save time and is what reaches the manifest; keeping
	// both means a definition records which credential was chosen as well as which
	// Secret that resolved to, so forgetting a credential can name the definitions it
	// affects instead of guessing from a Secret name two objects share.
	CredentialRef string `json:"credentialRef,omitempty"`
	// CredentialsSecret names the Secret holding an SSH key or token. Reference only:
	// the init container mounts it, krow never reads it. Copied from the credential
	// named above, never typed.
	CredentialsSecret string `json:"credentialsSecret,omitempty"`
	// KnownHosts is the forge's host key, copied from the repository at save time like URL above.
	//
	// Copied and not referenced, unlike an inventory, and the difference is deliberate. A clone URL
	// is copied so the spec stays self-contained and its hash meaningful — changing a repository
	// must not silently change what an existing job clones — and the host key that verifies that
	// URL has to travel with it or the two could disagree: a repository re-pointed at a new forge
	// would leave every existing job verifying the new host's key against the old host's name.
	//
	// Not a secret: a host key is public by construction. It reaches the clone container as a
	// mounted ConfigMap, which is what lets a screen show it and lets ui.checkCloneHostKey say it
	// is keyed on the wrong host — neither of which was possible while it lived in a Secret. See
	// model.ProjectSpec.KnownHosts.
	KnownHosts string `json:"knownHosts,omitempty"`
	// Depth 0 means a full clone; 1 is the default for a pinned revision.
	Depth int32 `json:"depth,omitempty"`
}

// RuntimeSelectorKind is the "what executes it" axis.
type RuntimeSelectorKind string

const (
	// RuntimeCatalog picks an entry from the declarative runtime catalog.
	RuntimeCatalog RuntimeSelectorKind = "catalog"
	// RuntimeCustomImage uses an operator-supplied image, pinned by digest.
	RuntimeCustomImage RuntimeSelectorKind = "custom-image"
)

// RuntimeSelector chooses the image. Resolution to a digest goes through
// ImageResolver; nothing else in the codebase turns a selector into an image.
type RuntimeSelector struct {
	Kind RuntimeSelectorKind `json:"kind"`
	// Ref is the catalog entry name, e.g. "python-3.12". Set when Kind is catalog.
	Ref string `json:"ref,omitempty"`
	// Image is a digest-pinned reference, e.g. "registry/repo@sha256:...".
	// Set when Kind is custom-image. Tags are rejected.
	Image string `json:"image,omitempty"`
}

// ParameterType is the closed set of parameter types. Closed because it becomes a
// CRD enum and because every type needs a UI widget and a string encoding.
type ParameterType string

const (
	ParameterTypeString ParameterType = "string"
	ParameterTypeInt    ParameterType = "int"
	ParameterTypeBool   ParameterType = "bool"
	ParameterTypeChoice ParameterType = "choice"
)

// ParameterSpec declares one input. Values are stored and carried as strings, because the launch
// form, the CronJob's frozen values and a process environment have no other type; ParameterJSON is
// where a declared type is given back, for a runtime that can receive it.
type ParameterSpec struct {
	Name        string        `json:"name"`
	Type        ParameterType `json:"type"`
	Description string        `json:"description,omitempty"`
	Required    bool          `json:"required,omitempty"`
	Default     string        `json:"default,omitempty"`
	// Options is the choice list; only meaningful for ParameterTypeChoice.
	Options []string `json:"options,omitempty"`
	// Hidden is a fixed value, never asked at launch: its Default reaches every run, as an Ansible
	// extra-var for an Ansible runtime. The form calls these "Ansible variables".
	Hidden bool `json:"hidden,omitempty"`
}

// EnvVar is a literal, non-secret environment variable.
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// SecretTargetKind says how the secret material reaches the process.
type SecretTargetKind string

const (
	// SecretTargetEnv projects one key as an environment variable via secretKeyRef.
	SecretTargetEnv SecretTargetKind = "env"
	// SecretTargetFile projects one key as a file via a secret volume.
	SecretTargetFile SecretTargetKind = "file"
)

// SecretRef is a pointer to material krow never sees.
//
// The type carries no field capable of holding a secret value, which is how the
// "krow never stores a secret" claim in the README is made checkable rather than
// merely asserted: there is no place to put one.
type SecretRef struct {
	// Name is the local alias used in the UI and for list-map merging.
	Name string `json:"name"`
	// CredentialRef records which library Credential this came from. Provenance
	// only, for the same reason as GitSource.ProjectRef: SecretName and Key below
	// are the operative fields, copied at save time.
	CredentialRef string `json:"credentialRef,omitempty"`
	// SecretName is the Kubernetes Secret in the definition's namespace.
	SecretName string `json:"secretName"`
	// Key is the key inside that Secret.
	Key string `json:"key"`

	Target SecretTargetKind `json:"target"`
	// EnvName is the variable name when Target is env.
	EnvName string `json:"envName,omitempty"`
	// MountPath is the absolute file path when Target is file.
	MountPath string `json:"mountPath,omitempty"`
}

// DependencyManager identifies the package manager an init container will invoke.
// It must match a manager declared by the selected runtime descriptor.
type DependencyManager string

const (
	DependencyManagerNone DependencyManager = ""
	DependencyManagerPip  DependencyManager = "pip"
	DependencyManagerNpm  DependencyManager = "npm"
	DependencyManagerGo   DependencyManager = "go"
	DependencyManagerGem  DependencyManager = "gem"
	// DependencyManagerGalaxy is ansible-galaxy installing collections and roles.
	//
	// It is the same shape as the others — a list of requirements passed verbatim as argv to an
	// init container — which is why it belongs in this enum rather than in a mechanism of its
	// own. Adding it cost a table rebuild, because this set is mirrored as a SQL CHECK: see
	// schema/krow/0003_galaxy_manager.sql for why that is worth doing rather than loosening the
	// constraint.
	DependencyManagerGalaxy DependencyManager = "galaxy"
)

// DependencySpec is explicit and never inferred. krow does not read requirements.txt,
// does not resolve transitive versions and does not guess: the user lists what they
// want, the package manager does the rest inside the init container.
type DependencySpec struct {
	Manager DependencyManager `json:"manager,omitempty"`
	// Requirements are passed verbatim as argv to the install command, one per
	// element, e.g. "requests==2.32.3". Never joined into a string.
	Requirements []string `json:"requirements,omitempty"`
	// CacheClaim names a PersistentVolumeClaim mounted as the package manager's
	// cache. Empty means no cache. See docs/step0/06-failure-modes.md for the
	// ReadWriteMany constraint this carries.
	CacheClaim string `json:"cacheClaim,omitempty"`
}

// ScheduleSpec is the CronJob-facing half of the spec. Every field here is copied
// into the emitted CronJob and enforced by kube-controller-manager; krow computes
// nothing from it except the "next run" preview shown in the UI.
type ScheduleSpec struct {
	// Cron uses the five-field syntax the Kubernetes CronJob controller accepts.
	// Note this is a subset of what robfig/cron parses: no seconds field.
	Cron string `json:"cron"`
	// TimeZone maps to CronJobSpec.timeZone (GA since Kubernetes 1.27). Empty means
	// the controller-manager's zone, which is usually UTC.
	TimeZone string `json:"timeZone,omitempty"`

	ConcurrencyPolicy ConcurrencyPolicy `json:"concurrencyPolicy,omitempty"`
	// StartingDeadlineSeconds bounds how late a missed run may still start.
	StartingDeadlineSeconds *int64 `json:"startingDeadlineSeconds,omitempty"`

	SuccessfulJobsHistoryLimit *int32 `json:"successfulJobsHistoryLimit,omitempty"`
	FailedJobsHistoryLimit     *int32 `json:"failedJobsHistoryLimit,omitempty"`
}

// ConcurrencyPolicy mirrors batchv1.ConcurrencyPolicy exactly.
type ConcurrencyPolicy string

const (
	AllowConcurrent   ConcurrencyPolicy = "Allow"
	ForbidConcurrent  ConcurrencyPolicy = "Forbid"
	ReplaceConcurrent ConcurrencyPolicy = "Replace"
)

// ExecutionPolicy is the Job-facing half: retries, deadlines, cleanup. All of it is
// Kubernetes behaviour. krow has no retry loop, no timeout timer and no reaper,
// because all three would have to survive the product being down.
type ExecutionPolicy struct {
	// BackoffLimit defaults to 0. Each retry is a fresh pod, which is what lets the
	// archive record one row per attempt.
	BackoffLimit *int32 `json:"backoffLimit,omitempty"`
	// ActiveDeadlineSeconds is the wall-clock kill switch, enforced by the Job
	// controller.
	ActiveDeadlineSeconds *int64 `json:"activeDeadlineSeconds,omitempty"`
	// TTLSecondsAfterFinished hands cleanup to the TTL controller. Validate enforces
	// a floor (MinTTLSecondsAfterFinished) so the archive watcher has time to run.
	TTLSecondsAfterFinished *int32 `json:"ttlSecondsAfterFinished,omitempty"`
}

// MinTTLSecondsAfterFinished is the floor krow enforces on TTLSecondsAfterFinished.
//
// The TTL controller deletes a finished Job and its pods; our informer needs to see
// the termination and stream the logs before that happens. 120s is not a guarantee
// (see the residual failure mode in docs/step0/06-failure-modes.md), it is the
// point below which the race stops being rare.
const MinTTLSecondsAfterFinished = 120

// ResourceRequirements is a string-typed subset of corev1.ResourceRequirements.
// Strings because that is what a quantity is on the wire and in the UI form; they
// are parsed with resource.MustParse at emit time, and Validate parses them first.
// All four are mandatory: a job without limits is a job that can take down a node.
type ResourceRequirements struct {
	CPURequest    string `json:"cpuRequest"`
	CPULimit      string `json:"cpuLimit"`
	MemoryRequest string `json:"memoryRequest"`
	MemoryLimit   string `json:"memoryLimit"`
}

// EgressMode is the default posture of the emitted NetworkPolicy.
//
// **DNS is allowed in every mode.** That is a product decision, not an oversight: a pod that cannot
// resolve a name fails with errors that point everywhere except at the policy — a dependency install
// reports "Temporary failure in name resolution" and reads as a PyPI outage — and port 53 to the
// cluster resolver discloses nothing a pod could not already infer. The floor is DNS; everything
// above it is opt-in.
//
// **Declared packages open TCP 443 to public addresses regardless of the mode.** The declaration is
// the opt-in: an install is a network call to a public index, so a definition that declares one has
// already asked for the route, and a mode that denies it describes a pod that cannot start. The
// widening is pod-wide and lasts the pod's lifetime, because a NetworkPolicy selects pods and
// cannot give an init container a different network than the container beside it — a job that must
// run sealed bakes its dependencies into a custom image and declares none. See emit.networkPolicy.
type EgressMode string

const (
	// EgressDenyAll is legacy and reads as EgressDNSOnly. It used to mean "nothing at all, not even
	// DNS", which sounded strict and diagnosed as anything but the policy. The value is still
	// accepted because stored specs carry it; Defaults rewrites it on the next save.
	EgressDenyAll EgressMode = "deny-all"
	// EgressDNSOnly allows UDP/TCP 53 to the cluster DNS service only. The default: names resolve,
	// nothing else moves.
	EgressDNSOnly EgressMode = "dns-only"
	// EgressHTTPS allows DNS plus TCP 443 to public addresses — package indexes and most APIs —
	// while still excluding the pod network, the node network and the cloud metadata endpoint.
	// It exists because "install a dependency" is the most common reason a job needs the internet,
	// and the previous answer to it was allow-everything.
	EgressHTTPS EgressMode = "https"
	// EgressAllow permits everything public. Requires an explicit opt-in in the UI.
	EgressAllow EgressMode = "allow-all"
)

// NetworkPolicySpec is deliberately CIDR-based and not hostname-based: vanilla
// NetworkPolicy cannot express FQDN egress, and pretending otherwise would produce
// a policy that silently does not do what the form says.
type NetworkPolicySpec struct {
	EgressMode EgressMode  `json:"egressMode,omitempty"`
	AllowCIDRs []string    `json:"allowCIDRs,omitempty"`
	AllowPorts []PortRange `json:"allowPorts,omitempty"`
}

// PortRange is a single port or an inclusive range, matching NetworkPolicyPort.
type PortRange struct {
	Protocol string `json:"protocol"`
	Port     int32  `json:"port"`
	EndPort  *int32 `json:"endPort,omitempty"`
}

// DefinitionStatus is derived state. It is recomputed from the informer caches and
// the archive on every read and is never written into the definition row.
//
// When the model is promoted to a CRD this becomes the status subresource verbatim.
// Nothing here is on the critical path of an execution: if every field were lost,
// scheduled jobs would keep running unchanged.
type DefinitionStatus struct {
	ObservedGeneration int64 `json:"observedGeneration"`

	// Applied reports whether the emitted CronJob/Job objects are present.
	Applied bool `json:"applied"`
	// SpecHash is the hash of the current spec; DriftedSpecHash is what the live
	// object carries. They differ when something outside krow changed the object.
	SpecHash        string `json:"specHash"`
	DriftedSpecHash string `json:"driftedSpecHash,omitempty"`
	// ContestedBy is the field manager that last overwrote our fields, read from
	// managedFields. Populated when a GitOps controller is fighting us.
	ContestedBy string `json:"contestedBy,omitempty"`

	// MissingSecrets lists SecretRef names whose Secret no longer exists.
	MissingSecrets []string `json:"missingSecrets,omitempty"`

	// NextRun is computed with robfig/cron for display only. Nothing triggers on it.
	NextRun *time.Time `json:"nextRun,omitempty"`

	LastExecutionID string     `json:"lastExecutionID,omitempty"`
	LastPhase       string     `json:"lastPhase,omitempty"`
	LastFinishedAt  *time.Time `json:"lastFinishedAt,omitempty"`
}

// MaxTags bounds the labels on one template: a grouping, not a second description.
const MaxTags = 10

// NormaliseTags turns what a person typed — commas or spaces between them, any case — into the stored
// set: lower case, deduplicated, sorted. It reports the first entry that is not a label: a DNS-label
// shape, at most 32 characters, so a label is something a URL and a filter can carry as it is.
func NormaliseTags(raw string) ([]string, string) {
	seen := map[string]bool{}
	var out []string
	for _, t := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\t' || r == '\r' }) {
		t = strings.ToLower(t)
		if !tagPattern.MatchString(t) {
			return nil, t
		}
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return out, ""
}

var tagPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$`)

// ParameterJSON renders one parameter as a JSON object, `{"name": value}`, typed by its declared type.
//
// The bug this exists for came from a migration: an AWX survey passes its answers as typed extra vars,
// and krow passed `--extra-vars=prune_all_images=false` — a string, and a non-empty string is true in
// Jinja, so `{{ not prune_all_images }}` was false and every default run pruned every image. A bool or
// an int is now encoded as itself; a choice and a string stay strings. A value that does not parse as
// its type — which validation refuses at save and at launch, so only a row older than that check can
// carry one — falls back to a string rather than failing the emit: the job then behaves as it did
// before, which is the least surprising wrong answer.
func ParameterJSON(t ParameterType, name, value string) string {
	var v any = value
	switch t {
	case ParameterTypeBool:
		if b, err := strconv.ParseBool(strings.TrimSpace(value)); err == nil {
			v = b
		}
	case ParameterTypeInt:
		if n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
			v = n
		}
	}
	out, err := json.Marshal(map[string]any{name: v})
	if err != nil {
		// A string and a bool or an int64 always marshal; this is unreachable.
		return "{}"
	}
	return string(out)
}
