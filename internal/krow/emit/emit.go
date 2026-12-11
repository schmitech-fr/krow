// Package emit is the compiler: a definition goes in, Kubernetes manifests come out.
//
// It is the whole product in one sentence, so it is worth being precise about what it
// does not do. It performs no I/O: images are resolved before it runs, the catalog is
// handed to it, and it never touches the API server. It is pure and total — the same
// input produces byte-identical output, which is what makes the golden tests
// meaningful and what makes the spec hash a valid drift signal.
//
// Three properties are constants here rather than inputs, so that no catalog entry,
// no definition and no future caller can weaken them:
//
//   - restartPolicy is always Never. With OnFailure the kubelet restarts the
//     container in place and every earlier attempt's output becomes unreachable; the
//     archive keys on pod UID precisely so each retry is its own row.
//   - the container security context is fixed: non-root, read-only root filesystem,
//     all capabilities dropped, seccomp RuntimeDefault, no privilege escalation.
//   - automountServiceAccountToken is always false. A batch job needs no API access,
//     and a token in the pod is a credential for a compromised script to steal. The one
//     exception is not a job: the repository sync Job (reposync.go), whose whole output is
//     a ConfigMap, under an account that may write ConfigMaps and nothing else.
//
// The runtime descriptor may choose the UID/GID and which directories are writable.
// It may not choose whether the root filesystem is writable.
package emit

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// Label and annotation keys written on every emitted object.
const (
	LabelManagedBy    = "app.kubernetes.io/managed-by"
	LabelName         = "app.kubernetes.io/name"
	LabelDefinition   = "krow.dev/definition"
	LabelDefinitionID = "krow.dev/definition-id"

	AnnotationSpecHash   = "krow.dev/spec-hash"
	AnnotationGeneration = "krow.dev/definition-generation"
	AnnotationRuntime    = "krow.dev/runtime"
	AnnotationTrigger    = "krow.dev/trigger"
	// AnnotationRevision records the commit a run actually checked out, and appears only when that
	// was not the definition's pinned revision — a forge delivery on a definition whose trigger
	// follows the ref. It exists because the override deliberately does not enter the spec hash, which
	// otherwise leaves "which commit did this build?" answered nowhere.
	AnnotationRevision   = "krow.dev/revision"
	AnnotationParameters = "krow.dev/parameters"
	// AnnotationLaunchedBy records who launched a run by hand or by webhook. Absent on a scheduled
	// occurrence, which nobody launched: the CronJob did.
	AnnotationLaunchedBy = "krow.dev/launched-by"
	// AnnotationOptions records the effective runtime options — Ansible's --limit, --tags, --check.
	// Separate from the parameters annotation because they are a different thing: a parameter is an
	// input to the code, an option changes what the runtime does with it, and a reader asking "why
	// did this run touch three hosts" is asking about the second.
	AnnotationOptions = "krow.dev/options"

	// ArgoCD prunes objects it considers extraneous. This tells it not to — necessary
	// but not sufficient; see the GitOps section of docs/step0/06-failure-modes.md.
	AnnotationArgoCompare = "argocd.argoproj.io/compare-options"

	ManagedByValue = "krow"
)

// Volume names. Fixed rather than generated: they appear in the golden files and in
// people's kubectl output, and stable names make a diff readable.
const (
	volumeCode      = "code"
	volumeInventory = "inventory"
	volumeDeps      = "deps"
	volumeDepsCache = "deps-cache"
	volumeWorkspace = "workspace"
	volumeTmp       = "tmp"
	// volumeSecret prefixes one projected volume per *directory* secrets are mounted
	// into, not one per reference. See secretFileMounts.
	volumeSecret         = "secret-"
	volumeGitCredentials = "git-credentials"
	volumeForgeHostKeys  = "forge-hostkeys"
)

// Container names. ContainerMain is what the archive's log sections are keyed on, and what the
// archiving watcher looks for when it reads an occurrence's exit code and effective image —
// which is why it is the one of the three that is exported.
const (
	ContainerMain = "main"
	// ContainerDeps and ContainerClone are exported for the same reason as ContainerMain: things
	// outside this package read an occurrence's output section by section, and a section is keyed
	// on the container name. A reader that hard-coded "git-clone" would drift the day this did.
	ContainerDeps  = "deps"
	ContainerClone = "git-clone"
)

// MarkerRevision prefixes the line the clone container prints to say which commit it actually
// checked out.
//
// It exists because a branch source cannot be answered before the fact. AnnotationRevision is
// written by krow when krow knows the commit, and for a scheduled occurrence krow is not
// running: kube-controller-manager creates the Job from a template baked days earlier. The only
// component present at every occurrence is the pod, so the pod is what reports.
//
// A marked line rather than a bare SHA, and a marked line rather than an annotation the pod
// writes itself: an emitted job has no ServiceAccount token by deliberate design, so it cannot
// call the apiserver to annotate anything. Its output is the one channel out, the archiver is
// already reading that output section by section, and a fixed prefix is what lets the reader
// find the line without parsing git's prose.
//
// Printed *in addition to* the human "checked out …" line, not instead of it. The human line is
// what somebody reads in the log viewer; this one is for the archive.
const MarkerRevision = "krow.dev/checked-out="

// InventoryMountDir and InventoryFile are where a declared inventory lands in the pod. Fixed and
// documented rather than configurable: the runtime descriptor's InventoryArgs template and the
// form's hint both name this path, and three sources of one truth is two too many.
const (
	InventoryMountDir = "/krow/inventory"
	InventoryFile     = "hosts"
)

// File modes on projected volumes. 0444 for code (world-readable, never writable);
// 0400 for secrets (owner only, and the owner is the non-root job user).
const (
	modeCode   int32 = 0o444
	modeSecret int32 = 0o400
)

// Builder implements port.ManifestBuilder.
type Builder struct {
	// GitImage is the init container that clones a repository. It is configuration
	// rather than a constant because air-gapped clusters mirror it, and it is pinned
	// by digest for the same reason every other image is.
	GitImage string
	// NetworkPolicies decides whether a NetworkPolicy is emitted beside every workload.
	//
	// **Off by default, and the zero value is the default on purpose.** A NetworkPolicy is inert
	// unless the cluster's CNI implements one — plain Flannel ignores them entirely — so emitting
	// one everywhere produced an object that looked like an egress control and, on a large number
	// of clusters, was decoration. A security control that is sometimes theatre is worse than none,
	// because it is the one people stop checking. Many platform teams also own network policy
	// centrally and do not want a workload shipping its own.
	//
	// So it is the operator's call, made once, with a flag: `--job-network-policies`. When it is on
	// nothing about the policy changed — the DNS floor, the 443 for declared packages, the SSH to a
	// declared inventory are all exactly as they were, and their tests still assert them by value.
	//
	// It is the only switch: organisations used to be able to raise it, which was a second control
	// for one concern, and was removed.
	//
	// What this costs is stated rather than hidden: with it off, an emitted job's egress is whatever
	// the namespace already allows, and the definition's own egress mode is recorded but enforces
	// nothing. The screens say so — see ui.egressLabel — because a page that printed "dns-only" over
	// a job with unrestricted egress would be the exact failure this product is most careful about.
	NetworkPolicies bool
	// DNSNamespace and DNSPodLabel select the cluster DNS pods for the egress
	// policy. Default kube-system / k8s-app=kube-dns, which kube-dns and CoreDNS
	// both use.
	DNSNamespace string
	DNSPodLabel  map[string]string
	// RegistryMirror replaces the registry host of every image this emitter writes.
	//
	// The reason it exists is a quota rather than an aesthetic: an unauthenticated Docker Hub pull is
	// rate-limited per IP, so a cluster of any size eventually finds its jobs failing to start for a
	// reason that has nothing to do with the jobs. Pointing at a mirror or a private registry fixes
	// that, and GitImage was already configuration "because air-gapped clusters mirror it" — this is
	// the same need for every other image.
	//
	// **Only the host changes; the digest never does.** That is what makes a mirror safe rather than a
	// way to swap code: the reference stays `…@sha256:…`, so a mirror serving different bytes fails the
	// pull instead of running something else. It is the digest that is the trust anchor, not the host.
	//
	// Empty means no rewriting, which is the default. A catalog entry can of course name any registry
	// directly — the catalog is data — and this exists so that retargeting twelve descriptors is one
	// flag rather than a fork.
	RegistryMirror string
	// ImagePullSecrets are put on the job's ServiceAccount, so every pod it runs inherits them.
	//
	// On the ServiceAccount rather than on each pod spec because that is where Kubernetes looks them up
	// for you, and because it keeps the pod template about the job. Not needed at all on EKS with a node
	// IAM role, where the kubelet authenticates to ECR without a Secret — which is the arrangement to
	// prefer, since it leaves no long-lived credential in the cluster to rotate.
	//
	// krow does not create these Secrets and never reads them: they are the operator's, named here and
	// nothing more. A pull credential is not a job credential, so it deliberately does not go through
	// the library.
	ImagePullSecrets []string
}

// mirrored rewrites the registry host of a digest-pinned reference.
//
// Splits on the first "/" and only when that first element looks like a registry — it contains a "." or a
// ":" or is exactly "localhost". Without that test, `library/python@sha256:…` would have "library" taken
// for a host and replaced, which is precisely the Docker Hub short form this is most likely to meet.
//
// A reference with no host at all gets the mirror prefixed, because that form means Docker Hub implicitly
// and the whole point is to stop going there.
func (b *Builder) mirrored(ref string) string {
	if b.RegistryMirror == "" || ref == "" {
		return ref
	}
	mirror := strings.TrimSuffix(b.RegistryMirror, "/")
	first, rest, found := strings.Cut(ref, "/")
	if !found || !looksLikeRegistry(first) {
		return mirror + "/" + ref
	}
	return mirror + "/" + rest
}

// looksLikeRegistry applies Docker's own rule for telling a registry host from the first path element.
func looksLikeRegistry(s string) bool {
	return strings.Contains(s, ".") || strings.Contains(s, ":") || s == "localhost"
}

// buildContext is the per-call state the two Build methods share.
//
// A value threaded through the call rather than a field on Builder: a field would
// make Builder non-reentrant, and the apply path is an HTTP handler that will
// eventually be called concurrently. Cheap insurance against a bug that would only
// ever show up under load.
type buildContext struct {
	podAnnotations map[string]string
}

var _ port.ManifestBuilder = (*Builder)(nil)

// New returns a Builder with the conventional defaults. An empty gitImage means
// DefaultGitImage.
func New(gitImage string) *Builder {
	return &Builder{
		GitImage:     gitImage,
		DNSNamespace: "kube-system",
		DNSPodLabel:  map[string]string{"k8s-app": "kube-dns"},
	}
}

// BuildScheduled emits one CronJob plus its prerequisites.
//
// One CronJob, applied once. krow never creates a Job on a schedule tick: doing so
// would make the product the scheduler, and a scheduler that stops when the web UI
// crashes is not a scheduler.
func (b *Builder) BuildScheduled(ctx context.Context, in port.BuildInput) (port.Manifests, error) {
	if in.Definition.Spec.Schedule == nil {
		return port.Manifests{}, fmt.Errorf(
			"build scheduled manifests for %s: the definition has no schedule",
			in.Definition.Name)
	}
	m, pod, bc, err := b.common(ctx, in, string(triggerScheduled))
	if err != nil {
		return port.Manifests{}, err
	}
	sc := in.Definition.Spec.Schedule

	m.CronJob = &batchv1.CronJob{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "CronJob"},
		ObjectMeta: b.objectMeta(in, b.namePrefix(in), "krow-job", true),
		Spec: batchv1.CronJobSpec{
			Schedule:                   sc.Cron,
			TimeZone:                   optional(sc.TimeZone),
			ConcurrencyPolicy:          batchv1.ConcurrencyPolicy(sc.ConcurrencyPolicy),
			StartingDeadlineSeconds:    sc.StartingDeadlineSeconds,
			SuccessfulJobsHistoryLimit: sc.SuccessfulJobsHistoryLimit,
			FailedJobsHistoryLimit:     sc.FailedJobsHistoryLimit,
			// The only off switch, and it is enforced by kube-controller-manager
			// rather than by krow — so a suspended definition stays suspended even if
			// the product is down.
			Suspend:     &in.Definition.Spec.Suspend,
			JobTemplate: b.jobTemplate(in, pod, bc),
		},
	}
	yaml, err := renderYAML(m)
	if err != nil {
		return port.Manifests{}, fmt.Errorf("render manifests for %s: %w", in.Definition.Name, err)
	}
	m.YAML = yaml
	return m, nil
}

// BuildOnDemand emits one standalone Job for an immediate run.
//
// A full Job built from the same input, not a copy of the CronJob's template: a
// manual run carries the parameter values the user just typed, which a scheduled
// occurrence cannot.
func (b *Builder) BuildOnDemand(ctx context.Context, in port.BuildInput) (port.Manifests, error) {
	if in.RunID == "" {
		return port.Manifests{}, fmt.Errorf(
			"build on-demand manifests for %s: a RunID is required to name the Job",
			in.Definition.Name)
	}
	m, pod, bc, err := b.common(ctx, in, string(triggerManual))
	if err != nil {
		return port.Manifests{}, err
	}

	name := fmt.Sprintf("%s-%s", b.namePrefix(in), strings.ToLower(in.RunID))
	tmpl := b.jobTemplate(in, pod, bc)
	m.Job = &batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: b.objectMeta(in, name, "krow-job", true),
		Spec:       tmpl.Spec,
	}
	yaml, err := renderYAML(m)
	if err != nil {
		return port.Manifests{}, fmt.Errorf("render manifests for %s: %w", in.Definition.Name, err)
	}
	m.YAML = yaml
	return m, nil
}

type trigger string

const (
	triggerScheduled trigger = "scheduled"
	triggerManual    trigger = "manual"
)

// common builds everything both paths share: the ConfigMaps, the NetworkPolicy and
// the pod spec.
func (b *Builder) common(ctx context.Context, in port.BuildInput, trig string) (port.Manifests, corev1.PodSpec, buildContext, error) {
	spec := in.Definition.Spec
	var bc buildContext
	if err := b.check(in); err != nil {
		return port.Manifests{}, corev1.PodSpec{}, bc, err
	}

	hash, err := model.SpecHash(spec)
	if err != nil {
		return port.Manifests{}, corev1.PodSpec{}, bc,
			fmt.Errorf("hash spec of %s: %w", in.Definition.Name, err)
	}
	m := port.Manifests{SpecHash: hash, Namespace: in.Definition.Namespace}
	prefix := b.namePrefix(in)
	labels := b.labels(in)

	// 1. The code. Snippet, git clone, or nothing at all.
	plan, err := b.deliveryFor(spec.Code.Kind).Plan(ctx, port.CodePlanInput{
		Definition: in.Definition,
		Runtime:    in.Runtime,
		NamePrefix: prefix,
		Labels:     labels,
		// Passed beside the definition and never merged into it, which is the whole reason this
		// field exists rather than the caller rewriting spec.Code.Git.Revision: the hash above is
		// taken from spec, so a revision written into the spec would change the hash for one run and
		// present as drift on the next comparison. Same rule as an option overridden at launch —
		// a one-off run must not read as an edit.
		Revision: in.Revision,
	})
	if err != nil {
		return port.Manifests{}, corev1.PodSpec{}, bc, err
	}
	m.ConfigMaps = append(m.ConfigMaps, plan.Objects...)

	// 2. Parameters and non-secret env, as one immutable ConfigMap consumed with
	// envFrom. Content-addressed for the same reason as the code: for a scheduled
	// definition the values are frozen at save time, and a frozen value that can
	// change in place is not frozen.
	//
	// Note what is NOT in it: no secret values. Anyone with get on configmaps in the
	// namespace can read this, which is exactly why SecretRefs is a separate
	// mechanism producing secretKeyRef and secret volumes.
	envData := b.envData(in)
	var envConfigMap string
	if len(envData) > 0 {
		envConfigMap = fmt.Sprintf("krow-params-%s-%s", in.Definition.Name, model.ContentHash(mapFingerprint(envData))[:8])
		m.ConfigMaps = append(m.ConfigMaps, port.ConfigMapObject{
			Name:      envConfigMap,
			Data:      envData,
			Immutable: true,
			Labels:    withName(labels, "krow-params"),
		})
	}

	// 2b. The inventory, as its own immutable, content-addressed ConfigMap. Not folded into the
	// params ConfigMap: that one is consumed with envFrom and this one is a file, and a scheduled
	// definition needs the same freeze — the CronJob mounts this exact content until the next save.
	var invConfigMap string
	if in.Inventory != nil {
		// Two files in one ConfigMap: the host list, and the host keys that verify the machines in
		// it. One object because they are one fact — a host added to the list without a key for it
		// is a play that fails against that host — and mounting them from a single volume is what
		// makes "these keys are for these hosts" true of what actually lands in the pod.
		//
		// The known_hosts is **not** a Secret and putting it here is the change of 2026-08-10. A
		// host key is public by construction: every client is handed one on connect. Keeping it in
		// a Secret bought nothing and cost the only thing that mattered — krow never reads a Secret
		// back, so no screen could say the file was keyed on the wrong name, which is exactly how
		// this failed twice. See model.Inventory.
		// HostFile and its name: a repository-sourced inventory mounts the file its sync read, under a
		// .yml name when it is YAML, which Ansible's yaml plugin needs and its ini plugin would refuse.
		data := map[string]string{in.Inventory.InventoryFileName(): in.Inventory.HostFile()}
		if in.Inventory.KnownHosts != "" {
			data[model.KnownHostsKey] = in.Inventory.KnownHosts
		}
		// Content-addressed over both files, so changing either produces a new immutable object
		// rather than an update the apiserver refuses.
		invConfigMap = fmt.Sprintf("krow-inventory-%s-%s",
			in.Definition.Name, model.ContentHash(mapFingerprint(data))[:8])
		m.ConfigMaps = append(m.ConfigMaps, port.ConfigMapObject{
			Name:      invConfigMap,
			Data:      data,
			Immutable: true,
			Labels:    withName(labels, "krow-inventory"),
		})
	}

	// 3. The pod.
	pod, err := b.podSpec(in, plan, envConfigMap, invConfigMap)
	if err != nil {
		return port.Manifests{}, corev1.PodSpec{}, bc, err
	}

	// 4. The job's identity. Distinct from krow's own ServiceAccount and holding no
	// RoleBinding: a batch job needs no API access, and the emitter has no RBAC verbs
	// with which to grant it any even if it wanted to.
	m.ServiceAccount = &corev1.ServiceAccount{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      spec.ServiceAccountName,
			Namespace: in.Definition.Namespace,
			Labels:    labels,
		},
		AutomountServiceAccountToken: new(false),
		ImagePullSecrets:             b.pullSecretRefs(),
	}

	// 5. The policy, when this instance emits them. Nil is a supported and *default* state — see
	//    Builder.NetworkPolicies, and note that the applier and the renderer both skip a nil one.
	m.NetworkPolicy = b.networkPolicy(in, prefix, labels, hash)

	// The trigger and the parameter values go on the pod template as annotations.
	// The parameters are duplicated from the ConfigMap deliberately: the archive
	// watcher is independent and must be able to record what an occurrence ran with
	// by reading the pod alone — without resolving a ConfigMap that may already have
	// been garbage-collected, and without consulting krow's database.
	params, err := encodeParameters(in.Parameters)
	if err != nil {
		return port.Manifests{}, corev1.PodSpec{}, bc,
			fmt.Errorf("encode parameters of %s: %w", in.Definition.Name, err)
	}
	bc.podAnnotations = map[string]string{
		AnnotationSpecHash:   hash,
		AnnotationGeneration: fmt.Sprintf("%d", in.Definition.Generation),
		AnnotationTrigger:    trig,
		// On the pod as well as on the workload, and for the same reason the parameters are: the
		// archiving watcher reads the pod alone. It needs the runtime name to know *how to read the
		// output* — which runtime prints a per-host summary and in what shape — and resolving the
		// CronJob to find out would make archiving depend on an object that may already be gone.
		AnnotationRuntime: runtimeLabel(in),
	}
	if params != "" {
		bc.podAnnotations[AnnotationParameters] = params
	}
	opts, err := encodeParameters(optionAnnotation(in.Options))
	if err != nil {
		return port.Manifests{}, corev1.PodSpec{}, bc,
			fmt.Errorf("encode options of %s: %w", in.Definition.Name, err)
	}
	if opts != "" {
		bc.podAnnotations[AnnotationOptions] = opts
	}
	// The commit that actually ran, when it was not the definition's own.
	//
	// This is the counterpart of keeping the override out of the spec hash. The hash says what the
	// definition is and correctly does not move for one delivery — which leaves "which commit did this
	// run build?" answerable by nothing at all, and that is the first question anybody asks of a
	// pipeline. Written only when it differs, so a run on the pinned revision carries no annotation
	// claiming a revision was overridden.
	if in.Revision != "" {
		bc.podAnnotations[AnnotationRevision] = in.Revision
	}
	if in.LaunchedBy != "" {
		bc.podAnnotations[AnnotationLaunchedBy] = in.LaunchedBy
	}
	return m, pod, bc, nil
}

// check rejects inputs the builder cannot render. It is deliberately paranoid: this
// runs after Validate, so anything it catches is a bug in the caller rather than in
// the user's input, and a clear error beats a manifest that fails at apply time.
func (b *Builder) check(in port.BuildInput) error {
	spec := in.Definition.Spec
	switch {
	case in.Definition.Name == "":
		return fmt.Errorf("build manifests: the definition has no name")
	case in.Definition.Namespace == "":
		return fmt.Errorf("build manifests for %s: no namespace", in.Definition.Name)
	case in.MainImage.Reference == "":
		return fmt.Errorf("build manifests for %s: the main image was not resolved", in.Definition.Name)
	case spec.InventoryRef != "" && len(spec.Command) == 0 && !in.Runtime.Spec.SupportsInventory():
		// The UI refuses this with the catalog in hand; reaching it here is a caller bug, and the
		// alternative is a mounted file nothing reads — configuration that silently does nothing.
		return fmt.Errorf("build manifests for %s: an inventory is declared but runtime %q does not "+
			"take one (no inventory contribution in its descriptor)",
			in.Definition.Name, in.Runtime.Metadata.Name)
	case !strings.Contains(in.MainImage.Reference, "@sha256:"):
		// The emitter writes repository@digest or nothing. A tag here would mean the
		// archive records a digest nobody chose.
		return fmt.Errorf("build manifests for %s: main image %q is not digest-pinned",
			in.Definition.Name, in.MainImage.Reference)
	}
	if spec.Dependencies.Manager != model.DependencyManagerNone {
		if in.Runtime.Spec.Dependencies.Manager == model.DependencyManagerNone {
			return fmt.Errorf(
				"build manifests for %s: the definition declares %s dependencies but runtime %s has no package manager",
				in.Definition.Name, spec.Dependencies.Manager, in.Runtime.Metadata.Name)
		}
		if in.DepsImage.Reference == "" {
			return fmt.Errorf("build manifests for %s: the dependency image was not resolved",
				in.Definition.Name)
		}
	}
	if spec.Code.Kind == model.CodeSourceGit && b.gitImage() == "" {
		return fmt.Errorf("build manifests for %s: a git source needs a clone image, none is configured",
			in.Definition.Name)
	}
	return checkContributions(in)
}

func (b *Builder) namePrefix(in port.BuildInput) string {
	return model.EmittedNamePrefix + in.Definition.Name
}

func (b *Builder) labels(in port.BuildInput) map[string]string {
	out := map[string]string{
		LabelManagedBy:    ManagedByValue,
		LabelDefinition:   in.Definition.Name,
		LabelDefinitionID: in.Definition.UID,
	}
	// The owning organisation, when there is one. Only when: a label with an empty value is legal in
	// Kubernetes and would be a claim that the object belongs to an organisation named "", which is
	// precisely the invisible-row state migration 0007 exists to have ended. Omitting it keeps
	// "unowned" and "owned by nobody" the same absence rather than two spellings of it.
	//
	// The value is the organisation's id and not its display name, because a rename must not change
	// the objects already in the cluster: a label that moved with a name would silently detach a
	// team's whole footprint from the selector everybody had bookmarked.
	if org := in.Definition.Organisation; org != "" {
		out[model.LabelOrganisation] = org
	}
	return out
}

func withName(labels map[string]string, name string) map[string]string {
	out := make(map[string]string, len(labels)+1)
	maps.Copy(out, labels)
	out[LabelName] = name
	return out
}

func (b *Builder) objectMeta(in port.BuildInput, name, appName string, annotate bool) metav1.ObjectMeta {
	meta := metav1.ObjectMeta{
		Name:      name,
		Namespace: in.Definition.Namespace,
		Labels:    withName(b.labels(in), appName),
	}
	if annotate {
		hash, _ := model.SpecHash(in.Definition.Spec)
		meta.Annotations = map[string]string{
			AnnotationSpecHash:    hash,
			AnnotationGeneration:  fmt.Sprintf("%d", in.Definition.Generation),
			AnnotationRuntime:     runtimeLabel(in),
			AnnotationArgoCompare: "IgnoreExtraneous",
		}
	}
	return meta
}

func runtimeLabel(in port.BuildInput) string {
	if in.Definition.Spec.Runtime.Kind == model.RuntimeCatalog {
		return in.Definition.Spec.Runtime.Ref
	}
	return "custom-image"
}

// envData assembles the parameter and env ConfigMap contents.
//
// Sorted, because a map iteration order that varies would produce a different
// content hash on every build and therefore a new ConfigMap and a new CronJob
// revision for an unchanged definition.
func (b *Builder) envData(in port.BuildInput) map[string]string {
	out := map[string]string{}
	mapping := in.Runtime.Spec.Parameters
	if mapping.Style == model.ParameterStyleEnv || mapping.Style == "" {
		for name, value := range in.Parameters {
			out[mapping.EnvPrefix+strings.ToUpper(strings.ReplaceAll(name, "-", "_"))] = value
		}
	}
	for _, e := range in.Definition.Spec.Env {
		out[e.Name] = e.Value
	}
	return out
}

// mapFingerprint is a stable string for content addressing. Sorted keys, and a
// length prefix on each part so {"a":"bc"} and {"ab":"c"} cannot collide.
func mapFingerprint(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var sb strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&sb, "%d:%s=%d:%s;", len(k), k, len(m[k]), m[k])
	}
	return sb.String()
}

func (b *Builder) jobTemplate(in port.BuildInput, pod corev1.PodSpec, bc buildContext) batchv1.JobTemplateSpec {
	spec := in.Definition.Spec
	labels := b.labels(in)
	return batchv1.JobTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            spec.Execution.BackoffLimit,
			ActiveDeadlineSeconds:   spec.Execution.ActiveDeadlineSeconds,
			TTLSecondsAfterFinished: spec.Execution.TTLSecondsAfterFinished,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      withName(labels, "krow-job"),
					Annotations: bc.podAnnotations,
				},
				Spec: pod,
			},
		},
	}
}

func (b *Builder) podSpec(in port.BuildInput, plan port.CodePlan, envConfigMap, invConfigMap string) (corev1.PodSpec, error) {
	spec := in.Definition.Spec
	rt := in.Runtime.Spec

	// The descriptor's conditional declarations, rendered once and threaded: argv position and env
	// order are golden-file surface, so they are assembled in one place rather than gathered from
	// two functions that would each have their own idea of the order.
	inventoryPath, knownHostsPath := "", ""
	if invConfigMap != "" {
		inventoryPath = InventoryMountDir + "/" + in.Inventory.InventoryFileName()
		// Only when there is one. An inventory registered but never scanned mounts a ConfigMap with
		// one key, so a path here would name a file that does not exist — and ssh answers a missing
		// UserKnownHostsFile by failing every host, which is indistinguishable from the bug this
		// object was created to end. Empty means the descriptor renders no host key wiring, and the
		// screen is where somebody is told to scan.
		if in.Inventory != nil && in.Inventory.KnownHosts != "" {
			knownHostsPath = InventoryMountDir + "/" + model.KnownHostsKey
		}
	}
	contrib, err := b.contribute(in, inventoryPath, knownHostsPath)
	if err != nil {
		return corev1.PodSpec{}, err
	}

	main, err := b.mainContainer(in, plan, envConfigMap, invConfigMap, contrib)
	if err != nil {
		return corev1.PodSpec{}, err
	}
	var volumes []corev1.Volume

	initContainers := append([]corev1.Container{}, plan.InitContainers...)
	if spec.Dependencies.Manager != model.DependencyManagerNone {
		deps, depVolumes := b.depsContainer(in)
		// Dependencies install after the clone: a requirements list may come from the
		// repository the clone just fetched.
		initContainers = append(initContainers, deps)
		volumes = append(volumes, depVolumes...)
	}

	volumes = append(volumes, plan.Volumes...)
	volumes = append(volumes, b.writableVolumes(in)...)
	volumes = append(volumes, b.secretVolumes(in)...)
	volumes = append(volumes, contrib.Volumes...)
	if invConfigMap != "" {
		volumes = append(volumes, corev1.Volume{
			Name: volumeInventory,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: invConfigMap},
				},
			},
		})
	}

	pod := corev1.PodSpec{
		// Never OnFailure. See the package comment.
		RestartPolicy:      corev1.RestartPolicyNever,
		ServiceAccountName: spec.ServiceAccountName,
		// A batch job needs no API access; a projected token is only something to
		// steal.
		AutomountServiceAccountToken: new(false),
		SecurityContext:              b.podSecurityContext(rt.Security),
		InitContainers:               initContainers,
		Containers:                   []corev1.Container{main},
		Volumes:                      dedupeVolumes(volumes),
	}
	applyPlacement(&pod, spec.Placement)
	return pod, nil
}

func (b *Builder) podSecurityContext(sec model.SecurityDefaults) *corev1.PodSecurityContext {
	out := &corev1.PodSecurityContext{
		RunAsNonRoot:   new(true),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	// The runtime may choose which non-root user; it may not choose to be root.
	// Validate on the catalog loader refuses 0, and this is the second line.
	if sec.RunAsUser != nil && *sec.RunAsUser != 0 {
		out.RunAsUser = sec.RunAsUser
	}
	if sec.RunAsGroup != nil && *sec.RunAsGroup != 0 {
		out.RunAsGroup = sec.RunAsGroup
	}
	if sec.FSGroup != nil && *sec.FSGroup != 0 {
		out.FSGroup = sec.FSGroup
	}
	return out
}

// containerSecurityContext is the same for every container the emitter produces —
// main, deps and clone alike. There is no parameter, because there is no case where
// one of them should be laxer than the others.
func containerSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: new(false),
		ReadOnlyRootFilesystem:   new(true),
		RunAsNonRoot:             new(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

func (b *Builder) mainContainer(in port.BuildInput, plan port.CodePlan, envConfigMap, invConfigMap string,
	contrib contributed) (corev1.Container, error) {
	spec := in.Definition.Spec
	rt := in.Runtime.Spec

	command, args, err := b.commandFor(in, plan, contrib)
	if err != nil {
		return corev1.Container{}, err
	}

	workingDir := firstNonEmpty(plan.WorkingDir, rt.WorkingDir)
	c := corev1.Container{
		Name:            ContainerMain,
		Image:           b.mirrored(in.MainImage.Reference),
		Command:         command,
		Args:            args,
		WorkingDir:      workingDir,
		SecurityContext: containerSecurityContext(),
	}

	res, err := resources(spec.Resources)
	if err != nil {
		return corev1.Container{}, fmt.Errorf("resources of %s: %w", in.Definition.Name, err)
	}
	c.Resources = res

	if envConfigMap != "" {
		c.EnvFrom = []corev1.EnvFromSource{{
			ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: envConfigMap},
			},
		}}
	}

	// Runtime env first, then dependency injection, then secret refs.
	//
	// Nothing dedupes here, deliberately. Kubernetes merges an env list by name, so a
	// repeated key is a refused apply rather than a last-wins — and dropping one of two
	// declared values to avoid that would be the emitter guessing which the author meant.
	// Each source is checked where it is authored, which is the same layering as everywhere
	// else here: catalog.validate rejects a descriptor whose spec.env and injectEnv overlap,
	// model.Validate claims every name a definition introduces across its own parameters and
	// secret refs, and ui.checkSecretEnvNames catches the pair neither can see on its own —
	// a secret ref taking a variable the chosen runtime already sets — because it is the only
	// layer holding the definition and the catalog at once.
	c.Env = append(c.Env, toEnvVars(rt.Env)...)
	if spec.Dependencies.Manager != model.DependencyManagerNone {
		c.Env = append(c.Env, toEnvVars(in.Runtime.Spec.Dependencies.InjectEnv)...)
	}
	// The contributions' env, which is where a bound credential's remote user comes from — a
	// secretKeyRef, so the value never passes through krow. catalog.validateContributions is what
	// keeps these from colliding with the two lists above.
	c.Env = append(c.Env, contrib.Env...)
	for _, ref := range spec.SecretRefs {
		if ref.Target != model.SecretTargetEnv {
			continue
		}
		// krow writes the pointer; the kubelet resolves it. The value never passes
		// through the product.
		c.Env = append(c.Env, corev1.EnvVar{
			Name: ref.EnvName,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: ref.SecretName},
					Key:                  ref.Key,
				},
			},
		})
	}

	c.VolumeMounts = append(c.VolumeMounts, plan.VolumeMounts...)
	if invConfigMap != "" {
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{
			Name: volumeInventory, MountPath: InventoryMountDir, ReadOnly: true,
		})
	}
	c.VolumeMounts = append(c.VolumeMounts, contrib.Mounts...)
	if spec.Dependencies.Manager != model.DependencyManagerNone {
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{
			Name:      volumeDeps,
			MountPath: in.Runtime.Spec.Dependencies.TargetDir,
			ReadOnly:  true,
		})
	}
	// One mount per directory, not per reference: see secretFileMounts for why the
	// per-reference shape produced a pod the apiserver refused.
	dirs, _ := secretFileMounts(spec)
	for _, dir := range dirs {
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{
			Name:      secretVolumeName(dir),
			MountPath: dir,
			ReadOnly:  true,
		})
	}
	// readOnlyRootFilesystem is on, so anything the runtime writes to needs an
	// emptyDir. The catalog declares them; the emitter does not guess.
	for _, dir := range writableDirs(in) {
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{
			Name:      writableVolumeName(dir),
			MountPath: dir,
		})
	}
	if workingDir != "" && !isUnder(workingDir, plan.CodePath) && !hasMount(c.VolumeMounts, workingDir) {
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{
			Name:      volumeWorkspace,
			MountPath: workingDir,
		})
	}
	return c, nil
}

// commandFor resolves the argv. Exec form only, always: krow never builds a shell
// string, so a parameter value can never become a shell token.
func (b *Builder) commandFor(in port.BuildInput, plan port.CodePlan, contrib contributed) ([]string, []string, error) {
	spec := in.Definition.Spec
	rt := in.Runtime.Spec

	// An explicit command on the definition wins over the runtime's template. It is
	// mandatory for in-image code, where there is no file to point at.
	if len(spec.Command) > 0 {
		return spec.Command, spec.Args, nil
	}
	if spec.Code.Kind == model.CodeSourceInImage {
		if len(rt.Command) == 0 {
			return nil, nil, fmt.Errorf(
				"definition %s runs code already in the image but neither it nor runtime %s declares a command",
				in.Definition.Name, in.Runtime.Metadata.Name)
		}
		return rt.Command, spec.Args, nil
	}

	vars := model.TemplateVars{
		CodePath:   plan.CodePath,
		CodeDir:    rt.CodeMountPath,
		WorkingDir: firstNonEmpty(plan.WorkingDir, rt.WorkingDir),
		DepsDir:    rt.Dependencies.TargetDir,
		CacheDir:   rt.Dependencies.CacheDir,
	}
	args, err := renderAll(rt.ArgsTemplate, vars)
	if err != nil {
		return nil, nil, fmt.Errorf("render argsTemplate of runtime %s: %w",
			in.Runtime.Metadata.Name, err)
	}
	// The descriptor's contributions come first: the inventory flag, the credential flags, the
	// options. Before the code path, because ansible-playbook reads its options before the playbook
	// either way and a fixed position keeps the goldens a readable diff.
	args = append(append([]string{}, contrib.Args...), args...)
	// Parameters as argv, for runtimes that ask for it (ansible-playbook -e, and
	// friends). One argv element per parameter, rendered individually.
	if rt.Parameters.Style == model.ParameterStyleArgs && rt.Parameters.ArgTemplate != "" {
		// The declared type of each parameter, for {{ .JSON }}. A value with no declaration — a
		// parameter removed since the CronJob was frozen — is a string, as everything was before.
		types := make(map[string]model.ParameterType, len(spec.Parameters))
		for _, p := range spec.Parameters {
			types[p.Name] = p.Type
		}
		for _, name := range sortedKeys(in.Parameters) {
			one, err := render(rt.Parameters.ArgTemplate, model.TemplateVars{
				Name: name, Value: in.Parameters[name],
				JSON: model.ParameterJSON(types[name], name, in.Parameters[name]),
			})
			if err != nil {
				return nil, nil, fmt.Errorf("render argTemplate of runtime %s: %w",
					in.Runtime.Metadata.Name, err)
			}
			args = append(args, one)
		}
	}
	return rt.Command, append(args, spec.Args...), nil
}

// depsContainer installs the declared requirements.
//
// Each requirement is its own argv element. Joining them into a string is how a
// version specifier becomes a shell token, and krow never assembles a shell string.
func (b *Builder) depsContainer(in port.BuildInput) (corev1.Container, []corev1.Volume) {
	spec := in.Definition.Spec
	dep := in.Runtime.Spec.Dependencies

	vars := model.TemplateVars{
		CodePath:   "",
		CodeDir:    in.Runtime.Spec.CodeMountPath,
		WorkingDir: in.Runtime.Spec.WorkingDir,
		DepsDir:    dep.TargetDir,
		CacheDir:   dep.CacheDir,
	}
	command, err := renderAll(dep.InstallCommand, vars)
	if err != nil {
		// The catalog loader validates the templates, so this cannot fire for a
		// descriptor that loaded. Falling back to the unrendered command would emit a
		// container that installs into a literal "{{ .DepsDir }}"; failing loudly at
		// the template is the lesser evil, and check() already rejected the input.
		command = dep.InstallCommand
	}

	c := corev1.Container{
		Name:            ContainerDeps,
		Image:           b.mirrored(in.DepsImage.Reference),
		Command:         command,
		Args:            spec.Dependencies.Requirements,
		SecurityContext: containerSecurityContext(),
		Env: []corev1.EnvVar{
			// readOnlyRootFilesystem is on, so the package manager needs a writable
			// TMPDIR that is not /var/tmp.
			{Name: "TMPDIR", Value: "/tmp"},
			// And a writable HOME. The pod runs as a UID with no passwd entry, so HOME is "/",
			// and every manager that keeps per-user state under $HOME then warns or fails
			// against the read-only root — pip's is "The directory '/.cache/pip' is not owned
			// or is not writable", printed on every install. /tmp makes that state ephemeral
			// per run, which is exactly what it should be; the durable cache is the CacheClaim
			// below, opted into per definition.
			{Name: "HOME", Value: "/tmp"},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: volumeDeps, MountPath: dep.TargetDir},
			{Name: writableVolumeName("/tmp"), MountPath: "/tmp"},
		},
		// Deliberately not the definition's resources: installing packages is a
		// different workload from running them, and inheriting a 4Gi limit for a pip
		// install wastes a scheduling slot.
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("512Mi"),
			},
		},
	}

	var volumes []corev1.Volume
	claim := spec.Dependencies.CacheClaim
	// dep.CacheDir is still the gate, and it is what makes a runtime with no cache honest: ansible
	// declares none, because ansible-galaxy has no download cache to point at, and mounting a volume
	// nothing writes to would be a cache in name only.
	if claim != "" && dep.CacheDir != "" {
		cacheRoot, _ := splitPath(dep.CacheDir)
		c.Env = append(c.Env, cacheEnv(spec.Dependencies.Manager, dep.CacheDir)...)
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{
			Name: volumeDepsCache, MountPath: cacheRoot,
		})
		volumes = append(volumes, corev1.Volume{
			Name: volumeDepsCache,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: claim,
				},
			},
		})
	}
	return c, volumes
}

// cacheEnv points each package manager at the mounted cache. Per-manager because
// there is no common variable, and guessing one would produce a cache that silently
// does nothing.
func cacheEnv(manager model.DependencyManager, dir string) []corev1.EnvVar {
	switch manager {
	case model.DependencyManagerPip:
		return []corev1.EnvVar{{Name: "PIP_CACHE_DIR", Value: dir}}
	case model.DependencyManagerNpm:
		return []corev1.EnvVar{{Name: "NPM_CONFIG_CACHE", Value: dir}}
	case model.DependencyManagerGo:
		return []corev1.EnvVar{{Name: "GOMODCACHE", Value: dir}}
	case model.DependencyManagerGem:
		return []corev1.EnvVar{{Name: "GEM_SPEC_CACHE", Value: dir}}
	default:
		return nil
	}
}

func writableDirs(in port.BuildInput) []string {
	dirs := append([]string{}, in.Runtime.Spec.Security.WritableDirs...)
	if !contains(dirs, "/tmp") {
		// Every runtime needs it, and a catalog entry that forgets to say so should
		// not produce a job that dies on its first temporary file.
		dirs = append(dirs, "/tmp")
	}
	slices.Sort(dirs)
	return dirs
}

func (b *Builder) writableVolumes(in port.BuildInput) []corev1.Volume {
	var out []corev1.Volume
	for _, dir := range writableDirs(in) {
		out = append(out, corev1.Volume{
			Name: writableVolumeName(dir),
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: sizeLimitFor(dir)},
			},
		})
	}
	if in.Definition.Spec.Dependencies.Manager != model.DependencyManagerNone {
		out = append(out, corev1.Volume{
			Name: volumeDeps,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: quantity("512Mi")},
			},
		})
	}
	wd := firstNonEmpty(in.Runtime.Spec.WorkingDir)
	if wd != "" {
		out = append(out, corev1.Volume{
			Name: volumeWorkspace,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: quantity("256Mi")},
			},
		})
	}
	return out
}

// sizeLimitFor bounds every emptyDir. Unbounded emptyDir is node disk a job can fill
// until the kubelet starts evicting other people's pods.
func sizeLimitFor(dir string) *resource.Quantity {
	if dir == "/tmp" {
		return quantity("64Mi")
	}
	return quantity("128Mi")
}

func writableVolumeName(dir string) string {
	if dir == "/tmp" {
		return volumeTmp
	}
	trimmed := strings.Trim(strings.ReplaceAll(dir, "/", "-"), "-")
	return "w-" + trimmed
}

// secretFileMounts groups the file-target secret references by the directory they land
// in, preserving declaration order.
//
// The grouping is the fix for a manifest the apiserver refuses. A volume can project
// from one Secret only, so the obvious shape — one Secret volume per reference — needs
// one volumeMount per reference, and two references whose paths share a directory
// (/etc/creds/token and /etc/creds/key, say) then produce two mounts on the same
// mountPath. That is invalid, and it was invalid at apply time rather than at save time:
// the form accepted it, the definition stored, and the error arrived from the apiserver
// naming a duplicate mount path the user never typed.
//
// One projected volume per directory instead, with one Secret source per reference. A
// projected volume is the only construct that can gather keys from several Secrets into
// one directory, which is exactly what "two credentials, one directory" asks for.
func secretFileMounts(spec model.DefinitionSpec) (dirs []string, byDir map[string][]model.SecretRef) {
	byDir = map[string][]model.SecretRef{}
	for _, ref := range spec.SecretRefs {
		if ref.Target != model.SecretTargetFile {
			continue
		}
		dir, _ := splitPath(ref.MountPath)
		if _, seen := byDir[dir]; !seen {
			dirs = append(dirs, dir)
		}
		byDir[dir] = append(byDir[dir], ref)
	}
	return dirs, byDir
}

// secretVolumeName derives a volume name from the directory rather than from the
// reference, because the volume is now shared by every reference mounting there.
//
// Hashed rather than slugified: a mount path can be long enough to blow the 63-character
// volume-name budget, and two different paths that slugify to the same name would
// silently share a volume. Eight hex characters of the path, plus a readable tail, keeps
// kubectl output legible without risking either.
func secretVolumeName(dir string) string {
	slug := strings.Trim(strings.ReplaceAll(dir, "/", "-"), "-")
	if slug == "" {
		slug = "root"
	}
	if len(slug) > 24 {
		slug = slug[len(slug)-24:]
		slug = strings.TrimPrefix(slug, "-")
	}
	return volumeSecret + slug + "-" + model.ContentHash(dir)[:8]
}

func (b *Builder) secretVolumes(in port.BuildInput) []corev1.Volume {
	dirs, byDir := secretFileMounts(in.Definition.Spec)
	out := make([]corev1.Volume, 0, len(dirs))
	for _, dir := range dirs {
		var sources []corev1.VolumeProjection
		for _, ref := range byDir[dir] {
			_, file := splitPath(ref.MountPath)
			sources = append(sources, corev1.VolumeProjection{
				Secret: &corev1.SecretProjection{
					LocalObjectReference: corev1.LocalObjectReference{Name: ref.SecretName},
					// Project exactly the one key at exactly the one path. Without Items
					// the whole Secret lands in the directory, which leaks every other key
					// in it into the job.
					Items: []corev1.KeyToPath{{Key: ref.Key, Path: file}},
				},
			})
		}
		out = append(out, corev1.Volume{
			Name: secretVolumeName(dir),
			VolumeSource: corev1.VolumeSource{
				Projected: &corev1.ProjectedVolumeSource{
					DefaultMode: new(modeSecret),
					Sources:     sources,
				},
			},
		})
	}
	return out
}

// networkPolicy emits the restrictive default, or nothing when the instance does not emit policies.
//
// No ingress rules at all: nothing should ever connect *to* a batch job. Egress is
// whatever the definition asked for and no more.
//
// Returning nil is not a degraded path, it is the default one. See Builder.NetworkPolicies for the
// argument; what matters here is that nil travels cleanly — the applier and the renderer both skip
// a nil policy — so "off" means no object is created rather than an empty one applied.
func (b *Builder) networkPolicy(in port.BuildInput, prefix string, labels map[string]string, hash string) *networkingv1.NetworkPolicy {
	if !b.NetworkPolicies {
		return nil
	}
	spec := in.Definition.Spec
	np := &networkingv1.NetworkPolicy{
		TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      prefix,
			Namespace: in.Definition.Namespace,
			Labels:    labels,
			Annotations: map[string]string{
				AnnotationSpecHash:    hash,
				AnnotationArgoCompare: "IgnoreExtraneous",
			},
		},
		Spec: networkingv1.NetworkPolicySpec{
			// Selects this definition's pods by ID rather than by name, so a rename
			// cannot leave a policy selecting nothing.
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{LabelDefinitionID: in.Definition.UID},
			},
			PolicyTypes: []networkingv1.PolicyType{
				networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress,
			},
			Ingress: []networkingv1.NetworkPolicyIngressRule{},
		},
	}

	// DNS first, unconditionally — the floor every mode stands on, including a stored legacy
	// "deny-all" the spec has not been re-saved under. A pod that cannot resolve fails with errors
	// that blame everything but the policy ("Temporary failure in name resolution" reads as an
	// outage of the host being looked up), and port 53 to the cluster resolver discloses nothing.
	// Both protocols: resolvers fall back to TCP for large responses, and a UDP-only rule fails
	// intermittently — the worst kind of failure.
	np.Spec.Egress = append(np.Spec.Egress, networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"kubernetes.io/metadata.name": b.DNSNamespace},
			},
			PodSelector: &metav1.LabelSelector{MatchLabels: b.DNSPodLabel},
		}},
		Ports: []networkingv1.NetworkPolicyPort{
			{Protocol: protocol(corev1.ProtocolUDP), Port: port53()},
			{Protocol: protocol(corev1.ProtocolTCP), Port: port53()},
		},
	})

	// Declared packages open TCP 443 to public addresses, whatever the mode says. The install is a
	// network call to a public index — this product exposes no field for a private mirror — so a
	// policy that admits less than that describes a pod that cannot start, and the failure it
	// produces ("Network is unreachable", five retries deep in pip's output) blames the index. The
	// declaration is the opt-in: no packages, no port.
	//
	// It is the *pod* that gets the port, for the pod's whole life, and that is a Kubernetes
	// boundary rather than a choice: a NetworkPolicy selects pods, and no vanilla policy can give
	// an init container a different network than the container beside it. A job that must run
	// sealed can have it — bake the dependencies into a custom image, and declare nothing.
	//
	// Narrowing this to the index's own address was considered once the requirements became pinned
	// (READY_2_PROD §5) and **rejected**. NetworkPolicy cannot express a hostname, so it would mean
	// resolving pypi.org or galaxy.ansible.com at apply time and writing the answers as ipBlocks —
	// the inventory's mechanism, applied to a CDN. An inventory host is a machine with a stable
	// address; a package index is a set of anycast edges that rotate within hours. The policy would
	// go stale between two occurrences of the same CronJob and the failure would present as an
	// index outage, five retries deep in the installer's output, blaming the index. A rule that is
	// narrower and intermittently wrong is worse than one that is wide and honest.
	needsIndex := len(spec.Dependencies.Requirements) > 0

	switch spec.Network.EgressMode {
	case model.EgressAllow:
		// Subsumes 443; adding the narrow rule beside it would be noise.
		np.Spec.Egress = append(np.Spec.Egress, networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{{IPBlock: publicInternet()}},
		})
	default:
		if spec.Network.EgressMode == model.EgressHTTPS || needsIndex {
			// One port rather than "the internet": the reason a batch job needs egress is almost
			// always an index or an API over https, and a policy scoped to that keeps what is
			// granted proportionate to what was declared.
			np.Spec.Egress = append(np.Spec.Egress, networkingv1.NetworkPolicyEgressRule{
				To:    []networkingv1.NetworkPolicyPeer{{IPBlock: publicInternet()}},
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: protocol(corev1.ProtocolTCP), Port: port443()}},
			})
		}
	}

	// SSH to the declared inventory, whatever the mode says — including allow-all, whose wide rule
	// deliberately excludes the private ranges an edge fleet lives in. Same principle as the
	// package rule above: declaring the hosts is the opt-in, and a play cannot run against a host
	// its own pod cannot reach. One rule, port 22, exactly the resolved addresses.
	if len(in.InventoryAddrs) > 0 {
		rule := networkingv1.NetworkPolicyEgressRule{
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: protocol(corev1.ProtocolTCP), Port: port22()}},
		}
		for _, cidr := range in.InventoryAddrs {
			rule.To = append(rule.To, networkingv1.NetworkPolicyPeer{
				IPBlock: &networkingv1.IPBlock{CIDR: cidr},
			})
		}
		np.Spec.Egress = append(np.Spec.Egress, rule)
	}

	for _, cidr := range spec.Network.AllowCIDRs {
		rule := networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: cidr}}},
		}
		for _, p := range spec.Network.AllowPorts {
			rule.Ports = append(rule.Ports, networkingv1.NetworkPolicyPort{
				Protocol: protocol(corev1.Protocol(p.Protocol)),
				Port:     ptrIntStr(p.Port),
				EndPort:  p.EndPort,
			})
		}
		np.Spec.Egress = append(np.Spec.Egress, rule)
	}
	return np
}

// ---------------------------------------------------------------------------

func resources(r model.ResourceRequirements) (corev1.ResourceRequirements, error) {
	parse := func(field, value string) (resource.Quantity, error) {
		q, err := resource.ParseQuantity(value)
		if err != nil {
			return resource.Quantity{}, fmt.Errorf("%s: %q is not a valid quantity: %w", field, value, err)
		}
		return q, nil
	}
	cpuReq, err := parse("cpuRequest", r.CPURequest)
	if err != nil {
		return corev1.ResourceRequirements{}, err
	}
	cpuLim, err := parse("cpuLimit", r.CPULimit)
	if err != nil {
		return corev1.ResourceRequirements{}, err
	}
	memReq, err := parse("memoryRequest", r.MemoryRequest)
	if err != nil {
		return corev1.ResourceRequirements{}, err
	}
	memLim, err := parse("memoryLimit", r.MemoryLimit)
	if err != nil {
		return corev1.ResourceRequirements{}, err
	}
	// All four, always. A job without limits can take a node down; a job without
	// requests is a job the scheduler places badly.
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: cpuReq, corev1.ResourceMemory: memReq},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: cpuLim, corev1.ResourceMemory: memLim},
	}, nil
}

func toEnvVars(in []model.EnvVar) []corev1.EnvVar {
	out := make([]corev1.EnvVar, 0, len(in))
	for _, e := range in {
		out = append(out, corev1.EnvVar{Name: e.Name, Value: e.Value})
	}
	return out
}

// dedupeVolumes keeps the first of each name. Several contributors can ask for the
// same volume — the deps init container and the main container both want /tmp — and
// a duplicate name is rejected by the apiserver.
func dedupeVolumes(in []corev1.Volume) []corev1.Volume {
	seen := map[string]bool{}
	out := make([]corev1.Volume, 0, len(in))
	for _, v := range in {
		if seen[v.Name] {
			continue
		}
		seen[v.Name] = true
		out = append(out, v)
	}
	return out
}

func hasMount(mounts []corev1.VolumeMount, path string) bool {
	for _, m := range mounts {
		if m.MountPath == path {
			return true
		}
	}
	return false
}

func isUnder(dir, path string) bool {
	return path != "" && strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/")
}

// splitPath separates a file path into its directory and file name. Secret volumes
// mount a directory and project one key into it, so both halves are needed.
func splitPath(p string) (dir, file string) {
	i := strings.LastIndex(p, "/")
	if i < 0 {
		return "", p
	}
	if i == 0 {
		return "/", p[1:]
	}
	return p[:i], p[i+1:]
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func contains(haystack []string, needle string) bool {
	return slices.Contains(haystack, needle)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func quantity(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}

func protocol(p corev1.Protocol) *corev1.Protocol {
	if p == "" {
		p = corev1.ProtocolTCP
	}
	return &p
}

func port53() *intstr.IntOrString {
	v := intstr.FromInt32(53)
	return &v
}

func port443() *intstr.IntOrString {
	v := intstr.FromInt32(443)
	return &v
}

func port22() *intstr.IntOrString {
	v := intstr.FromInt32(22)
	return &v
}

// publicInternet is "the internet" as a NetworkPolicy peer: everything except the pod network, the
// node network and the cloud metadata endpoint. Excluding RFC1918 and link-local keeps "allow the
// internet" from also meaning "reach every other service in the cluster and 169.254.169.254" — which
// is the SSRF that turns a batch job into cluster credentials.
func publicInternet() *networkingv1.IPBlock {
	return &networkingv1.IPBlock{
		CIDR: "0.0.0.0/0",
		Except: []string{
			"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16",
		},
	}
}

func ptrIntStr(p int32) *intstr.IntOrString {
	v := intstr.FromInt32(p)
	return &v
}

// pullSecretRefs converts the configured names into the reference list the ServiceAccount takes.
//
// Nil rather than an empty slice when there are none, so the field is absent from the emitted YAML
// instead of appearing as `imagePullSecrets: []` — the goldens are the review surface, and an empty list
// there reads as a decision somebody made rather than as a feature nobody switched on.
func (b *Builder) pullSecretRefs() []corev1.LocalObjectReference {
	if len(b.ImagePullSecrets) == 0 {
		return nil
	}
	out := make([]corev1.LocalObjectReference, 0, len(b.ImagePullSecrets))
	for _, name := range b.ImagePullSecrets {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, corev1.LocalObjectReference{Name: name})
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
