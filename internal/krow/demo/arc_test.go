package demo

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"krow/internal/archive"
	"krow/internal/krow/emit"
	"krow/internal/krow/watch"
)

// The fake ARC's pods are asserted against the *real* mapping and nothing else.
//
// The failure this guards against is the one the Runners screen cannot survive and cannot report:
// a generated pod the observed mapping quietly declines produces no row, no error and no log line,
// and the screen renders the empty state — which is exactly what it renders when the feature is
// broken. So every assertion below goes through watch.ExecutionFor rather than through a fixture
// that agrees with itself.

// anchor is a fixed instant, so the generated history is the same in every run of these tests.
var anchor = time.Date(2026, 9, 4, 12, 0, 0, 0, time.UTC)

// TestEveryGeneratedRunnerPodIsArchivedAsObserved.
//
// Both halves matter. Managed must be false — a pod carrying krow's labels would be filed against
// a definition that does not exist, appear on Activity and be missing from the screen it belongs
// on — and the observed mapping must accept it, which it only does for a pod that has reached a
// terminal state or is blocked in a way it will not recover from.
func TestEveryGeneratedRunnerPodIsArchivedAsObserved(t *testing.T) {
	pods := runnerHistory(ARCNamespace, anchor)
	if len(pods) == 0 {
		t.Fatal("the fake ARC generated no pods at all, so the Runners screen would be empty")
	}
	for _, pod := range pods {
		if watch.Managed(pod) {
			t.Fatalf("pod %s carries krow's own labels, so it would be archived as one of "+
				"krow's jobs rather than as an observed runner", pod.Name)
		}
		if pod.Labels[emit.LabelManagedBy] != "" || pod.Labels[emit.LabelDefinitionID] != "" {
			t.Fatalf("pod %s carries a krow label", pod.Name)
		}
		e, ok := watch.ExecutionFor(pod, anchor)
		if !ok {
			t.Fatalf("pod %s produced no archive row: it is neither terminal nor blocked, so "+
				"the watcher would see it and write nothing", pod.Name)
		}
		if e.SourceKind != archive.SourceKindObserved {
			t.Fatalf("pod %s archived as %q, want %q", pod.Name, e.SourceKind,
				archive.SourceKindObserved)
		}
		if e.PodUID == "" {
			t.Fatalf("pod %s has no UID; the archive upserts on it, so every run would "+
				"collapse onto one row", pod.Name)
		}
	}
}

// TestTheGeneratedRunsGroupUnderThreeScaleSets.
//
// The summary panel groups by the archive's SourceKey, which the mapping builds from ARC's two
// labels. One group would make that panel a table with one row and prove nothing about it.
func TestTheGeneratedRunsGroupUnderThreeScaleSets(t *testing.T) {
	keys := map[string]int{}
	for _, pod := range runnerHistory(ARCNamespace, anchor) {
		e, ok := watch.ExecutionFor(pod, anchor)
		if !ok {
			continue
		}
		keys[e.SourceKey]++
	}
	if len(keys) != len(runnerSets()) {
		t.Fatalf("the runs grouped under %d scale sets, want %d: %v",
			len(keys), len(runnerSets()), keys)
	}
	for _, set := range runnerSets() {
		want := ARCNamespace + "/" + set.name
		if keys[want] == 0 {
			t.Fatalf("no run grouped under %q; the keys were %v", want, keys)
		}
	}
}

// TestTheOutcomeMixCoversWhatTheScreenRendersDifferently.
//
// Successes alone would leave the failure colour, the Unknown colour and the two "there is no
// output" sentences untested by the demo — and those are the cases a reader of this screen has to
// be able to recognise before one happens to them.
func TestTheOutcomeMixCoversWhatTheScreenRendersDifferently(t *testing.T) {
	counts := map[archive.Phase]int{}
	for _, pod := range runnerHistory(ARCNamespace, anchor) {
		e, ok := watch.ExecutionFor(pod, anchor)
		if !ok {
			continue
		}
		counts[e.Phase]++
	}
	for _, phase := range []archive.Phase{
		archive.PhaseSucceeded, archive.PhaseFailed, archive.PhaseUnknown,
	} {
		if counts[phase] == 0 {
			t.Fatalf("no generated run ended %s; the mix was %v", phase, counts)
		}
	}
	// Mostly green, or the screen demonstrates a broken fleet rather than a working one.
	if counts[archive.PhaseSucceeded] <= counts[archive.PhaseFailed]+counts[archive.PhaseUnknown] {
		t.Fatalf("the generated fleet fails more often than it succeeds: %v", counts)
	}
}

// TestAReapedRunnerIsAnOutputThatIsGone.
//
// This is the case the Runners screen has its own sentence for, and the one a demo most needs to
// show: ARC deleted the pod before krow could read it, so the run is recorded and its output is
// not. The assertion is on watch.IsGone, because that is the exact predicate the archiver uses to
// choose LogStateMissing over LogStateFailed — the two states this must not be allowed to swap.
func TestAReapedRunnerIsAnOutputThatIsGone(t *testing.T) {
	pods := runnerHistory(ARCNamespace, anchor)
	var reaped []*corev1.Pod
	objects := make([]runtime.Object, 0, len(pods))
	for _, pod := range pods {
		objects = append(objects, pod)
		if runnerReaped(pod) {
			reaped = append(reaped, pod)
		}
	}
	if len(reaped) == 0 {
		t.Fatal("no generated runner was reaped, so the demo never shows a missing log — " +
			"which is the one caveat an operator most needs to see")
	}

	client := fake.NewClientset(objects...)
	logs := NewLogSource(client, ARCNamespace)

	for _, pod := range reaped {
		_, err := logs.Open(t.Context(), pod.Namespace, pod.Name, arcRunnerContainer)
		if err == nil {
			t.Fatalf("pod %s returned output; a reaped runner has none and the row would "+
				"claim its logs were stored", pod.Name)
		}
		if !watch.IsGone(err) {
			t.Fatalf("pod %s failed with %v, which the archiver records as a capture failure "+
				"rather than as an output that is gone", pod.Name, err)
		}
	}

	// And the ones that were not reaped still read, or the demo would show every runner's output
	// as missing and say nothing about the difference.
	for _, pod := range pods {
		if runnerReaped(pod) || pod.Status.Phase == corev1.PodPending {
			continue
		}
		body, err := logs.Open(t.Context(), pod.Namespace, pod.Name, arcRunnerContainer)
		if err != nil {
			t.Fatalf("pod %s produced no output: %v", pod.Name, err)
		}
		body.Close()
	}
}

// TestTheHistoryIsStableForOneAnchor.
//
// The demo re-seeds on every start while the archive persists across them, so the pod UID has to
// be a function of the run rather than of the boot: the archive upserts on it, and a UID that
// moved would give the demo a second copy of its own history every restart.
func TestTheHistoryIsStableForOneAnchor(t *testing.T) {
	first, second := runnerHistory(ARCNamespace, anchor), runnerHistory(ARCNamespace, anchor)
	if len(first) != len(second) {
		t.Fatalf("two passes produced %d and %d pods", len(first), len(second))
	}
	seen := map[string]bool{}
	for i := range first {
		if first[i].UID != second[i].UID || first[i].Name != second[i].Name {
			t.Fatalf("pod %d differs between passes: %s/%s and %s/%s",
				i, first[i].Name, first[i].UID, second[i].Name, second[i].UID)
		}
		if seen[string(first[i].UID)] {
			t.Fatalf("pod UID %s is used twice; the archive would fold two runs onto one row",
				first[i].UID)
		}
		seen[string(first[i].UID)] = true
	}
}

// TestTheNewestRunnersAreInsideTheDefaultWindow.
//
// The Runners screen opens on 24 hours. A history whose newest run is two days old renders the
// empty state on arrival, which is the same thing the screen shows when nothing works.
func TestTheNewestRunnersAreInsideTheDefaultWindow(t *testing.T) {
	since := anchor.Add(-24 * time.Hour)
	inWindow, missing := 0, 0
	for _, pod := range runnerHistory(ARCNamespace, anchor) {
		e, ok := watch.ExecutionFor(pod, anchor)
		if !ok || e.CreatedAt.Before(since) {
			continue
		}
		inWindow++
		if runnerReaped(pod) {
			missing++
		}
	}
	if inWindow < 3 {
		t.Fatalf("only %d generated runs fall in the default 24-hour window", inWindow)
	}
	if missing == 0 {
		t.Fatal("no reaped runner falls in the default 24-hour window, so the missing-log " +
			"wording is only reachable after changing the window")
	}
}
