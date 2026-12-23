// Package watch turns terminated pods into archive rows.
//
// This is the component the rest of the product has been shaped around, and the shape it takes
// follows from one sentence in the README: krow executes nothing. It does not trigger runs, it
// does not wait for them, and it does not know when one is expected. It observes, after the
// fact, and writes down what happened — so a Job applied months ago by a krow that has since
// restarted is archived exactly like one launched a second ago, because from here they are
// indistinguishable.
//
// Three properties the design turns on:
//
//   - **The pod is the unit.** A Job with backoffLimit > 0 produces several pods, each with its
//     own exit code and its own output. Recording the Job would silently keep only the last
//     attempt, which is the one you least need. The archive's unique key is the pod UID.
//   - **Delivery is at-least-once, so writes are idempotent.** An informer resyncs, a restart
//     re-lists, a second replica sees the same pod. archive.Put upserts on pod UID
//     (TestPutIsIdempotentOnPodUID), so a duplicate delivery is a no-op rather than a duplicate
//     line in someone's history.
//   - **Nothing here is on the critical path.** If this component is down, jobs still run;
//     what stops is the record of them. That is the difference between history and state, and
//     it is why this may exist at all.
//
// It lives under internal/krow rather than internal/archive even though the archive is shared
// with KubeCron, which would want something similar for the workloads it observes. Sharing it
// now would mean designing for a consumer that does not exist; the mapping below is a pure
// function precisely so that promotion is a move rather than a rewrite.
package watch

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"krow/internal/archive"
	"krow/internal/krow/emit"
	"krow/internal/krow/model"
	"krow/internal/ulid"
)

// Execution converts a terminated pod into the row that describes it.
//
// Pure and total: no I/O, no clock beyond the one passed in, no API lookups. Everything it
// needs is on the pod, and that is not an accident — the emitter stamps the definition's
// identity, generation, spec hash, trigger and parameters onto the pod template as labels and
// annotations *for this function*, so an occurrence can be archived without resolving a
// ConfigMap that may be gone or consulting a database that may belong to a different process.
//
// ok is false when the pod is not one of ours or has not reached a terminal state. Both are
// ordinary — the informer sees every pod in the namespace at every phase — so they are not
// errors.
func Execution(pod *corev1.Pod, now time.Time) (archive.Execution, bool) {
	if pod == nil || !Managed(pod) {
		return archive.Execution{}, false
	}
	return execution(pod, now, false, krowSource(pod))
}

// ARC's own labels on a runner pod, and the one line to read before using them anywhere else:
// **they are enrichment and never selection.**
//
// Verified against gha-runner-scale-set 0.12.1 rather than assumed. The chart puts both on the
// AutoscalingRunnerSet (templates/_helpers.tpl, "gha-runner-scale-set.labels"); ARC's controller
// then re-derives them onto the EphemeralRunnerSet from the set's own name and namespace, copies
// every label onto each EphemeralRunner, and copies those onto the pod — resourcebuilder.go's
// newEphemeralRunnerSet, newEphemeralRunner and newEphemeralRunnerPod, in that order. So the pod
// really does carry them, which is why they are worth reading at all.
//
// What it must not do is *select* on them. Three reasons, and each one alone would be enough:
//
//   - They belong to another project. The day ARC renames one, a selector keyed on it matches
//     nothing, the tab empties, and an empty tab reads as "nothing ran" rather than as "krow lost
//     the thread". A run that happened and is not in the history is the one failure this product
//     is shaped against.
//   - ARC itself can suppress them. Its --excludeLabelPropagationPrefixes flag is applied inside
//     mergeLabels, to the overwrite map as well as the base, so an operator who excludes
//     "actions.github.com" gets runner pods with neither label and nothing anywhere saying so.
//   - An observed namespace holds more than runners. A pod ARC did not create still ran, still
//     printed something, and is still the answer to "what else was on that node".
//
// Selection is by namespace, which is a rule krow owns and can therefore keep.
const (
	LabelARCScaleSetName      = "actions.github.com/scale-set-name"
	LabelARCScaleSetNamespace = "actions.github.com/scale-set-namespace"
)

// ExecutionObserved converts a terminated pod krow did *not* emit into the row that describes it.
//
// This is archive.SourceKindObserved, which the archive has always documented and nothing ever
// wrote: "nobody in this product created it — it was found by watching the cluster". It exists so
// that delegating runners to ARC costs no history — ARC schedules and reaps its runner pods and
// keeps no record of them, so a pod that has terminated is the only place the run still exists,
// and it exists for as long as it takes the EphemeralRunner controller to delete it.
//
// **Disjoint from Execution, and together total.** Execution requires Managed; this refuses it.
// The partition is on the pod's content and not on which informer delivered it, which is what
// makes an observed namespace containing a krow job — or a krow namespace containing anything
// else — file correctly instead of by accident of configuration.
//
// What it deliberately does not carry, because krow does not know it and a plausible value is
// worse than an absent one: no spec hash (there is no spec), no generation (nothing was applied),
// no parameters and no options (nobody declared any), and TriggerUnknown — krow did not trigger
// this and "scheduled" would be a guess about somebody else's controller.
func ExecutionObserved(pod *corev1.Pod, now time.Time) (archive.Execution, bool) {
	if pod == nil || Managed(pod) {
		return archive.Execution{}, false
	}
	// Managed() already refuses a pod with no UID, so a krow pod missing one lands here — and
	// must be refused again for the same reason it was refused there. PodUID is the archive's
	// upsert key: every UID-less pod would collapse onto one row and each run would overwrite
	// the last, which is worse than not recording them.
	if pod.UID == "" {
		return archive.Execution{}, false
	}
	return execution(pod, now, false, observedSource(pod))
}

// ExecutionFor files a pod under whichever of the two mappings its content fits.
//
// The dispatcher asks the pod and never the informer. A watcher now runs informers with two
// different selectors, and deciding by which one delivered a pod would mean a krow job that
// happens to run in an observed namespace being archived as somebody else's — attributed to
// nothing, absent from its own definition's history, and green on every screen that counts.
func ExecutionFor(pod *corev1.Pod, now time.Time) (archive.Execution, bool) {
	if e, ok := Execution(pod, now); ok {
		return e, true
	}
	return ExecutionObserved(pod, now)
}

// ExecutionCancelled is Execution for a pod somebody is about to stop on purpose.
//
// The difference is one case. Execution declines a pod that is neither terminal nor blocked, which
// is what a perfectly healthy running pod is — and that is the pod a cancellation is about. This
// accepts it and files it as `Unknown`, the archive's existing word for "deleted or evicted before
// a terminal state", with cancellation as the reason.
//
// Deliberately not `Failed`. Nothing failed: a person intervened. A cancelled run counted among the
// failures would quietly spoil every success rate on the overview, and the overview's whole rule is
// that a figure which cannot be computed is never rendered as a number.
//
// A pod that has *already* terminated or is blocked keeps what actually happened. Somebody pressing
// cancel a second after a job failed on its own should read the failure, not the cancellation.
// **Managed only, and there is no observed twin of this on purpose.** Cancelling is a delete, and
// krow holds a delete grant for the pods it emitted and for nothing else — offering to stop an
// ARC runner would be a button that answers 403, in a namespace whose lifecycle belongs to another
// controller that is going to reconcile the runner straight back. Observation is read-only, which
// is the whole reason it is safe to point at somebody else's namespace.
func ExecutionCancelled(pod *corev1.Pod, now time.Time) (archive.Execution, bool) {
	if pod == nil || !Managed(pod) {
		return archive.Execution{}, false
	}
	return execution(pod, now, true, krowSource(pod))
}

// source is who a pod belonged to — the half of an archive row that differs between a run krow
// compiled and one it merely watched.
//
// A struct handed to one mapping rather than two mappings side by side. The two differ in exactly
// these fields: when a pod started, how it ended, what it exited with and which container to blame
// are properties of the pod and are identical either way. Copying the function to vary the identity
// would mean every later fix to the common half having to be made twice — and docs/DESIGN.md already
// records what that costs, in the entry about a guard that walked one function while its twin drifted.
type source struct {
	kind       archive.SourceKind
	key, name  string
	generation int64
	specHash   string

	trigger                    archive.Trigger
	workloadKind, workloadName string
	jobName, jobUID            string

	parameters, options []archive.ExecutionParameter
	// launchedBy is the pod's krow.dev/launched-by, for a pod krow emitted from a launch.
	launchedBy string

	// mainContainer names the container whose image is recorded as the run's image. krow knows
	// which one that is for a pod it emitted; for one it did not, the pod's first container is
	// the convention Kubernetes itself uses — it is what `kubectl logs` reads with no -c — and
	// borrowing an existing convention beats inventing a rule about somebody else's pod.
	mainContainer string
}

// krowSource reads the identity the emitter stamped on a pod it produced.
func krowSource(pod *corev1.Pod) source {
	src := source{
		kind:          archive.SourceKindDefinition,
		key:           pod.Labels[emit.LabelDefinitionID],
		name:          pod.Labels[emit.LabelDefinition],
		generation:    intAnnotation(pod, emit.AnnotationGeneration),
		specHash:      pod.Annotations[emit.AnnotationSpecHash],
		parameters:    parameters(pod),
		options:       annotatedValues(pod, emit.AnnotationOptions),
		launchedBy:    pod.Annotations[emit.AnnotationLaunchedBy],
		mainContainer: emit.ContainerMain,
	}
	src.jobName, src.jobUID = jobOwner(pod)
	if src.jobName == "" {
		// A pod carrying our labels with no Job behind it. Recorded rather than dropped: it
		// really did run, and the alternative is history with a hole in it. The pod's own name
		// is the most specific thing left to call it.
		src.jobName = pod.Name
	}
	src.trigger, src.workloadKind, src.workloadName = workload(pod, src.jobName)
	return src
}

// observedSource works out what can honestly be said about a pod krow did not create.
//
// Everything here is read off the pod and nothing is inferred from configuration: the same pod
// produces the same row whichever namespace list it arrived through, which is what lets the
// dispatcher decide by content.
func observedSource(pod *corev1.Pod) source {
	src := source{
		kind: archive.SourceKindObserved,
		// Not TriggerScheduled and not TriggerManual. Something triggered this and krow was not
		// it; the archive keeps Unknown as a distinct value precisely so the gap can be admitted
		// rather than papered over — see archive.TriggerUnknown.
		trigger:       archive.TriggerUnknown,
		mainContainer: firstContainer(pod),
	}
	ownerKind, ownerName, ownerUID := controllerOwner(pod)

	// The owner is the workload: EphemeralRunner for an ARC runner, Job for a bare Job somebody
	// applied by hand, ReplicaSet for a Deployment's pod. An unowned pod is its own workload,
	// which is true rather than merely convenient.
	src.workloadKind, src.workloadName = ownerKind, ownerName
	if src.workloadKind == "" {
		src.workloadKind, src.workloadName = "Pod", pod.Name
	}
	// JobName is the archive's column for "the thing this pod was an attempt of". For an observed
	// pod that is its owner, whatever kind the owner is — a Job when there is one, the pod itself
	// when there is not. A note for anyone reading an ARC row and expecting a group here: ARC
	// names each pod after its EphemeralRunner, so for a runner the two are the same string by
	// construction, and the grouping is the scale set below rather than this.
	src.jobName, src.jobUID = ownerName, ownerUID
	if src.jobName == "" {
		src.jobName = pod.Name
	}
	src.key, src.name = observedGroup(pod, ownerName)
	return src
}

// observedGroup answers "which set of runs is this one of" for a pod krow did not create.
//
// Three answers in order of how much they say, and the order is the whole design: the ARC scale
// set if its labels are there, the pod's owner if not, the pod itself if it has neither. A row is
// written in all three cases — the labels enrich the grouping and never decide whether there is a
// row at all, for the reasons written at LabelARCScaleSetName.
//
// One shape throughout, "namespace/name", so a key can be read without knowing which of the three
// produced it. The namespace in an ARC key is the scale set's own and not always the pod's: the
// label exists precisely because the two can differ.
func observedGroup(pod *corev1.Pod, ownerName string) (key, name string) {
	if set := pod.Labels[LabelARCScaleSetName]; set != "" {
		namespace := pod.Labels[LabelARCScaleSetNamespace]
		if namespace == "" {
			namespace = pod.Namespace
		}
		return namespace + "/" + set, set
	}
	if ownerName != "" {
		return pod.Namespace + "/" + ownerName, ownerName
	}
	// One group per pod, which groups nothing. Honest, and deliberately not a guess derived from
	// the name: trimming a generateName suffix would invent a grouping the cluster never stated,
	// and two unrelated pods sharing a prefix would be filed as attempts of one another.
	return pod.Namespace + "/" + pod.Name, pod.Name
}

// execution is the half of the mapping that is true of any pod at all: when it ran, how it ended,
// and which container to blame. Who it belonged to arrives in src.
//
// It performs no ownership check of its own. Both entry points have already decided which side of
// the Managed partition their pod is on, and a third check here would be a place for the two
// answers to disagree.
func execution(pod *corev1.Pod, now time.Time, cancelled bool, src source) (archive.Execution, bool) {
	phase, terminal := terminalPhase(pod)
	blocked, blockedReason, blockedMessage, blockedContainer := "", "", "", ""
	if !terminal {
		// Not terminal, but possibly never going to be. See blockage().
		blocked, blockedReason, blockedMessage, blockedContainer = blockage(pod)
		if blocked == "" && !cancelled {
			return archive.Execution{}, false
		}
		if blocked == "" {
			// Running, and being stopped. The blocked branch below already produces exactly the
			// right row for this: Unknown, carrying a reason, with no end time and no duration —
			// which is a true description of a run that did not finish.
			blocked, blockedReason, blockedMessage = "cancelled", CancelReason, CancelMessage
		}
		phase = archive.PhaseUnknown
	}

	created := pod.CreationTimestamp.Time.UTC()
	e := archive.Execution{
		// Derived from the pod UID, not random: the same pod must always produce the same row
		// id. Deliveries are at-least-once, the archive upserts on the pod UID, and the row's
		// own id is what its parameters and its URL hang off — so a fresh id per delivery would
		// make a run's identity depend on which delivery arrived last, and would file the
		// second delivery's parameters under an id nothing reads.
		ID:               ulid.Derive(created, string(pod.UID)),
		SourceKind:       src.kind,
		SourceKey:        src.key,
		SourceName:       src.name,
		SourceGeneration: src.generation,
		Namespace:        pod.Namespace,
		PodName:          pod.Name,
		PodUID:           string(pod.UID),
		NodeName:         pod.Spec.NodeName,
		CreatedAt:        created,
		Phase:            phase,
		SpecHash:         src.specHash,
		// Nothing has been captured yet: log collection is a separate concern with a separate
		// failure mode, and conflating "we have not tried" with "there was nothing" is exactly
		// how an archive starts lying about itself.
		LogState:   archive.LogStateNone,
		ArchivedAt: now.UTC(),
	}

	e.JobName, e.JobUID = src.jobName, src.jobUID
	e.Trigger, e.WorkloadKind, e.WorkloadName = src.trigger, src.workloadKind, src.workloadName
	e.Parameters, e.Options = src.parameters, src.options
	e.LaunchedBy = src.launchedBy
	e.ImageRequested, e.ImageDigest = images(pod, src.mainContainer)

	if started := pod.Status.StartTime; started != nil {
		t := started.Time.UTC()
		e.StartedAt = &t
	}
	if finished, ok := finishedAt(pod); ok {
		e.FinishedAt = &finished
		// Measured from the start of the container rather than from pod creation: the gap
		// before it is scheduling and image pull, which is real but is not the job's duration.
		// Falls back to creation when nothing ever started, which keeps the value monotonic
		// rather than negative.
		from := created
		if e.StartedAt != nil {
			from = *e.StartedAt
		}
		if d := finished.Sub(from); d > 0 {
			e.DurationMS = d.Milliseconds()
		}
	}

	e.RestartCount = restartCount(pod)
	// Over in every case that reaches here: the pod is terminal, or archived blocked or cancelled, and
	// either way no container that has not started yet is going to on this row's account.
	e.Steps = Steps(pod, true)
	if blocked != "" {
		// The blockage is the outcome, and outcome() has nothing to read: there is no terminated
		// container state on a pod whose container never started. FinishedAt stays nil and
		// DurationMS stays zero, which is honest — this run has not finished, and the row says so
		// by carrying no end.
		e.Reason, e.Message, e.FailedContainer = blockedReason, blockedMessage, blockedContainer
		return e, true
	}
	e.Reason, e.Message, e.ExitCode, e.FailedContainer = outcome(pod, phase)
	return e, true
}

// Blocked container-waiting reasons: the kubelet has tried to start the container and cannot.
//
// A closed set, and closed on purpose. Every entry is a state the kubelet reaches *after* an
// attempt failed, which is what separates it from the ordinary run of Pending: ContainerCreating,
// PodInitializing and an empty reason are all "working on it" and must never produce a row.
const (
	reasonConfigError   = "CreateContainerConfigError"
	reasonCreateError   = "CreateContainerError"
	reasonImagePull     = "ImagePullBackOff"
	reasonImageName     = "InvalidImageName"
	reasonImageNeverPul = "ErrImageNeverPull"
)

// blockage reports whether this pod is stuck in a way it will not recover from on its own, and what
// to record about it.
//
// **This reverses a decision recorded a few lines up**, so the reasoning belongs here. The comment on
// terminalPhase said "PodPending is not yet anything, and writing a row for one would put a run in the
// history that has not finished". That is right about Pending in general and wrong about this subset,
// and the cost of being wrong was the product's central claim: delete a credential's Secret and every
// occurrence of the job that used it sits in CreateContainerConfigError for ever. The pod-only watch
// never sees it terminate, so no row is ever written, and the screen renders a definition that "never
// ran" — the archive silently omitting the most common way a job fails.
//
// Three things make the row safe rather than a lie:
//
//   - **It is provisional, and the upsert is what makes that work.** The row id derives from the pod
//     UID, so if the fault is fixed and the pod goes on to run, the real outcome overwrites this row
//     rather than adding a second one. The archive ends up with one row per pod either way.
//   - **It is PhaseUnknown, not Failed.** Unknown already means "nobody will ever know more than
//     this", which is exactly the situation, and the overview screen already gives Unknown its own
//     colour and never folds it into failures. A blocked occurrence must not make a success rate look
//     like a reliability problem when it is a configuration one.
//   - **FinishedAt stays nil.** The run has not finished. Anything computing a duration skips it,
//     which is correct rather than convenient.
//
// **Unschedulable is deliberately excluded.** A pod that cannot be placed may become placeable the
// moment capacity appears, and telling "briefly" from "for ever" needs a clock — which this product
// does not have and must not grow. Every reason here is one the kubelet only reports after trying, so
// no clock is needed to know the attempt already failed. That leaves the podAffinity case in
// the design notes' gotchas unreported, and that is a known gap rather than an oversight.
func blockage(pod *corev1.Pod) (kind, reason, message, container string) {
	if pod.Status.Phase != corev1.PodPending {
		return "", "", "", ""
	}
	// Init containers first. A krow pod does its git clone and its dependency install in init
	// containers, so a missing credential or an unreachable index shows up there — and reporting the
	// main container instead would send somebody to read the wrong logs.
	for _, group := range [][]corev1.ContainerStatus{
		pod.Status.InitContainerStatuses,
		pod.Status.ContainerStatuses,
	} {
		for _, cs := range group {
			w := cs.State.Waiting
			if w == nil || !blockingReason(w.Reason) {
				continue
			}
			return "blocked", w.Reason, blockageMessage(w.Reason, w.Message), cs.Name
		}
	}
	return "", "", "", ""
}

func blockingReason(reason string) bool {
	switch reason {
	case reasonConfigError, reasonCreateError, reasonImagePull, reasonImageName, reasonImageNeverPul:
		return true
	default:
		return false
	}
}

// blockageMessage prefixes the kubelet's own message with what it means and what to do.
//
// The kubelet's text is accurate and unhelpful: "secret krow-cred-db not found" does not say that a
// job is affected, that nothing is running, or that the fix is in the library. Errors here name the
// object and the fix, which is the house rule — and the kubelet's own words are kept afterwards
// because they carry the one detail the rest cannot guess.
func blockageMessage(reason, kubelet string) string {
	var lead string
	switch reason {
	case reasonConfigError:
		lead = "The pod cannot be configured, so nothing ran and nothing will: a Secret or ConfigMap " +
			"it mounts is missing or lacks the key it names. If a credential was forgotten from the " +
			"library, this is every job that used it."
	case reasonImagePull, reasonImageNeverPul:
		lead = "The image could not be pulled, so nothing ran. Either the digest does not exist in " +
			"the registry, or the nodes have no credential for it — krow pins by digest, so a tag " +
			"moving is not the cause."
	case reasonImageName:
		lead = "The image reference is not valid, so the kubelet refused it before pulling anything."
	case reasonCreateError:
		lead = "The container could not be created. This is usually a volume or a security context " +
			"the node rejected."
	default:
		lead = "The container cannot start."
	}
	if kubelet = strings.TrimSpace(kubelet); kubelet != "" {
		return lead + " The kubelet says: " + kubelet
	}
	return lead
}

// Managed reports whether this pod was emitted by krow.
//
// Keyed on the definition ID rather than on managed-by alone: the ID is what the archive
// records as the source key, so a pod without one could not be attributed to anything even if
// it were ours.
func Managed(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	// A pod with no UID cannot be archived, and archiving it anyway would be worse than skipping
	// it: PodUID is the archive's upsert key, so every such pod would collapse onto a single row
	// and each run would overwrite the last. A real apiserver always assigns one — an empty UID
	// means the pod came from something that is not one.
	if pod.UID == "" {
		return false
	}
	return pod.Labels[emit.LabelManagedBy] == emit.ManagedByValue &&
		pod.Labels[emit.LabelDefinitionID] != ""
}

// LabelSelector is what the informer asks the apiserver to send.
//
// Filtering server-side rather than in the handler is what keeps the watch cheap in a namespace
// that may hold other people's pods: the apiserver does not deliver what we would discard.
func LabelSelector() string {
	return emit.LabelManagedBy + "=" + emit.ManagedByValue
}

// terminalPhase maps the pod phase onto the archive's closed set.
//
// The archive stores terminal states only, so Pending and Running are not "unknown" — they are
// not yet anything, and writing a row for one would put a run in the history that has not
// finished. PodUnknown is terminal in the sense that matters here: the kubelet has stopped
// reporting and nobody will ever know more than this.
func terminalPhase(pod *corev1.Pod) (archive.Phase, bool) {
	switch pod.Status.Phase {
	case corev1.PodSucceeded:
		return archive.PhaseSucceeded, true
	case corev1.PodFailed:
		return archive.PhaseFailed, true
	//lint:ignore SA1019 deprecated because the kubelet no longer sets it; a cluster that does is still recorded
	case corev1.PodUnknown:
		return archive.PhaseUnknown, true
	default:
		return "", false
	}
}

// ownerRef finds the reference to whatever created this pod.
//
// kind narrows the search, and the two callers want opposite things from it. The krow mapping asks
// for "Job" because a Job is the only owner it will record: a krow-labelled pod owned by something
// else is better filed as having no Job than as having the wrong one. The observed mapping passes
// an empty kind and takes the controller reference, because krow has no list of kinds it is
// prepared to recognise — a list would mean the next controller ARC ships archives as unowned, and
// nothing anywhere would say why.
func ownerRef(pod *corev1.Pod, kind string) (metav1.OwnerReference, bool) {
	for _, ref := range pod.OwnerReferences {
		if kind != "" {
			if ref.Kind == kind {
				return ref, true
			}
			continue
		}
		if ref.Controller != nil && *ref.Controller {
			return ref, true
		}
	}
	// No reference marked as the controller. Fall back to the first of any kind rather than to
	// nothing: a pod with an owner nobody flagged still has an owner, and grouping it under its
	// own name for want of a boolean loses a fact that is written on the object.
	if kind == "" && len(pod.OwnerReferences) > 0 {
		return pod.OwnerReferences[0], true
	}
	return metav1.OwnerReference{}, false
}

// jobOwner finds the Job that created this pod.
func jobOwner(pod *corev1.Pod) (name, uid string) {
	ref, ok := ownerRef(pod, "Job")
	if !ok {
		return "", ""
	}
	return ref.Name, string(ref.UID)
}

// controllerOwner finds whatever created this pod, of any kind.
func controllerOwner(pod *corev1.Pod) (kind, name, uid string) {
	ref, ok := ownerRef(pod, "")
	if !ok {
		return "", "", ""
	}
	return ref.Kind, ref.Name, string(ref.UID)
}

// firstContainer is the pod's first container, or empty for a pod with none.
//
// It is what `kubectl logs` reads when nobody passes -c, and reusing that convention is the point:
// krow does not know which container is the interesting one in somebody else's pod, and the
// cluster already has an answer to that question.
func firstContainer(pod *corev1.Pod) string {
	if len(pod.Spec.Containers) == 0 {
		return ""
	}
	return pod.Spec.Containers[0].Name
}

// workload reports the trigger and the object the UI groups occurrences under.
//
// The trigger comes from the annotation the emitter stamped on the pod template, which is the
// only place it is knowable without walking up to the Job's owner: a manual run and a scheduled
// one produce pods that are otherwise identical. Reading it here rather than resolving the
// CronJob is what keeps this function pure — and keeps the archive writable for an occurrence
// whose CronJob has since been deleted.
//
// An absent or unrecognised annotation yields TriggerUnknown rather than a guess. The archive
// keeps that as a distinct value on purpose: a wrong attribution is worse than an admitted gap.
func workload(pod *corev1.Pod, jobName string) (archive.Trigger, string, string) {
	switch pod.Annotations[emit.AnnotationTrigger] {
	case "scheduled":
		// The CronJob's name is the definition's emitted prefix. Derived rather than read from
		// the Job's ownerReferences, which would need an API call this function must not make;
		// the emitter is the single source of both names, so they cannot disagree.
		name := pod.Labels[emit.LabelDefinition]
		if name == "" {
			return archive.TriggerScheduled, "Job", jobName
		}
		return archive.TriggerScheduled, "CronJob", model.EmittedNamePrefix + name
	case "manual":
		return archive.TriggerManual, "Job", jobName
	default:
		return archive.TriggerUnknown, "Job", jobName
	}
}

// parameters reads the values this occurrence ran with.
//
// From the pod annotation, not from the ConfigMap the values were also written to: the
// ConfigMap may already have been garbage-collected by the time a pod terminates, and resolving
// it would make archiving depend on an object whose lifetime nobody guaranteed. That
// duplication is the reason the emitter writes both.
//
// A malformed annotation yields no parameters rather than an error. It is metadata about a run
// that really happened, and refusing to record the run because a label was mangled would lose
// the more important fact.
func parameters(pod *corev1.Pod) []archive.ExecutionParameter {
	return annotatedValues(pod, emit.AnnotationParameters)
}

// annotatedValues decodes one of the emitter's name/value annotations.
//
// Shared by the parameters and the runtime options, which the emitter writes to two annotations for
// the reason the archive keeps them in two tables: a parameter is an input to the code, an option
// changes what the runtime did with it, and "why did this run only touch three hosts" is a question
// about the second.
func annotatedValues(pod *corev1.Pod, annotation string) []archive.ExecutionParameter {
	raw := pod.Annotations[annotation]
	if raw == "" {
		return nil
	}
	var values map[string]string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil
	}
	out := make([]archive.ExecutionParameter, 0, len(values))
	for _, name := range sortedKeys(values) {
		out = append(out, archive.ExecutionParameter{Name: name, Value: values[name]})
	}
	return out
}

// images reports what the manifest asked for and what the kubelet actually pulled.
//
// The two differ whenever a tag moved under you, which is precisely the case worth recording —
// and the reason the emitter refuses tags in the first place. imageID is the effective digest;
// image is the reference as written.
// The container is a parameter rather than emit.ContainerMain because an observed pod has no
// container called "main" — ARC's is "runner" — and hard-coding krow's own name would have made
// every observed row claim the run had no image at all, silently and for ever.
func images(pod *corev1.Pod, container string) (requested, digest string) {
	if container == "" {
		return "", ""
	}
	for _, c := range pod.Spec.Containers {
		if c.Name == container {
			requested = c.Image
			break
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == container {
			digest = cs.ImageID
			break
		}
	}
	return requested, digest
}

// finishedAt is the moment the last container stopped.
//
// The latest termination across all containers, init containers included: a pod whose clone
// step failed never ran its main container, and the time that matters is when the pod stopped
// doing anything.
func finishedAt(pod *corev1.Pod) (time.Time, bool) {
	var latest time.Time
	for _, cs := range allStatuses(pod) {
		if cs.State.Terminated == nil {
			continue
		}
		if t := cs.State.Terminated.FinishedAt.Time.UTC(); t.After(latest) {
			latest = t
		}
	}
	if latest.IsZero() {
		return time.Time{}, false
	}
	return latest, true
}

// restartCount is the highest across containers.
//
// Emitted pods set restartPolicy: Never, so this is normally zero and a non-zero value means
// something restarted a container despite that — worth recording precisely because it should
// not happen.
func restartCount(pod *corev1.Pod) int32 {
	var most int32
	for _, cs := range allStatuses(pod) {
		if cs.RestartCount > most {
			most = cs.RestartCount
		}
	}
	return most
}

// outcome extracts why a pod ended the way it did.
//
// For a failure the container's own terminated state is preferred over the pod's, because it
// names which container died and with what code. A pod that failed without any container
// terminating — evicted, or never able to start one — falls back to the pod-level reason, which
// is where CreateContainerConfigError from a missing Secret appears.
func outcome(pod *corev1.Pod, phase archive.Phase) (reason, message string, exitCode *int32, failedContainer string) {
	if phase == archive.PhaseSucceeded {
		// A zero exit code, stated rather than left nil: nil means "no container ever
		// terminated", which is a different fact and one the UI renders differently.
		code := int32(0)
		return "", "", &code, ""
	}

	for _, cs := range allStatuses(pod) {
		term := cs.State.Terminated
		if term == nil || term.ExitCode == 0 {
			continue
		}
		code := term.ExitCode
		return term.Reason, firstNonEmpty(term.Message, pod.Status.Message), &code, cs.Name
	}

	// Nothing terminated non-zero, yet the pod is not a success: the failure is above the
	// containers. Waiting reasons are checked too, because that is where a pod that could never
	// start says why.
	for _, cs := range allStatuses(pod) {
		if w := cs.State.Waiting; w != nil && w.Reason != "" {
			return w.Reason, firstNonEmpty(w.Message, pod.Status.Message), nil, cs.Name
		}
	}
	return pod.Status.Reason, pod.Status.Message, nil, ""
}

// allStatuses is init containers then containers, in that order.
func allStatuses(pod *corev1.Pod) []corev1.ContainerStatus {
	out := make([]corev1.ContainerStatus, 0,
		len(pod.Status.InitContainerStatuses)+len(pod.Status.ContainerStatuses))
	out = append(out, pod.Status.InitContainerStatuses...)
	out = append(out, pod.Status.ContainerStatuses...)
	return out
}

func intAnnotation(pod *corev1.Pod, key string) int64 {
	var n int64
	if raw := pod.Annotations[key]; raw != "" {
		if _, err := fmt.Sscanf(raw, "%d", &n); err != nil {
			return 0
		}
	}
	return n
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
