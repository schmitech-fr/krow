package watch

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"krow/internal/archive"
	"krow/internal/krow/emit"
)

// The observed half of the mapping: pods krow did not create and archives anyway.
//
// It exists because runners are ARC's job now. ARC schedules a runner pod, the workflow runs, the
// EphemeralRunner controller deletes the pod, and the run is then nowhere — ARC keeps no history
// and GitHub keeps the workflow's view rather than the pod's. Watching the namespace gives that
// back, and these tests are mostly about the two ways that could quietly stop working: a mapping
// that files somebody else's pod as one of ours, and a grouping that depends on a label another
// project owns.

const arcNS = "arc-runners"

// arcRunnerPod is a pod as ARC produces one, run to completion.
//
// Every label and every reference here was read off gha-runner-scale-set 0.12.1 and the controller
// that consumes it rather than guessed: the chart puts the two scale-set labels on the
// AutoscalingRunnerSet, and resourcebuilder.go copies them down through the EphemeralRunnerSet and
// the EphemeralRunner onto the pod. Note the two that catch people out — the pod's container is
// called "runner" and not "main", and the pod is named after its EphemeralRunner, so the owner
// reference's name and the pod's name are the same string.
func arcRunnerPod(mutate func(*corev1.Pod)) *corev1.Pod {
	started := born.Add(2 * time.Second)
	finished := started.Add(90 * time.Second)
	controller := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "krow-runners-6bd4f-runner-9q2xv",
			Namespace:         arcNS,
			UID:               "arc-pod-uid-1",
			CreationTimestamp: metav1.Time{Time: born},
			Labels: map[string]string{
				LabelARCScaleSetName:          "krow-runners",
				LabelARCScaleSetNamespace:     arcNS,
				"app.kubernetes.io/part-of":   "gha-runner-scale-set",
				"app.kubernetes.io/component": "runner",
				"actions-ephemeral-runner":    "True",
				"pod-template-hash":           "6bd4f",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "actions.github.com/v1alpha1",
				Kind:       "EphemeralRunner",
				Name:       "krow-runners-6bd4f-runner-9q2xv",
				UID:        "ephemeral-runner-uid-1",
				Controller: &controller,
			}},
		},
		Spec: corev1.PodSpec{
			NodeName: "node-7",
			Containers: []corev1.Container{{
				Name:  "runner",
				Image: "ghcr.io/actions/actions-runner@sha256:bbb",
			}},
		},
		Status: corev1.PodStatus{
			Phase:     corev1.PodSucceeded,
			StartTime: &metav1.Time{Time: started},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:    "runner",
				Image:   "ghcr.io/actions/actions-runner@sha256:bbb",
				ImageID: "ghcr.io/actions/actions-runner@sha256:bbb",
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

func TestAnARCRunnerPodBecomesAnObservedRowGroupedByItsScaleSet(t *testing.T) {
	e, ok := ExecutionObserved(arcRunnerPod(nil), observed)
	if !ok {
		t.Fatal("a terminated ARC runner produced no row; the run would exist nowhere at all " +
			"once the EphemeralRunner controller deletes the pod")
	}

	if e.SourceKind != archive.SourceKindObserved {
		t.Errorf("sourceKind = %q, want %q", e.SourceKind, archive.SourceKindObserved)
	}
	// The grouping is the scale set, which is what makes a page of runner history readable
	// instead of one row per ephemeral pod name.
	if e.SourceKey != arcNS+"/krow-runners" {
		t.Errorf("sourceKey = %q, want the scale set's namespace/name", e.SourceKey)
	}
	if e.SourceName != "krow-runners" {
		t.Errorf("sourceName = %q, want the scale set's name", e.SourceName)
	}
	// The owner is the workload. ARC names the pod after its EphemeralRunner, so this is the
	// pod's own name — recorded because it is what the cluster says, not because it groups.
	if e.WorkloadKind != "EphemeralRunner" || e.WorkloadName != "krow-runners-6bd4f-runner-9q2xv" {
		t.Errorf("workload = %s/%s, want the pod's ownerReference",
			e.WorkloadKind, e.WorkloadName)
	}
	if e.JobUID != "ephemeral-runner-uid-1" {
		t.Errorf("jobUID = %q, want the owner's UID", e.JobUID)
	}
	// The archive's upsert key, derived exactly as it is for a krow pod: a re-delivery of an
	// observed pod must overwrite its row rather than add a second one.
	if e.PodUID != "arc-pod-uid-1" {
		t.Errorf("podUID = %q", e.PodUID)
	}
	if again, _ := ExecutionObserved(arcRunnerPod(nil), observed.Add(time.Hour)); again.ID != e.ID {
		t.Errorf("the row id moved between observations (%s then %s); it derives from the pod "+
			"UID precisely so it cannot", e.ID, again.ID)
	}

	if e.Phase != archive.PhaseSucceeded {
		t.Errorf("phase = %q", e.Phase)
	}
	if e.DurationMS != 90_000 {
		t.Errorf("duration = %dms, want 90000", e.DurationMS)
	}
	// The image comes from the pod's first container, because ARC's is called "runner" and
	// krow's own container name would have matched nothing.
	if e.ImageRequested != "ghcr.io/actions/actions-runner@sha256:bbb" {
		t.Errorf("imageRequested = %q; a row that claims a run had no image is worse than "+
			"one that says which image it had", e.ImageRequested)
	}

	// What krow does not know, and must not invent. Each of these would be a plausible value
	// that no cluster ever stated.
	if e.Trigger != archive.TriggerUnknown {
		t.Errorf("trigger = %q; krow did not trigger this and a guess is worse than a gap",
			e.Trigger)
	}
	if e.SpecHash != "" {
		t.Errorf("specHash = %q, but there is no spec; drift detection would compare against "+
			"a definition that does not exist", e.SpecHash)
	}
	if e.SourceGeneration != 0 {
		t.Errorf("sourceGeneration = %d, but nothing was applied", e.SourceGeneration)
	}
	if len(e.Parameters) != 0 || len(e.Options) != 0 {
		t.Errorf("parameters/options = %v/%v; nobody declared any", e.Parameters, e.Options)
	}
}

// TestARunnerWithNoScaleSetLabelsIsStillArchived is the rule the whole design turns on:
// **the label is enrichment and never selection.**
//
// ARC's own --excludeLabelPropagationPrefixes can strip both labels off a runner pod, and ARC is
// free to rename them in any release. If either of those decided whether a row exists, the day it
// happened the runner history would go empty — and an empty tab reads as "nothing ran", not as
// "krow lost the thread". Selection is by namespace, which is a rule krow owns.
func TestARunnerWithNoScaleSetLabelsIsStillArchived(t *testing.T) {
	stripped := arcRunnerPod(func(p *corev1.Pod) {
		delete(p.Labels, LabelARCScaleSetName)
		delete(p.Labels, LabelARCScaleSetNamespace)
	})

	e, ok := ExecutionObserved(stripped, observed)
	if !ok {
		t.Fatal("a runner with no scale-set labels produced no row: the grouping key decided " +
			"whether the run was recorded, which is exactly the coupling this must not have")
	}
	if e.SourceKind != archive.SourceKindObserved {
		t.Errorf("sourceKind = %q", e.SourceKind)
	}
	// Grouped under the owner instead — less useful and still true, which is the trade.
	if e.SourceKey != arcNS+"/krow-runners-6bd4f-runner-9q2xv" {
		t.Errorf("sourceKey = %q, want the owner reference's name", e.SourceKey)
	}
	if e.Phase != archive.PhaseSucceeded || e.DurationMS != 90_000 {
		t.Errorf("the outcome changed with the labels: %s / %dms", e.Phase, e.DurationMS)
	}
}

// And with no owner either. A bare pod somebody applied by hand into the observed namespace is
// still a run that happened, and the pod is the most specific thing left to call it.
func TestAnUnownedPodInAnObservedNamespaceIsGroupedUnderItself(t *testing.T) {
	bare := arcRunnerPod(func(p *corev1.Pod) {
		p.Labels = nil
		p.OwnerReferences = nil
	})

	e, ok := ExecutionObserved(bare, observed)
	if !ok {
		t.Fatal("a terminated pod with no labels and no owner produced no row")
	}
	if e.SourceKey != arcNS+"/krow-runners-6bd4f-runner-9q2xv" || e.SourceName != "krow-runners-6bd4f-runner-9q2xv" {
		t.Errorf("source = %q/%q, want the pod's own namespace/name", e.SourceKey, e.SourceName)
	}
	if e.WorkloadKind != "Pod" {
		t.Errorf("workloadKind = %q, want Pod for a pod nothing owns", e.WorkloadKind)
	}
}

// The key takes the *label's* namespace and not the pod's, because the two can differ — which is
// the only reason ARC publishes the namespace as a label at all.
func TestTheScaleSetKeyUsesTheScaleSetsOwnNamespace(t *testing.T) {
	elsewhere := arcRunnerPod(func(p *corev1.Pod) {
		p.Labels[LabelARCScaleSetNamespace] = "arc-systems"
	})
	e, _ := ExecutionObserved(elsewhere, observed)
	if e.SourceKey != "arc-systems/krow-runners" {
		t.Errorf("sourceKey = %q, want the scale set's namespace and not the pod's", e.SourceKey)
	}
}

// TestTheTwoMappingsAreDisjointAndTotal.
//
// Disjoint because a run must be attributed once: a krow job filed as observed loses its
// definition's history, and an ARC runner filed against a definition invents one. Total because
// the dispatcher has only these two doors, and a pod neither accepts is a run that vanishes.
//
// The partition is on the pod's content — Managed — and deliberately not on which informer
// delivered it, so a krow job that ends up in the observed namespace is still filed against its
// definition and a stray pod in the jobs namespace is still not.
func TestTheTwoMappingsAreDisjointAndTotal(t *testing.T) {
	for name, pod := range map[string]*corev1.Pod{
		"a krow job":                     terminatedPod(nil),
		"an ARC runner":                  arcRunnerPod(nil),
		"a krow job in ARC's namespace":  terminatedPod(func(p *corev1.Pod) { p.Namespace = arcNS }),
		"an ARC runner in krow's":        arcRunnerPod(func(p *corev1.Pod) { p.Namespace = "krow-jobs" }),
		"a pod carrying half our labels": terminatedPod(func(p *corev1.Pod) { delete(p.Labels, emit.LabelDefinitionID) }),
	} {
		_, managed := Execution(pod, observed)
		_, unmanaged := ExecutionObserved(pod, observed)
		switch {
		case managed && unmanaged:
			t.Errorf("%s: both mappings accepted it, so the run would be attributed twice", name)
		case !managed && !unmanaged:
			t.Errorf("%s: neither mapping accepted it, so the run would be archived nowhere", name)
		}
	}

	// And the specific pairing, stated rather than implied by the loop above.
	if _, ok := ExecutionObserved(terminatedPod(nil), observed); ok {
		t.Error("the observed mapping accepted a krow pod; its run would lose its definition")
	}
	if _, ok := Execution(arcRunnerPod(nil), observed); ok {
		t.Error("the krow mapping accepted an ARC runner; it would be attributed to a " +
			"definition that does not exist")
	}
}

// A pod with no UID is refused by both, for the reason Managed already gives: PodUID is the
// archive's upsert key, so every UID-less pod would collapse onto one row and each run would
// overwrite the last. The fake cluster is where these come from — a real apiserver always assigns
// one — and it has bitten this package twice before.
func TestAPodWithNoUIDIsRefusedByBothMappings(t *testing.T) {
	if _, ok := Execution(terminatedPod(func(p *corev1.Pod) { p.UID = "" }), observed); ok {
		t.Error("the krow mapping accepted a pod with no UID")
	}
	if _, ok := ExecutionObserved(arcRunnerPod(func(p *corev1.Pod) { p.UID = "" }), observed); ok {
		t.Error("the observed mapping accepted a pod with no UID; every such pod would " +
			"collapse onto one archive row and each run would overwrite the last")
	}
	if _, ok := ExecutionFor(arcRunnerPod(func(p *corev1.Pod) { p.UID = "" }), observed); ok {
		t.Error("the dispatcher accepted a pod with no UID")
	}
}

// TestAForeignPodIsNotCancellable.
//
// Cancelling is a delete, and krow holds a delete grant for the pods it emitted and for nothing
// else. Offering to stop an ARC runner would be a button that answers 403 — in a namespace whose
// lifecycle belongs to a controller that would reconcile the runner straight back. Observation is
// read-only, which is what makes it safe to point at somebody else's namespace at all.
func TestAForeignPodIsNotCancellable(t *testing.T) {
	running := arcRunnerPod(func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodRunning
		p.Status.ContainerStatuses[0].State = corev1.ContainerState{
			Running: &corev1.ContainerStateRunning{StartedAt: metav1.Time{Time: born}},
		}
		// The label the Job controller writes, forged: CaptureNow selects on it at the
		// apiserver, so this is the pod that would be reached if the Managed check went away.
		p.Labels["job-name"] = "krow-nightly-report-1770000000"
	})

	if _, ok := ExecutionCancelled(running, observed); ok {
		t.Error("ExecutionCancelled accepted a pod krow did not emit")
	}

	// And through the real path, which is the one a cancel actually takes.
	rec := newRecorder()
	w := &Watcher{
		Client:  fake.NewClientset(running),
		Archive: rec,
		// No log source: nothing here is captured, which is the assertion.
		Logger: slog.New(slog.DiscardHandler),
	}
	captured, err := w.CaptureNow(context.Background(), arcNS, "krow-nightly-report-1770000000")
	if err != nil {
		t.Fatalf("CaptureNow: %v", err)
	}
	if captured != 0 {
		t.Errorf("captured %d foreign pods; cancelling must not reach a pod krow cannot delete",
			captured)
	}
	if len(rec.all()) != 0 {
		t.Error("a foreign pod was archived by a cancellation krow had no business performing")
	}
}

// TestANamespaceCannotBeBothWatchedAndObserved.
//
// Two informers on one namespace with two different selectors means every pod delivered twice
// under two different mappings. The upsert keys on the pod UID, so the row an operator ends up
// seeing is whichever mapping wrote last — and it changes between resyncs, while every figure on
// the overview is counted from those rows. Refused at startup, with the namespace named.
func TestANamespaceCannotBeBothWatchedAndObserved(t *testing.T) {
	for name, w := range map[string]*Watcher{
		"the jobs namespace": {
			Client: fake.NewClientset(), Archive: newRecorder(), Namespace: watchNS,
			ObservedNamespaces: []string{watchNS},
			Logger:             slog.New(slog.DiscardHandler),
		},
		"an extra namespace": {
			Client: fake.NewClientset(), Archive: newRecorder(), Namespace: watchNS,
			ExtraNamespaces:    []string{"krow-runners"},
			ObservedNamespaces: []string{"krow-runners"},
			Logger:             slog.New(slog.DiscardHandler),
		},
		"named twice in the observed list": {
			Client: fake.NewClientset(), Archive: newRecorder(), Namespace: watchNS,
			ObservedNamespaces: []string{arcNS, arcNS},
			Logger:             slog.New(slog.DiscardHandler),
		},
		"an empty observed namespace": {
			Client: fake.NewClientset(), Archive: newRecorder(), Namespace: watchNS,
			ObservedNamespaces: []string{""},
			Logger:             slog.New(slog.DiscardHandler),
		},
	} {
		err := w.Run(context.Background())
		if err == nil {
			t.Errorf("%s: Run accepted a configuration that watches one namespace twice", name)
			continue
		}
		// Errors name the object and the fix. A refusal that does not say which namespace
		// sends somebody to diff two flag values by eye.
		if name != "an empty observed namespace" && !strings.Contains(err.Error(), w.ObservedNamespaces[0]) {
			t.Errorf("%s: the refusal does not name the namespace: %v", name, err)
		}
		if h := w.Health(); h.State != Stopped || h.StopErr == "" {
			t.Errorf("%s: a watcher that refused its configuration reports %s/%q; it will "+
				"archive nothing and /healthz has to be able to say so", name, h.State, h.StopErr)
		}
	}
}

// TestAnObservedNamespaceIsArchivedWholesaleAndKrowsIsNot drives both informers through the fake
// clientset, which is a real object tracker and serves watch — so the wiring under test is the
// wiring that ships.
//
// The two halves are one test on purpose. Separately, each passes for the wrong reason: an
// observed watch that also matched krow's selector would look right, and a krow watch that had
// quietly lost its selector would too.
func TestAnObservedNamespaceIsArchivedWholesaleAndKrowsIsNot(t *testing.T) {
	foreignInKrowsNamespace := arcRunnerPod(func(p *corev1.Pod) {
		p.Namespace = watchNS
		p.Name = "someone-elses-pod"
		p.UID = types.UID("pod-foreign")
		p.Labels = map[string]string{"app": "not-krow"}
		p.OwnerReferences = nil
	})
	client := fake.NewClientset(
		succeededPod("krow-nightly-report-abc12345-x7k9p", "pod-ours"),
		arcRunnerPod(nil),
		foreignInKrowsNamespace,
	)
	rec := newRecorder()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	w := New(client, rec, watchNS, slog.New(slog.DiscardHandler))
	w.ObservedNamespaces = []string{arcNS}
	w.Resync = time.Second
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := w.Run(ctx); err != nil && ctx.Err() == nil {
			t.Errorf("watcher stopped with an error: %v", err)
		}
	}()
	t.Cleanup(func() { cancel(); <-done })

	rows := rec.waitForRows(t, 2)
	// Nothing else was on its way.
	time.Sleep(300 * time.Millisecond)

	byUID := map[string]archive.Execution{}
	for _, r := range rec.all() {
		byUID[r.PodUID] = r
	}
	if got, ok := byUID["pod-ours"]; !ok {
		t.Error("krow's own pod was not archived; adding a second namespace set must not " +
			"change what the first one does")
	} else if got.SourceKind != archive.SourceKindDefinition || got.SourceKey != "01DEF" {
		t.Errorf("krow's pod was filed as %s/%s", got.SourceKind, got.SourceKey)
	}
	if got, ok := byUID["arc-pod-uid-1"]; !ok {
		t.Error("the ARC runner was not archived, which is the whole point of the observed " +
			"namespace: it carries no krow label, so a selector would have matched nothing")
	} else if got.SourceKind != archive.SourceKindObserved {
		t.Errorf("the ARC runner was filed as %q", got.SourceKind)
	}
	if _, ok := byUID["pod-foreign"]; ok {
		t.Error("a foreign pod in krow's own namespace was archived; that namespace is still " +
			"label-filtered at the apiserver and observing another one must not widen it")
	}
	if len(rows) != 2 {
		t.Errorf("archived %d rows, want exactly 2", len(rows))
	}

	// All informers synced, and the readiness answer says so by naming nothing.
	if h := w.Health(); len(h.Unsynced) != 0 {
		t.Errorf("Health.Unsynced = %v after both caches synced", h.Unsynced)
	}
	if !w.HasSynced() {
		t.Error("HasSynced is false with both informers synced")
	}
}
