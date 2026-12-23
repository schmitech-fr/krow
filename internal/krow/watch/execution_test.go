package watch

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"krow/internal/archive"
	"krow/internal/krow/emit"
)

// The mapping is the whole of what the archive will ever say about a run, so these tests are
// mostly about the distinctions it has to preserve. An archive that conflates "failed" with
// "never started", or "no output" with "output we lost", is an archive people stop trusting —
// and once they do, the product's reason to exist goes with it.

var (
	observed = time.Date(2026, 7, 25, 12, 30, 0, 0, time.UTC)
	born     = time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
)

// terminatedPod is a pod as krow's emitter would have produced it, run to completion.
func terminatedPod(mutate func(*corev1.Pod)) *corev1.Pod {
	started := born.Add(3 * time.Second)
	finished := started.Add(45 * time.Second)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "krow-nightly-report-abc12345-x7k9p",
			Namespace:         "krow-jobs",
			UID:               "pod-uid-1",
			CreationTimestamp: metav1.Time{Time: born},
			Labels: map[string]string{
				emit.LabelManagedBy:    emit.ManagedByValue,
				emit.LabelDefinition:   "nightly-report",
				emit.LabelDefinitionID: "01DEF",
			},
			Annotations: map[string]string{
				emit.AnnotationSpecHash:   "sha256:abc",
				emit.AnnotationGeneration: "7",
				emit.AnnotationTrigger:    "scheduled",
			},
			OwnerReferences: []metav1.OwnerReference{{
				Kind: "Job", Name: "krow-nightly-report-1770000000", UID: "job-uid-1",
			}},
		},
		Spec: corev1.PodSpec{
			NodeName: "node-2",
			Containers: []corev1.Container{{
				Name:  emit.ContainerMain,
				Image: "docker.io/library/python@sha256:aaa",
			}},
		},
		Status: corev1.PodStatus{
			Phase:     corev1.PodSucceeded,
			StartTime: &metav1.Time{Time: started},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:    emit.ContainerMain,
				Image:   "docker.io/library/python@sha256:aaa",
				ImageID: "docker.io/library/python@sha256:aaa",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode:   0,
					Reason:     "Completed",
					StartedAt:  metav1.Time{Time: started},
					FinishedAt: metav1.Time{Time: finished},
				}},
			}},
		},
	}
	if mutate != nil {
		mutate(pod)
	}
	return pod
}

func TestASucceededPodBecomesACompleteRow(t *testing.T) {
	e, ok := Execution(terminatedPod(nil), observed)
	if !ok {
		t.Fatal("a terminated pod of ours must produce a row")
	}

	if e.SourceKind != archive.SourceKindDefinition {
		t.Errorf("sourceKind = %q", e.SourceKind)
	}
	if e.SourceKey != "01DEF" || e.SourceName != "nightly-report" {
		t.Errorf("source = %q/%q", e.SourceKey, e.SourceName)
	}
	if e.SourceGeneration != 7 {
		t.Errorf("generation = %d, want 7", e.SourceGeneration)
	}
	if e.PodUID != "pod-uid-1" {
		t.Errorf("podUID = %q — this is the archive's idempotency key", e.PodUID)
	}
	if e.JobName != "krow-nightly-report-1770000000" || e.JobUID != "job-uid-1" {
		t.Errorf("job = %q/%q, which should come from the ownerReference", e.JobName, e.JobUID)
	}
	if e.Phase != archive.PhaseSucceeded {
		t.Errorf("phase = %q", e.Phase)
	}
	if e.ExitCode == nil || *e.ExitCode != 0 {
		t.Errorf("a success must record exit 0 explicitly, not nil: %v", e.ExitCode)
	}
	if e.NodeName != "node-2" {
		t.Errorf("nodeName = %q", e.NodeName)
	}
	if e.SpecHash != "sha256:abc" {
		t.Errorf("specHash = %q — this is what drift detection compares", e.SpecHash)
	}
	// Measured from container start, not pod creation: the three seconds before it are
	// scheduling and image pull, which are real but are not the job's duration.
	if e.DurationMS != 45_000 {
		t.Errorf("duration = %dms, want 45000 (finish minus container start)", e.DurationMS)
	}
	if e.LogState != archive.LogStateNone {
		t.Errorf("logState = %q; nothing has been captured yet and saying otherwise would be a lie",
			e.LogState)
	}
	if !e.ArchivedAt.Equal(observed) {
		t.Errorf("archivedAt = %v, want the observation time %v", e.ArchivedAt, observed)
	}
}

// TestTheTriggerDecidesWhatTheOccurrenceBelongsTo: a scheduled run and a manual one produce
// pods that are otherwise identical, so the annotation is the only thing that can tell them
// apart — and the UI groups history by the workload this picks.
func TestTheTriggerDecidesWhatTheOccurrenceBelongsTo(t *testing.T) {
	for _, tc := range []struct {
		annotation   string
		wantTrigger  archive.Trigger
		wantKind     string
		wantWorkload string
	}{
		{"scheduled", archive.TriggerScheduled, "CronJob", "krow-nightly-report"},
		{"manual", archive.TriggerManual, "Job", "krow-nightly-report-1770000000"},
		// Absent or unrecognised: recorded as unknown rather than guessed. A wrong
		// attribution is worse than an admitted gap.
		{"", archive.TriggerUnknown, "Job", "krow-nightly-report-1770000000"},
		{"nonsense", archive.TriggerUnknown, "Job", "krow-nightly-report-1770000000"},
	} {
		pod := terminatedPod(func(p *corev1.Pod) {
			if tc.annotation == "" {
				delete(p.Annotations, emit.AnnotationTrigger)
			} else {
				p.Annotations[emit.AnnotationTrigger] = tc.annotation
			}
		})
		e, ok := Execution(pod, observed)
		if !ok {
			t.Fatalf("trigger %q: no row", tc.annotation)
		}
		if e.Trigger != tc.wantTrigger {
			t.Errorf("trigger %q -> %q, want %q", tc.annotation, e.Trigger, tc.wantTrigger)
		}
		if e.WorkloadKind != tc.wantKind || e.WorkloadName != tc.wantWorkload {
			t.Errorf("trigger %q -> workload %s/%s, want %s/%s",
				tc.annotation, e.WorkloadKind, e.WorkloadName, tc.wantKind, tc.wantWorkload)
		}
	}
}

// TestAFailureRecordsWhichContainerDiedAndWhy.
func TestAFailureRecordsWhichContainerDiedAndWhy(t *testing.T) {
	pod := terminatedPod(func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodFailed
		p.Status.ContainerStatuses[0].State.Terminated.ExitCode = 1
		p.Status.ContainerStatuses[0].State.Terminated.Reason = "Error"
		p.Status.ContainerStatuses[0].State.Terminated.Message = "Traceback..."
	})
	e, ok := Execution(pod, observed)
	if !ok {
		t.Fatal("no row")
	}
	if e.Phase != archive.PhaseFailed {
		t.Errorf("phase = %q", e.Phase)
	}
	if e.ExitCode == nil || *e.ExitCode != 1 {
		t.Fatalf("exitCode = %v, want 1", e.ExitCode)
	}
	if e.FailedContainer != emit.ContainerMain {
		t.Errorf("failedContainer = %q, want %q", e.FailedContainer, emit.ContainerMain)
	}
	if e.Reason != "Error" || e.Message != "Traceback..." {
		t.Errorf("reason/message = %q/%q", e.Reason, e.Message)
	}
}

// TestAPodThatNeverStartedHasNoExitCode is failure mode 6: a referenced Secret was deleted, so
// the container could never be created. The run failed, but there is no exit code — and nil is
// how the archive says that. Recording 0 would claim it succeeded; recording 1 would invent a
// failure the container never reported.
func TestAPodThatNeverStartedHasNoExitCode(t *testing.T) {
	pod := terminatedPod(func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodFailed
		p.Status.StartTime = nil
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: emit.ContainerMain,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason:  "CreateContainerConfigError",
				Message: `secret "reporting-db" not found`,
			}},
		}}
	})
	e, ok := Execution(pod, observed)
	if !ok {
		t.Fatal("a pod that failed to start still happened and must be recorded")
	}
	if e.ExitCode != nil {
		t.Errorf("exitCode = %v, want nil: no container ever terminated", *e.ExitCode)
	}
	if e.Reason != "CreateContainerConfigError" {
		t.Errorf("reason = %q, which is where a missing Secret shows up", e.Reason)
	}
	if e.StartedAt != nil {
		t.Errorf("startedAt = %v, want nil: nothing started", e.StartedAt)
	}
	if e.DurationMS != 0 {
		t.Errorf("duration = %d, want 0", e.DurationMS)
	}
}

// TestAnInitContainerFailureIsAttributedToIt: a clone that cannot authenticate fails before the
// main container exists, and blaming "main" would send someone reading the wrong logs.
func TestAnInitContainerFailureIsAttributedToIt(t *testing.T) {
	pod := terminatedPod(func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodFailed
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{{
			Name: "git-clone",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 128, Reason: "Error",
				Message:    "fatal: could not read Username",
				FinishedAt: metav1.Time{Time: born.Add(5 * time.Second)},
			}},
		}}
		// The main container never ran.
		p.Status.ContainerStatuses = nil
	})
	e, ok := Execution(pod, observed)
	if !ok {
		t.Fatal("no row")
	}
	if e.FailedContainer != "git-clone" {
		t.Errorf("failedContainer = %q, want git-clone", e.FailedContainer)
	}
	if e.ExitCode == nil || *e.ExitCode != 128 {
		t.Errorf("exitCode = %v, want 128", e.ExitCode)
	}
}

// TestNonTerminalAndForeignPodsAreIgnored: the informer delivers every matching pod at every
// phase, so declining is the common case rather than an error.
func TestNonTerminalAndForeignPodsAreIgnored(t *testing.T) {
	for name, pod := range map[string]*corev1.Pod{
		"pending": terminatedPod(func(p *corev1.Pod) { p.Status.Phase = corev1.PodPending }),
		"running": terminatedPod(func(p *corev1.Pod) { p.Status.Phase = corev1.PodRunning }),
		"not managed by krow": terminatedPod(func(p *corev1.Pod) {
			delete(p.Labels, emit.LabelManagedBy)
		}),
		"no definition id": terminatedPod(func(p *corev1.Pod) {
			delete(p.Labels, emit.LabelDefinitionID)
		}),
		"nil": nil,
	} {
		if _, ok := Execution(pod, observed); ok {
			t.Errorf("%s: produced a row and should not have", name)
		}
	}
}

// TestAnUnknownPhaseIsRecordedAsUnknown: a pod evicted or lost with its node neither succeeded
// nor failed, and saying either would be a fabrication.
func TestAnUnknownPhaseIsRecordedAsUnknown(t *testing.T) {
	pod := terminatedPod(func(p *corev1.Pod) {
		//lint:ignore SA1019 the phase terminalPhase still maps
		p.Status.Phase = corev1.PodUnknown
		p.Status.Reason = "NodeLost"
		p.Status.ContainerStatuses = nil
	})
	e, ok := Execution(pod, observed)
	if !ok {
		t.Fatal("an unknown-phase pod is terminal for our purposes and must be recorded")
	}
	if e.Phase != archive.PhaseUnknown {
		t.Errorf("phase = %q, want Unknown", e.Phase)
	}
	if e.ExitCode != nil {
		t.Error("an unknown outcome has no exit code")
	}
	if e.Reason != "NodeLost" {
		t.Errorf("reason = %q", e.Reason)
	}
}

// TestParametersComeFromTheAnnotation covers the duplication the emitter does on purpose: the
// values are also in a ConfigMap, which may already have been collected by the time a pod
// terminates.
func TestParametersComeFromTheAnnotation(t *testing.T) {
	pod := terminatedPod(func(p *corev1.Pod) {
		p.Annotations[emit.AnnotationParameters] =
			`{"report_date":"2026-07-24","dry_run":"false"}`
	})
	e, _ := Execution(pod, observed)
	if len(e.Parameters) != 2 {
		t.Fatalf("parameters = %v", e.Parameters)
	}
	// Sorted, so the same pod always produces the same row.
	if e.Parameters[0].Name != "dry_run" || e.Parameters[1].Name != "report_date" {
		t.Errorf("parameters are not in a stable order: %v", e.Parameters)
	}
	if e.Parameters[1].Value != "2026-07-24" {
		t.Errorf("value = %q", e.Parameters[1].Value)
	}

	// A mangled annotation must not cost us the run. The row is the important fact; the
	// parameters are metadata about it.
	broken := terminatedPod(func(p *corev1.Pod) {
		p.Annotations[emit.AnnotationParameters] = "{not json"
	})
	e2, ok := Execution(broken, observed)
	if !ok {
		t.Fatal("a malformed parameter annotation must not discard the execution")
	}
	if len(e2.Parameters) != 0 {
		t.Errorf("parameters = %v, want none", e2.Parameters)
	}
}

// TestTheEffectiveImageIsRecordedSeparately: requested and pulled differ whenever a tag moved,
// which is the case worth having a column for.
func TestTheEffectiveImageIsRecordedSeparately(t *testing.T) {
	pod := terminatedPod(func(p *corev1.Pod) {
		p.Spec.Containers[0].Image = "registry/tool:latest"
		p.Status.ContainerStatuses[0].ImageID = "registry/tool@sha256:actuallypulled"
	})
	e, _ := Execution(pod, observed)
	if e.ImageRequested != "registry/tool:latest" {
		t.Errorf("imageRequested = %q", e.ImageRequested)
	}
	if e.ImageDigest != "registry/tool@sha256:actuallypulled" {
		t.Errorf("imageDigest = %q, which is what the kubelet reports having run", e.ImageDigest)
	}
}

// TestTheSamePodAlwaysProducesTheSameRowID: deliveries are at-least-once, and the archive
// upserts on pod UID. An id that varied between deliveries would leave the row's identity
// depending on which delivery arrived last.
func TestTheSamePodAlwaysProducesTheSameRowID(t *testing.T) {
	first, _ := Execution(terminatedPod(nil), observed)
	second, _ := Execution(terminatedPod(nil), observed.Add(time.Hour))
	if first.ID != second.ID {
		t.Errorf("row id changed between deliveries: %s then %s", first.ID, second.ID)
	}
	if first.PodUID != second.PodUID {
		t.Error("pod UID changed, which would defeat the upsert entirely")
	}
}

// TestAPodWithNoUIDIsRefused.
//
// PodUID is the archive's upsert key. A pod without one would archive fine and then be
// overwritten by the next such pod, so a whole class of runs would silently collapse onto a single
// row — which is what happened in demo mode until the fake kubelet started assigning UIDs, because
// client-go's fake clientset does not.
//
// A real apiserver always assigns one, so refusing is safe: an empty UID means the pod did not come
// from a real cluster, and archiving it would corrupt the history rather than extend it.
func TestAPodWithNoUIDIsRefused(t *testing.T) {
	pod := terminatedPod(func(p *corev1.Pod) { p.UID = "" })
	if _, ok := Execution(pod, observed); ok {
		t.Error("a pod with no UID produced a row; every such pod would share it")
	}
	if Managed(pod) {
		t.Error("a pod with no UID must not be considered archivable")
	}
}

// pendingPod builds a managed pod whose container is waiting for the given reason.
func pendingPod(reason, message string, init bool) *corev1.Pod {
	p := terminatedPod(func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodPending
		p.Status.ContainerStatuses = nil
		p.Status.InitContainerStatuses = nil
		p.Status.StartTime = nil
	})
	cs := corev1.ContainerStatus{
		Name:  "main",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: message}},
	}
	if init {
		cs.Name = "clone"
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{cs}
		return p
	}
	p.Status.ContainerStatuses = []corev1.ContainerStatus{cs}
	return p
}

// TestAPodThatCanNeverStartIsRecorded is the hole this closes.
//
// Delete the Secret a credential points at and every occurrence of the job that used it sits in
// CreateContainerConfigError for ever. A pod-only watch never sees it terminate, so before this no row
// was ever written — and the screen rendered a definition that "never ran". The archive was silently
// omitting the most common way a job fails.
func TestAPodThatCanNeverStartIsRecorded(t *testing.T) {
	pod := pendingPod("CreateContainerConfigError", `secret "krow-cred-db" not found`, false)

	e, ok := Execution(pod, observed)
	if !ok {
		t.Fatal("a pod stuck in CreateContainerConfigError produced no row")
	}
	// Unknown and not Failed. Unknown already means "nobody will ever know more than this", and the
	// overview gives it its own colour and never folds it into failures — a configuration fault must
	// not read as a reliability problem.
	if e.Phase != archive.PhaseUnknown {
		t.Errorf("phase = %q, want Unknown", e.Phase)
	}
	if e.Reason != "CreateContainerConfigError" {
		t.Errorf("reason = %q", e.Reason)
	}
	// The kubelet's own words are kept, because they carry the one detail nothing else can guess.
	if !strings.Contains(e.Message, "krow-cred-db") {
		t.Errorf("message lost the kubelet's detail: %q", e.Message)
	}
	// And the message has to say what it means, not only what the kubelet said.
	if !strings.Contains(e.Message, "nothing ran") {
		t.Errorf("message does not say the job did not run: %q", e.Message)
	}
	// The run has not finished, and the row must not pretend otherwise: anything computing a
	// duration has to skip it rather than count a zero.
	if e.FinishedAt != nil {
		t.Errorf("FinishedAt = %v, want nil: this run has not finished", e.FinishedAt)
	}
	if e.DurationMS != 0 {
		t.Errorf("DurationMS = %d, want 0", e.DurationMS)
	}
	if e.ExitCode != nil {
		t.Errorf("ExitCode = %v, want nil: no container ever ran", *e.ExitCode)
	}
}

// TestOnlyReasonsTheKubeletReachesAfterTryingProduceARow is the other half, and the one that keeps
// this from being noise.
//
// Every ordinary pod passes through Pending. ContainerCreating and PodInitializing mean "working on
// it", and a row for one of those would put a run in the history a second before it starts — which is
// exactly what the comment on terminalPhase warned about and is still right. The set is closed to
// reasons the kubelet only reports after an attempt has already failed, which is what removes the need
// for a clock this product does not have.
func TestOnlyReasonsTheKubeletReachesAfterTryingProduceARow(t *testing.T) {
	blocking := []string{
		"CreateContainerConfigError",
		"CreateContainerError",
		"ImagePullBackOff",
		"InvalidImageName",
		"ErrImageNeverPull",
	}
	for _, reason := range blocking {
		if _, ok := Execution(pendingPod(reason, "", false), observed); !ok {
			t.Errorf("%s produced no row", reason)
		}
	}

	transient := []string{
		"ContainerCreating",
		"PodInitializing",
		"ErrImagePull", // the first attempt; ImagePullBackOff is what says it has been retried
		"",
	}
	for _, reason := range transient {
		if _, ok := Execution(pendingPod(reason, "", false), observed); ok {
			t.Errorf("%q produced a row; a pod on its way up is not an outcome", reason)
		}
	}
}

// TestABlockedInitContainerIsNamed: krow clones and installs dependencies in init containers, so a
// missing credential or an unreachable index shows up there. Attributing it to the main container
// would send somebody to read the wrong logs.
func TestABlockedInitContainerIsNamed(t *testing.T) {
	e, ok := Execution(pendingPod("CreateContainerConfigError", "", true), observed)
	if !ok {
		t.Fatal("no row")
	}
	if e.FailedContainer != "clone" {
		t.Errorf("FailedContainer = %q, want the init container", e.FailedContainer)
	}
}

// TestABlockedRowIsReplacedByTheRealOutcome is what makes writing a provisional row safe.
//
// The row id derives from the pod UID, so a pod that was blocked and then ran must produce the *same*
// id — the real outcome overwrites the provisional row instead of adding a second one. Without this
// the archive would grow two rows for one pod and the history would double-count.
func TestABlockedRowIsReplacedByTheRealOutcome(t *testing.T) {
	blocked, ok := Execution(pendingPod("ImagePullBackOff", "", false), observed)
	if !ok {
		t.Fatal("no blocked row")
	}
	ran, ok := Execution(terminatedPod(nil), observed)
	if !ok {
		t.Fatal("no terminal row")
	}
	if blocked.ID != ran.ID {
		t.Errorf("blocked id %q and terminal id %q differ; the archive would keep both",
			blocked.ID, ran.ID)
	}
	if ran.Phase == archive.PhaseUnknown {
		t.Error("the terminal row should carry the real outcome, not Unknown")
	}
}

// TestAnUnschedulablePodIsNotRecorded documents a deliberate gap rather than an oversight.
//
// A pod that cannot be placed may become placeable the moment capacity appears, and telling "briefly"
// from "for ever" needs a clock — which this product does not have and must not grow. Recording it
// would mean a row for every pod that waited a second for a node during a rollout.
func TestAnUnschedulablePodIsNotRecorded(t *testing.T) {
	pod := terminatedPod(func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodPending
		p.Status.ContainerStatuses = nil
		p.Status.InitContainerStatuses = nil
		p.Status.Conditions = []corev1.PodCondition{{
			Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
		}}
	})
	if _, ok := Execution(pod, observed); ok {
		t.Error("an unschedulable pod produced a row; without a clock this cannot be distinguished " +
			"from a pod waiting a moment for a node")
	}
}

// Who launched a run is read off the pod, where the launch put it; a pod with no annotation — a
// scheduled occurrence — records nobody.
func TestTheRowRecordsWhoLaunchedTheRun(t *testing.T) {
	launched, _ := Execution(terminatedPod(func(p *corev1.Pod) {
		p.Annotations[emit.AnnotationLaunchedBy] = "alice"
	}), observed)
	if launched.LaunchedBy != "alice" {
		t.Errorf("LaunchedBy = %q, want alice", launched.LaunchedBy)
	}
	if scheduled, _ := Execution(terminatedPod(nil), observed); scheduled.LaunchedBy != "" {
		t.Errorf("a scheduled run records %q as its launcher", scheduled.LaunchedBy)
	}
}
