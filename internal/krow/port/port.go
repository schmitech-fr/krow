// Package port declares the krow-side boundary interfaces.
//
// Everything here is an interface plus the value types crossing it. There is no
// logic in this package, and no implementation imports another implementation: the
// UI depends on Store, the emitter depends on ImageResolver and CodeDelivery, and
// none of them know which concrete type they got.
//
// Interfaces are kept narrow on purpose. A single fat Store would force KubeCron —
// which can only read — to implement writes it must never perform.
package port

import (
	"context"
	"errors"
	"io"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

// Errors crossing the krow boundary.
var (
	ErrNotFound = errors.New("krow: not found")
	// ErrConflict is an optimistic-concurrency failure: the definition changed under
	// the caller. Surfaced to the UI as "reload and retry", never resolved silently.
	ErrConflict = errors.New("krow: conflict")
	// ErrAlreadyExists: the apiserver refused a create because the name is taken. Typed so a caller
	// outside the apply package can tell it apart without importing apimachinery or matching on the
	// message (audit MAINT-9): the webhook's redelivery check depends on it.
	ErrAlreadyExists = errors.New("krow: already exists")
	// ErrNotFinished refuses to clean up a Job that is still running: stopping one is Cancel's act.
	ErrNotFinished = errors.New("krow: the run has not finished")
	// ErrNotArchived refuses to delete a Job while one of its pods holds output the archive does not.
	ErrNotArchived = errors.New("krow: output not archived")
	// ErrRuntimeUnknown means the catalog has no entry under that name — typically a
	// definition referencing a runtime whose file was removed from the ConfigMap.
	ErrRuntimeUnknown = errors.New("krow: unknown runtime")
	// ErrImageUnresolvable means the digest could not be confirmed to exist.
	ErrImageUnresolvable = errors.New("krow: image cannot be resolved")
)

// DefinitionStore persists definitions. Reads and writes are split into two
// interfaces so read-only consumers (the UI's list pages, KubeCron if it ever
// displays krow definitions) can be handed something that cannot mutate.
// Every read takes a model.Scope, and it is a parameter rather than something the implementation
// derives — the same technique ui.Guard uses for routes, for the same reason: a check that can be
// omitted is a check that will be. The zero Scope admits nothing, so a careless caller sees an empty
// list rather than everybody's rows. A row outside the scope reads as not found and never as
// forbidden, because "forbidden" confirms that something exists.
type DefinitionReader interface {
	Get(ctx context.Context, id string, scope model.Scope) (model.Definition, error)
	GetByName(ctx context.Context, namespace, name string, scope model.Scope) (model.Definition, error)
	List(ctx context.Context, namespace string, scope model.Scope) ([]model.Definition, error)
}

// DefinitionWriter mutates definitions. Every write bumps Generation and recomputes
// the spec hash; callers never set either.
type DefinitionWriter interface {
	// Create returns the stored definition, with ID, Generation and timestamps filled.
	Create(ctx context.Context, d model.Definition) (model.Definition, error)
	// Update applies a new spec. expectedGeneration guards against a concurrent edit
	// and yields ErrConflict when stale.
	Update(ctx context.Context, id string, spec model.DefinitionSpec, expectedGeneration int64) (model.Definition, error)
	// Delete removes the definition. It does not delete emitted objects: that is a
	// separate, explicit act by the caller, because deleting a CronJob stops
	// scheduled work and must never be a side effect.
	Delete(ctx context.Context, id string) error
}

// LibraryReader serves the two things a user registers before authoring a job.
//
// The job form depends on this and not on the concrete store, because it is the
// interface that makes the central rule enforceable in one place: a definition may only
// reference a credential that exists here. See ui.LibraryResolver.
// Every read takes a model.Scope, for the reason DefinitionReader gives — and here it matters more: a
// credential is a database password or an SSH key, so a member of one organisation seeing another's
// library is the sharper of the two leaks. LibraryResolver must pass the *author's* scope, or a
// definition could reference by name a credential its author cannot see.
type LibraryReader interface {
	ListProjects(ctx context.Context, namespace string, scope model.Scope) ([]model.Project, error)
	GetProjectByName(ctx context.Context, namespace, name string, scope model.Scope) (model.Project, error)
	ListCredentials(ctx context.Context, namespace string, scope model.Scope) ([]model.Credential, error)
	GetCredentialByName(ctx context.Context, namespace, name string, scope model.Scope) (model.Credential, error)
}

// LibraryWriter registers and forgets them.
//
// DefinitionsUsingCredential is on the write side rather than the read side on purpose:
// its only caller is the delete path, which has to know what it would orphan before it
// acts. Nothing that merely displays the library needs it.
type LibraryWriter interface {
	CreateProject(ctx context.Context, p model.Project) (model.Project, error)
	// UpdateProject rewrites where a repository points and what it says — never its name or its
	// organisation, for the reasons store.UpdateProject gives: the name is the provenance every
	// definition authored from it recorded, and the organisation is who may see it.
	UpdateProject(ctx context.Context, p model.Project) error
	DeleteProject(ctx context.Context, id string) error
	CreateCredential(ctx context.Context, c model.Credential) (model.Credential, error)
	// UpdateCredential rewrites what a credential says and which keys it holds — never its
	// name, its type, its Secret name or its organisation. Those four are excluded by the
	// implementation rather than by the caller: see store.UpdateCredential for why each one
	// would be a different credential rather than an edit to this one.
	UpdateCredential(ctx context.Context, c model.Credential) error
	GetCredential(ctx context.Context, id string, scope model.Scope) (model.Credential, error)
	DeleteCredential(ctx context.Context, id string) error
	DefinitionsUsingCredential(ctx context.Context, namespace, name string) ([]string, error)
	// DefinitionsUsingProject names the jobs authored from a repository. Unlike its credential
	// neighbour this is not a guard on deletion — it is the repository screen's own content, and
	// the list of what would have to be re-saved for a change to the repository to reach a
	// cluster, since a definition copies the URL rather than following the reference.
	DefinitionsUsingProject(ctx context.Context, namespace, name string) ([]string, error)
}

// Store is the composition the application wires up. It exists for convenience at
// the composition root only; no consumer should depend on it when a narrower
// interface would do.
type Store interface {
	DefinitionReader
	DefinitionWriter
	LibraryReader
	LibraryWriter
}

// ImageResolver turns a selector into a digest-pinned reference.
//
// The spec calls for JobSpec -> digest; the input here is narrowed to the fields
// that can influence the answer. That narrowing is what keeps the phase-2
// build-on-demand resolver implementable without handing it the whole definition:
// a builder needs the code and the dependencies, which are present, and nothing
// else, which is not.
type ImageResolver interface {
	// Resolve returns a reference of the form repository@sha256:... . It returns
	// ErrImageUnresolvable when the digest cannot be confirmed in the registry.
	Resolve(ctx context.Context, req ImageRequest) (ResolvedImage, error)
}

// ImageRequest is the resolver's closed input.
type ImageRequest struct {
	Runtime model.RuntimeSelector
	// Code and Dependencies are unused by the catalog and passthrough resolvers and
	// are the entire input of a future building resolver.
	Code         model.CodeSource
	Dependencies model.DependencySpec
	// Purpose distinguishes the main image from the dependency-installer image,
	// which is usually a different variant of the same runtime.
	Purpose ImagePurpose
}

// ImagePurpose selects which image of a runtime descriptor is wanted.
type ImagePurpose string

const (
	ImagePurposeMain ImagePurpose = "main"
	ImagePurposeDeps ImagePurpose = "deps"
)

// ResolvedImage is the answer, plus how it was obtained so the UI can explain it.
type ResolvedImage struct {
	// Reference is always digest-pinned.
	Reference string
	Digest    string
	// Source is "catalog", "user" or "built".
	Source string
	// Verified is true when the resolver confirmed the digest exists in the
	// registry. False means the reference was accepted unverified — recorded rather
	// than hidden, because it changes what a failed pull later means.
	Verified bool
}

// HostKeyScanner fetches the SSH host keys of named hosts, for the credential form.
//
// An authoring aid and nothing else, in the same register the ref resolver used to occupy: it
// turns something a person would have gone and looked up into something the form can offer. **No
// implementation may be called while a job runs** — a job verifies host keys against the file that
// was stored when the credential was registered, and a scan on the path of a running job would be
// trust-on-first-use dressed up as verification. Nil is a supported wiring and means the control is
// not offered.
//
// One thing it does that the removed ref resolver refused to. That interface never let the
// request's own contents decide where krow's network access goes; here the host to scan *is* the
// input, so that property cannot hold and is replaced by a bound: the port is fixed by the
// implementation, so a submission can learn only what SSH on an address it names offers, which is
// public on any host that has a key. What it cannot become is a port prober.
type HostKeyScanner interface {
	// Scan returns one result per host, in the order asked for. A host that did not answer is a
	// result carrying an Err and not an error from the call: losing the nine hosts that responded
	// because the tenth is down would send the operator back to pasting, which is what this exists
	// to end. An error from the call itself means the request was refused whole — too many hosts,
	// or none.
	Scan(ctx context.Context, hosts []string) ([]HostKeys, error)
}

// HostKeys is what one host answered, or why it did not.
type HostKeys struct {
	// Host is the target as asked for, unresolved. This is the string the known_hosts entry is
	// keyed on *and* the string ssh will look up when the play runs, and keeping those two
	// identical is the entire value of scanning rather than pasting: `ssh-keyscan edge-01` records
	// the alias while ssh looks up whatever `ansible_host=` says, which is the failure that reached
	// a real cluster as "I followed the doc and it still fails".
	Host string
	Keys []HostKey
	// Err is why this host produced nothing, phrased for whoever has to go and fix it.
	Err string
}

// HostKey is one host key in the two spellings that are needed: one to store, one to read.
type HostKey struct {
	// Algorithm is the key type, e.g. ssh-ed25519.
	Algorithm string
	// Line is the known_hosts entry, byte-exact, ready to be stored.
	Line string
	// Fingerprint is the SHA256 form `ssh-keygen -l` prints.
	//
	// The only part of a scan carrying any assurance, which is why it exists separately from Line.
	// A scan trusts whatever answered the lookup; comparing this against what the host's owner
	// published is the step that turns that into verification, and it is a step only a person can
	// take. So the screen shows it and asks.
	Fingerprint string
}

// CodeDelivery turns a CodeSource into pod fragments plus any objects that must
// exist before the pod does.
//
// Three implementations, one per CodeSourceKind, selected by a factory. The
// interface returns Kubernetes types because that is what it produces; wrapping
// them in a parallel vocabulary would buy nothing and lose fidelity.
type CodeDelivery interface {
	// Plan is pure: it computes, it does not call the API server. Applying the
	// returned Objects is the caller's job, in the caller's order.
	Plan(ctx context.Context, in CodePlanInput) (CodePlan, error)
}

// CodePlanInput is everything code delivery is allowed to see.
type CodePlanInput struct {
	Definition model.Definition
	Runtime    model.RuntimeDescriptor
	// NamePrefix is the emitted-object name prefix, e.g. "krow-nightly-report".
	NamePrefix string
	// Labels are the ownership labels every emitted object must carry.
	Labels map[string]string
	// Revision overrides the git source's pinned revision for this build alone. Empty is the normal
	// case and means the definition's own.
	//
	// It is a separate field rather than a rewritten spec because the spec hash is taken from the
	// spec: a revision written in would change the hash for one run and then read as drift. See
	// LaunchRequest.Revision for who sets it and what it costs.
	Revision string
}

// CodePlan is the fragment CodeDelivery contributes to the pod, plus the objects it
// needs applied first.
type CodePlan struct {
	// Objects are ConfigMaps to apply before the workload. Immutable and named by
	// content hash, so applying the same plan twice is a no-op.
	Objects []ConfigMapObject
	// InitContainers run before the main container, e.g. the git clone.
	InitContainers []corev1.Container
	Volumes        []corev1.Volume
	// VolumeMounts are added to the main container.
	VolumeMounts []corev1.VolumeMount
	// CodePath is the absolute path of the entrypoint file inside the container, fed
	// to the runtime's ArgsTemplate. Empty for CodeSourceInImage.
	CodePath string
	// WorkingDir overrides the runtime default, e.g. the git checkout subdirectory.
	WorkingDir string
}

// ConfigMapObject is a ConfigMap krow will apply. Typed narrowly rather than as
// client.Object so a code-delivery implementation cannot smuggle in a Secret, a
// Role, or anything else the apply path is not meant to create.
type ConfigMapObject struct {
	Name string
	Data map[string]string
	// Immutable is always true for code and parameter ConfigMaps: content-addressed
	// names make mutation meaningless and immutability lets the kubelet skip watches.
	Immutable bool
	Labels    map[string]string
}

// ManifestBuilder is the core of the product: definition in, manifests out.
//
// It is pure and total. Given the same definition, catalog entry and resolved
// images it returns byte-identical output, which is what makes golden-file tests
// meaningful and what makes the spec hash a valid drift signal.
type ManifestBuilder interface {
	// BuildScheduled emits exactly one CronJob plus its prerequisites. It is called
	// when a definition is saved, and never on a schedule tick.
	BuildScheduled(ctx context.Context, in BuildInput) (Manifests, error)
	// BuildOnDemand emits one standalone Job for an immediate run. It is a full Job
	// built from the same input, not a copy of the CronJob's template, so a manual
	// run can carry different parameter values.
	BuildOnDemand(ctx context.Context, in BuildInput) (Manifests, error)
}

// BuildInput is the complete, already-resolved input to manifest generation.
// Resolution happens before the builder runs so the builder itself performs no I/O.
type BuildInput struct {
	Definition model.Definition
	Runtime    model.RuntimeDescriptor
	MainImage  ResolvedImage
	// DepsImage is zero when the definition declares no dependencies.
	DepsImage ResolvedImage
	// Parameters are the resolved values: defaults merged with user input, validated
	// against the declared types.
	Parameters map[string]string
	// Options are the effective runtime option values — the definition's frozen ones, with launch
	// overrides applied for the options the descriptor marks promptOnLaunch. Computed by the caller
	// with model.EffectiveOptions, so the filtering happens once and the emitter renders what it is
	// given.
	//
	// Deliberately not read from the spec by the emitter: a scheduled build and an on-demand build
	// differ in exactly this map, and having one source for it is what keeps a launch value out of
	// the spec hash.
	Options map[string]string
	// RunID disambiguates on-demand Job names. Empty for BuildScheduled.
	RunID string
	// Revision overrides the git source's pinned revision for this build alone, and travels beside
	// the spec rather than in it so the spec hash is unaffected. Set from LaunchRequest.Revision;
	// always empty for BuildScheduled, because a scheduled occurrence has no delivery behind it.
	Revision string
	// Inventory is the library inventory the definition names, resolved: the host list and the host
	// keys that verify it. Nil when the definition names none.
	//
	// It travels beside the spec, like Revision and InventoryAddrs and for both of their reasons.
	// Reading the library is I/O and the emitter does none; and the content must not enter the spec
	// hash — a definition points at an inventory by name, so adding a host to a fleet must not stamp
	// every job that runs against it with a hash matching no stored definition. See
	// model.DefinitionSpec.InventoryRef for the trade that makes the reference a reference.
	Inventory *model.InventorySpec
	// InventoryAddrs is what the definition's inventory hosts resolve to, as CIDR blocks, for the
	// NetworkPolicy's SSH rule. Supplied by the applier — resolution is I/O and the emitter does
	// none — and recomputed at every apply, deliberately: stored addresses would go stale with
	// DNS, and stale addresses in a NetworkPolicy present as a play timing out against one host.
	InventoryAddrs []string
	// LaunchedBy is LaunchRequest.LaunchedBy, carried to the pod. Empty for a scheduled build.
	LaunchedBy string
}

// Manifests is the emitter's output: prerequisites first, workload last.
//
// Exactly one of CronJob or Job is set. Both being nil is a bug, not a valid
// "nothing to do": a definition that emits no workload should have failed validation.
type Manifests struct {
	// Namespace every object lands in. Held here rather than read back off the
	// objects so the renderer has one source of truth for it.
	Namespace string

	ConfigMaps []ConfigMapObject
	// ServiceAccount is the job's identity. Emitted with no RoleBinding: it exists so
	// the pod has a nameable identity for audit and for anyone who later wants to
	// grant it something, not so it can do anything today.
	ServiceAccount *corev1.ServiceAccount
	// NetworkPolicy is nil unless the instance emits policies (--job-network-policies): a policy
	// does nothing on a CNI that does not implement it, so emitting it by default would promise
	// an isolation nobody gets.
	NetworkPolicy *networkingv1.NetworkPolicy
	CronJob       *batchv1.CronJob
	Job           *batchv1.Job

	// SpecHash is the annotation value written on every object, and the value drift
	// detection compares against.
	SpecHash string
	// YAML is the rendered output in apply order. Kept alongside the typed objects
	// because it is what golden tests compare and what the UI's "show manifest"
	// panel displays — both must see exactly what would be sent.
	YAML []byte
}

// Applier is the only write path to the cluster.
//
// Two methods rather than one, because the two carry different promises and the UI
// has to say which one the user is getting:
//
//   - Apply installs the CronJob and its prerequisites. It runs once per save. From
//     then on kube-controller-manager triggers the occurrences and krow can be off
//     for a month without a run being missed.
//   - Launch creates a single Job now, with the parameter values the user just
//     typed. It requires krow to be up at that instant — this is the on-demand
//     availability regime the README states rather than hides.
//
// Neither method waits for the workload. Blocking until a Job finishes would put a
// product goroutine on the critical path of an execution, which is exactly the
// tripwire the design is built around.
type Applier interface {
	Apply(ctx context.Context, d model.Definition) (Applied, error)
	// Launch creates one Job now, from the values in the request.
	Launch(ctx context.Context, d model.Definition, req LaunchRequest) (Launched, error)
	// Cancel stops one run: it deletes the Job, and never the CronJob.
	//
	// On the interface rather than behind a capability check, because every implementation of this
	// interface can answer it — the refusing one refuses, as it refuses Apply and Launch, and a
	// screen that has a Run button has somewhere to put a Cancel button.
	//
	// It takes the definition, not a namespace, because the Job must be one of d's runs: a Job of
	// another template answers ErrNotFound.
	Cancel(ctx context.Context, d model.Definition, jobName string) (Cancelled, error)
	// Remove takes a deleted definition's scheduled work out of the cluster: the CronJob krow emitted
	// for it, deleted so that runs already started finish, and the ConfigMaps no live Job references.
	// What a run left in the archive is history and is never touched.
	Remove(ctx context.Context, d model.Definition) error
}

// FinishedRuns removes the Job a finished run left in the cluster, ahead of its
// ttlSecondsAfterFinished. One Job, at a person's request: the routine cleanup stays Kubernetes's.
//
// Separate from Applier, and asked for by type assertion as LiveSteps is: a wiring without it has a
// run page without the button.
type FinishedRuns interface {
	// Finished reports whether the Job is still in the cluster and has ended. A Job that is gone, or
	// that is not one of d's runs, is false and no error.
	Finished(ctx context.Context, d model.Definition, jobName string) (bool, error)
	// RemoveFinished deletes the Job and its pods. archived holds the UID of every pod whose output
	// the archive has; a pod of the Job that is not in it answers ErrNotArchived, a Job still running
	// ErrNotFinished, a Job that is gone or not one of d's runs ErrNotFound. Nothing is deleted then.
	RemoveFinished(ctx context.Context, d model.Definition, jobName string, archived map[string]bool) error
}

// Cancelled is what happened, in enough detail for a screen to tell the truth about it.
//
// Four fields rather than an error, because the interesting outcomes are not failures and would be
// flattened by one. "Stopped, and its output was saved" and "stopped, but the output was lost" are
// both successes and are not the same news; "it had already finished" is a third.
type Cancelled struct {
	Namespace string
	JobName   string
	// Deleted is true when this call removed the Job.
	Deleted bool
	// AlreadyGone means it had finished or been removed between the page rendering and the click.
	// Not an error: the caller asked for it not to be running, and it is not running.
	AlreadyGone bool
	// Captured is how many pods were archived with their logs before the delete. Zero with no error
	// is ordinary — a job whose pod never started has nothing to capture.
	Captured int
	// CaptureError is why history may be incomplete, or empty. Carried rather than returned: the
	// run stopped, and that fact must not be reported as a failure because the archive struggled.
	CaptureError string
}

// LaunchRequest is everything one on-demand run carries beyond the definition itself.
//
// A struct rather than a widening parameter list, and the reason is the third field: options and
// parameters are both "values typed at launch" and are emphatically not the same thing, so a caller
// passing them positionally would eventually pass them the wrong way round.
//
// Nothing here is stored and nothing enters the spec hash. These values reach the pod, and the
// archive learns them from the pod's annotations — which is what keeps a manual run with --check from
// reading as an edit to the definition.
type LaunchRequest struct {
	// Parameters are the survey answers, merged over the declared defaults by the applier.
	Parameters ParameterValues
	// Options override the definition's frozen runtime options. Only those the descriptor marks
	// promptOnLaunch are honoured; see model.EffectiveOptions for why the filter is applied at the
	// bottom rather than trusted from above.
	Options map[string]string
	// RunID is normally empty and a fresh one is generated. A caller supplies one when the launch
	// has an external identity that may arrive twice — a webhook redelivery is the case this exists
	// for — so that the duplicate collides on the Job name rather than being remembered here.
	RunID string

	// Revision runs a commit other than the one the definition pinned. Empty is the normal case.
	//
	// Set only by the forge webhook, only for a definition whose `spec.trigger.followRef` is on, and
	// only from a signed payload. That chain is the whole safety argument, because this field is the
	// one way an external caller influences *which code runs* — everything else a delivery could
	// carry (parameters, options) is deliberately ignored for exactly that reason. What makes this
	// one different is that it is the point of a pipeline, and that the definition has to have opted
	// in field-by-field for it to be read at all.
	//
	// It never enters the spec hash. A push is not an edit, so the definition's stored spec and the
	// hash on its objects are untouched; the commit that actually ran is recorded as an annotation on
	// the Job instead. Same treatment as an option overridden at launch.
	Revision string
	// LaunchedBy is who pressed Launch: the account name, or a short description of what launched it
	// ("github webhook"). A launch-time value like Revision — on the pod as an annotation, recorded by
	// the archive, and never in the spec hash, because the same definition launched by two people is
	// the same definition.
	LaunchedBy string
}

// ParameterValues are the values entered at launch time, keyed by parameter name.
//
// Values are strings because the destination is a process environment, which has no
// other type. They are not secret: they land in a ConfigMap and an annotation, both
// readable by anyone with get on the namespace.
type ParameterValues map[string]string

// Applied reports what Apply installed, for the UI to display and for nothing else
// to depend on.
type Applied struct {
	Namespace string
	// CronJobName is empty for a definition that only runs on demand: there is
	// nothing to install until someone launches it.
	CronJobName string
	ConfigMaps  []string
	SpecHash    string
}

// Launched identifies the Job that was created. The archive will produce the
// execution row independently, from the watcher — this is not a handle to wait on.
type Launched struct {
	Namespace string
	JobName   string
	UID       string
}

// ErrClusterUnavailable means there is no cluster to write to at all — krow was
// started without in-cluster config, or in demo mode. It is distinct from an RBAC
// denial or an apiserver error, because the UI must say "not connected to a
// cluster" rather than implying the request was refused.
var ErrClusterUnavailable = errors.New("krow: no cluster is attached")

// ErrLaunchValueRefused is a value typed at launch that the runtime would evaluate rather than read
// (model.ParameterMapping.RefuseAtLaunch). The person launching can fix it, so the screen answers 422.
var ErrLaunchValueRefused = errors.New("krow: launch value refused")

// SecretWriter creates a Kubernetes Secret from values the user just typed.
//
// This is gray area 1, resolved as option B, and it is the single narrowest crack in
// the "krow never stores, reads or transmits a secret value" guarantee. What it buys:
// a developer can register a git token from the UI instead of asking an operator to
// run kubectl. What it costs, stated exactly:
//
//	before  krow never stores, reads or transmits the value of a secret
//	after   krow never stores or reads the value of a secret; at your explicit
//	        request it forwards one, once
//
// Every word of the "after" is enforced rather than promised:
//
//   - Create is the only method. There is no Get, no Update, no List-with-data. The
//     interface cannot read back what it wrote.
//   - The values arrive as model.SecretValues and go straight to the API server. They
//     are never written to SQLite, never logged, never rendered, and never returned.
//   - Everywhere else in the codebase, Secrets are reached through the metadata-only
//     client, whose PartialObjectMetadata has no Data field.
//   - The RBAC grants `create` on secrets and nothing else — not get, not update, not
//     delete. So even a compromised krow cannot read the Secret it made.
//
// It is off by default (--allow-secret-creation). With it off, Create returns
// ErrSecretCreationDisabled and the UI asks the user for the name of a Secret that
// already exists instead.
type SecretWriter interface {
	// Create writes the Secret. It fails rather than overwrites if the name is taken:
	// silently replacing a Secret is how an unrelated job starts failing at 3am.
	Create(ctx context.Context, req SecretRequest) error
	// Delete removes a Secret krow created, and refuses any other.
	//
	// The refusal is by *label*, never by name. Names are derived
	// (model.CredentialSecretName), so a name alone proves nothing about who made the object —
	// and a delete path that trusted the name would let forgetting a credential destroy an
	// unrelated Secret that happened to collide. It is the mirror of the rule on the way in:
	// krow creates a Secret, so krow may delete that Secret and nothing else.
	//
	// Deleting an absent Secret is success. The caller is reconciling, not asserting existence:
	// an operator who removed it by hand must not be left with a credential that cannot be
	// forgotten.
	Delete(ctx context.Context, namespace, name string) error

	// Replace rotates the material behind a credential that already exists: a token that expired,
	// a key that was reissued, a known_hosts that did not cover a host.
	//
	// It is **Delete followed by Create**, and that is the whole design rather than an
	// implementation note. There is deliberately no `update` and no `patch` anywhere in this
	// interface or in the Role, because either would let krow modify a Secret it did not make —
	// Delete is label-scoped and refuses anything without krow's own managed-by label, so
	// composing the two inherits that refusal instead of working around it. Rotation therefore
	// needs no verb that forgetting a credential did not already need, and an instance with
	// deletion switched off cannot rotate, which the UI says rather than discovers.
	//
	// Create still fails rather than overwrites, and that property is why this method exists at
	// all: an overwrite must be something a caller asked for by name, never what Create quietly
	// does when a name is taken.
	//
	// The window between the two is real and is the cost. A pod starting in it fails to mount and
	// fails loudly; a job already running is unaffected, because the kubelet resolved the Secret
	// when the pod started. What must never happen is the reverse order — create then delete —
	// which would delete the object just written.
	Replace(ctx context.Context, req SecretRequest) error
}

// LiveLogs follows the output of a run that has not finished.
//
// Distinct from archive.LogSource, which serves what was captured *after* a pod terminated. This is the
// other half of the same question asked while somebody is watching: a launch is interactive, and being
// redirected to a screen that says nothing until the pod exits is the difference between a tool you watch
// and a tool you reload.
//
// **It reads and never writes, and nothing depends on it.** If this fails, or if krow is not running at
// all, the job is unaffected — a pod already created finishes on its own. That is what keeps a live view
// from putting the product on the critical path of an execution: it is a window, not a wire.
//
// Nil is a supported wiring. The launch flow then behaves as it did before, redirecting to the definition
// rather than to a stream.
type LiveLogs interface {
	// Follow returns the combined output of the pod belonging to jobName, following it until the pod
	// ends or the context is cancelled.
	//
	// The status is returned alongside because a pod that has not started has no logs and *that* is the
	// thing worth showing: "waiting — the image is being pulled" or "blocked — a Secret it mounts is
	// missing" is the answer somebody staring at an empty pane needs.
	Follow(ctx context.Context, namespace, jobName string) (LiveStream, error)
}

// LiveSteps reads, once, what each step of a run in progress is doing — for the pipeline view.
//
// Separate from LiveLogs rather than two more methods on it, because nothing that follows a run needs
// it: a wiring whose LiveLogs does not implement this has a live page without tiles, which is what that
// page was before. The UI asks for it by type assertion and copes with its absence.
//
// The same rule as LiveLogs, stated again because a poll is where it would be broken first: it reads
// and never writes, keeps nothing between calls, and the run is unaffected by whether anybody asks.
type LiveSteps interface {
	// Steps reads the run's newest pod now and reports its containers in run order. Output is always
	// nil: this is a status, and a poll that opened a log stream every few seconds would cost the
	// apiserver a stream per viewer for nothing.
	Steps(ctx context.Context, namespace, jobName string) (LiveStream, error)
	// StepLog opens one container's output as it stands — not followed — keeping at most the last
	// tailLines lines. ErrNotFound when the run has no such container or it has not started.
	StepLog(ctx context.Context, namespace, jobName, container string, tailLines int64) (io.ReadCloser, error)
}

// LiveStream is an open follow of one run.
type LiveStream struct {
	// Output is the log stream. Nil when the pod has not produced any yet, which is not an error.
	Output io.ReadCloser
	// Pod is the pod being followed, for the caller to name in the UI.
	Pod string
	// Status is a short human sentence about the phase — empty once output is flowing.
	Status string
	// Done is true when the pod has already reached a terminal state, so the caller knows to stop
	// rather than reconnect: the archive takes over from there.
	Done bool
	// DefinitionID is the definition the Job was emitted for, read off the Job's own label, or "" for a
	// Job krow did not emit. It is what a reader's access is decided by: a run is addressed by its Job's
	// name, and a name says nothing about who may read what it prints.
	DefinitionID string
	// ScaleSet and StartedAt describe a runner pod. Filled by LiveRunners.Runner only.
	ScaleSet  string
	StartedAt time.Time
	// Steps is what each container of the pod is doing, in run order. Filled by LiveSteps.Steps and
	// LiveRunners.Runner only.
	Steps []archive.Step
}

// WorkloadInspector reads what the cluster actually holds for a definition, so the screen can say
// so *before* a run fails over the difference.
//
// Three findings and nothing else, each one a failure that is otherwise discovered at the worst
// time: the CronJob is gone (the schedule looks installed and nothing will ever fire), the
// spec-hash annotation disagrees with the stored definition (what runs is not what the screen
// shows), and a field manager other than krow has written spec fields (somebody edits the object
// directly, and the next save will silently overwrite their change — or theirs overwrote ours).
//
// Nil is a supported wiring and means the screen says it could not check — which must never be
// rendered as "the cluster matches". The same rule the library's drift report follows.
type WorkloadInspector interface {
	// CronJobState reports on the named CronJob. A missing object is a state, not an error:
	// Checked true, Exists false.
	CronJobState(ctx context.Context, namespace, name string) (WorkloadState, error)
}

// WorkloadState is what the cluster holds, as metadata alone.
type WorkloadState struct {
	// Exists is meaningful only when the read succeeded; the caller decides what absence means —
	// for a scheduled definition it is the sharpest finding this interface produces.
	Exists bool
	// SpecHash is the krow.dev/spec-hash annotation, empty when absent — which is itself a
	// finding: an object krow applied always carries one.
	SpecHash string
	// ForeignManagers lists field managers other than krow that own spec fields. Status writers
	// (kube-controller-manager updating .status) are excluded: the controller doing its job is
	// not drift.
	ForeignManagers []string
	// NetworkPolicy reports whether the NetworkPolicy krow emits beside the CronJob — same name — is in
	// the cluster. Read alongside the CronJob because a page that says egress is enforced has to have
	// seen the object doing the enforcing (audit SEC-19): turning --job-network-policies on changes no
	// spec hash, so a CronJob applied before it carries on with no policy until it is saved again.
	// Meaningful only when NetworkPolicyErr is empty.
	NetworkPolicy bool
	// NetworkPolicyErr says why the policy could not be read — RBAC, the apiserver. Its own answer,
	// never folded into "absent", by the same honesty rule as the rest of this struct.
	NetworkPolicyErr string
}

// SecretInventory reports which of krow's Secrets actually exist.
//
// The counterpart to the rule that a credential exists only if krow created its Secret: the rule says
// what may exist, and this is what checks whether it still does. Read-only, and metadata-only — an
// implementation must return names and never values.
//
// Nil is a supported wiring and means the screen says it could not check, which must never be rendered
// as "the library is clean".
type SecretInventory interface {
	List(ctx context.Context, namespace string) ([]SecretPresence, error)
}

// SecretPresence is one Secret krow created, as metadata alone.
type SecretPresence struct {
	Name string
	// CredentialName comes from the label krow stamped, not from parsing the name. A Secret whose
	// label disagrees with its name is drift worth seeing rather than drift worth hiding.
	CredentialName string
	CreatedAt      time.Time
}

// SecretRequest is the write-only payload.
//
// Values is model.SecretValues rather than a plain map so the type itself is
// greppable: `grep -rn SecretValues` finds every place in the codebase where a secret
// value can exist, and the answer must stay small enough to read in one screen.
type SecretRequest struct {
	Name      string
	Namespace string
	// Type is the Kubernetes Secret type string, e.g. "Opaque" or
	// "kubernetes.io/ssh-auth". Chosen from a closed set by the caller.
	Type string
	// Labels mark the Secret as krow-managed so the library can list it by metadata
	// alone, without ever reading its data.
	Labels      map[string]string
	Annotations map[string]string
	Values      model.SecretValues
}

// ErrSecretCreationDisabled means --allow-secret-creation is off. Distinct from a
// permission error, because the fix is different: this one is a flag, not RBAC.
var ErrSecretCreationDisabled = errors.New("krow: creating secrets is disabled")

// ErrSecretMaterialLost means a Replace deleted the old Secret and then failed to write the new
// one, so the credential now has no material behind it.
//
// It exists because Replace has two failure modes that need opposite words, and the first version
// of it printed the alarming one for both. A refusal at the *delete* changed nothing at all — the
// commonest cause is `secrets.allowDeletion` being off, and telling somebody their Secret "may now
// be missing" when it is untouched sends them to check a cluster that is fine. A failure at the
// *create* is the other case and is genuinely urgent: the row still exists, every screen still
// lists the credential, and nothing reveals the material is gone until a job fails to mount it.
//
// So the distinction is carried in the error rather than guessed at from the message, and only the
// second case says so.
var ErrSecretMaterialLost = errors.New("krow: the old secret was deleted and the new one was not written")

// ErrSecretExists means the name is taken. Reported rather than resolved: krow does
// not know whether the existing Secret is the same credential or an unrelated one,
// and overwriting on that guess is how an unrelated job starts failing.
var ErrSecretExists = errors.New("krow: a secret with that name already exists")

// Materialiser mirrors the library into the cluster as native objects.
//
// The split is the one the whole design turns on: non-secret configuration becomes a
// ConfigMap, secret material becomes a Secret (through SecretWriter, once). Nothing
// here is on the critical path — a project's values are copied into a definition's spec
// when the job is authored, so a running job never reads these objects. They exist so
// the library is reconstructible from the cluster and manageable declaratively, not so
// krow can look things up at run time.
//
// Best-effort by contract: the caller records the library entry first and mirrors
// second, and an unreachable cluster must not stop someone registering a repository.
type Materialiser interface {
	PutProject(ctx context.Context, p model.Project) error
}

// CacheClaims answers whether a definition may mount the cache claim it names (audit SEC-43).
//
// A claim is mounted read-write and every organisation's pods run in one jobs namespace, so a name
// alone would let an author plant a package in another team's cache. The claim must carry
// model.LabelOrganisation with the definition's organisation; anything else, including "could not
// read it", is an error that names the claim and the fix.
//
// A capability rather than a method on Applier: the save handler asks it *before* storing, so the
// refusal lands on the form field, and an applier with no cluster has nothing to ask. The applier that
// implements it also runs it inside Apply and Launch, so a path that never sees the form (a follow, a
// webhook launch) is refused too.
type CacheClaims interface {
	CheckCacheClaim(ctx context.Context, d model.Definition) error
}

// ActiveRuns lists the runs in progress: the Jobs krow emitted that still have an active pod.
//
// The archive only knows a run once its pod has terminated, so without this a job in progress was
// invisible the moment its live page was closed. A read of the cluster, never stored — a run is "active"
// for as long as Kubernetes says so, and for not one second longer, which keeps this off every job's
// critical path. Not scoped: the cluster knows no organisations. The UI filters by the definitions the
// reader may see (Server.activeRuns), and nothing else may call this.
type ActiveRuns interface {
	Active(ctx context.Context, namespace string) ([]ActiveRun, error)
}

// ActiveRunners lists the runner pods in progress in a namespace krow only observes (ARC's).
//
// A read of the cluster, never stored, for the same reason as ActiveRuns. Not scoped either, and the
// UI shows it to an unrestricted reader only: a runner pod belongs to no organisation, which is the
// rule the Runners screen already applies (Server.mayReadObservedRuns).
type ActiveRunners interface {
	ActiveRunners(ctx context.Context, namespace string) ([]ActiveRunner, error)
}

// LiveRunners reads one runner pod in progress, for its page: LiveSteps for a pod krow only observes.
//
// The same rules: it reads and never writes, and keeps nothing between calls. LiveStream.DefinitionID
// is always empty — a runner has no owner — so the UI admits an unrestricted reader only, and asks that
// before it calls this.
type LiveRunners interface {
	// Runner reports the pod's containers in run order. ErrNotFound when there is no such runner pod.
	Runner(ctx context.Context, namespace, pod string) (LiveStream, error)
	// RunnerLog opens one container's output as it stands, not followed: all of it when tailLines is 0.
	RunnerLog(ctx context.Context, namespace, pod, container string, tailLines int64) (io.ReadCloser, error)
}

// ActiveRunner is one runner pod that has not terminated, as metadata only.
type ActiveRunner struct {
	// ScaleSet is the actions.github.com/scale-set-name label.
	ScaleSet  string
	PodName   string
	Namespace string
	// StartedAt is pod.status.startTime; zero while the pod is still being scheduled.
	StartedAt time.Time
}

// ActiveRun is one Job with an active pod, as metadata only.
type ActiveRun struct {
	// Definition is the template's name, from the krow.dev/definition label.
	Definition string
	// DefinitionID is the template's id, from krow.dev/definition-id: what scoping keys on.
	DefinitionID string
	JobName      string
	Namespace    string
	// StartedAt is job.status.startTime; zero until the Job controller has set it.
	StartedAt time.Time
	// LaunchedBy is the pod template's krow.dev/launched-by annotation: "" for a scheduled run.
	LaunchedBy string
}
