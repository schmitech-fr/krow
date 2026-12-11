package watch

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	"krow/internal/archive"
	"krow/internal/krow/emit"
)

// This file is about one ordering: the execution row must not sit behind the capture slot.
//
// It did until 2026-09-03, and the cost was measured against a real apiserver rather than argued
// about. With pods deleted on completion the way ARC deletes them, 14 KB of output per pod lost
// nothing; 360 KB lost between 6% and 46% of the runs across five identical passes; and 3.6 MB — an
// ordinary GitHub Actions log — lost about three quarters of them. Not their logs: the runs
// themselves, absent from history with nothing anywhere saying so, because handle wrote the row and
// streamed the logs behind the same four slots and a delivery with no free slot was dropped whole.
//
// Neither obvious remedy worked. Raising the bound to sixteen cleared a fifty-pod burst and halved
// the loss at two hundred, because the mean capture time rose from 1.26 s to 13 s as the apiserver
// saturated. And the resync — the component's only retry mechanism, on purpose — re-delivers *every*
// terminal pod into the same slots, so the runs already archived compete with the ones that never
// were: 34% were still missing after four extra full re-deliveries.
//
// The fix is the ordering and nothing else. No queue, no counter, no backoff: a busy capture pool
// costs a run its logs, and must never cost a run its existence.

// burstSink models the archiver's own ordering rather than counting calls: the row is recorded the
// moment the event arrives, and only a delivery carrying sections goes on to do the slow, bounded
// thing a real log capture does.
//
// Modelled this way because the property under test is exactly the difference between the two
// halves. A sink that blocked on every delivery would make a correct implementation indistinguishable
// from the broken one.
type burstSink struct {
	mu       sync.Mutex
	rows     map[string]bool
	captured map[string]bool
	inFlight int
	peak     int

	// release gates every capture. Closed by the test; left open, captures hang for ever — which
	// is what saturation looks like from in here.
	release chan struct{}
	// delay stands in for the gate when the test wants captures that finish on their own.
	delay time.Duration
}

func newBurstSink() *burstSink {
	return &burstSink{
		rows:     map[string]bool{},
		captured: map[string]bool{},
		release:  make(chan struct{}),
	}
}

func (s *burstSink) OnTerminated(_ context.Context, ev archive.TerminationEvent) error {
	uid := ev.Execution.PodUID
	capture := len(ev.Sections) > 0
	s.mu.Lock()
	s.rows[uid] = true
	if capture {
		s.captured[uid] = true
		s.inFlight++
		if s.inFlight > s.peak {
			s.peak = s.inFlight
		}
	}
	s.mu.Unlock()
	if !capture {
		return nil
	}
	if s.delay > 0 {
		time.Sleep(s.delay)
	} else {
		<-s.release
	}
	s.mu.Lock()
	s.inFlight--
	s.mu.Unlock()
	return nil
}

func (s *burstSink) counts() (rows, captured, inFlight, peak int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rows), len(s.captured), s.inFlight, s.peak
}

// eventually polls until cond holds and fails the test if it never does. Polling rather than a
// channel, because what is being waited on is a goroutine the production code owns and hands out no
// handle to.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestABurstLargerThanTheCaptureBoundStillRecordsEveryRun is the regression test for the loss.
//
// From outside, the failure looked like this: fifty jobs finish within a second of each other, the
// four whose logs happened to be read appear on the Activity screen, and the other forty-six appear
// on no screen at all. Not marked as log-less — absent. The definition page showed a job that had
// never run, the overview counted a quiet hour, and every delivery had been received correctly.
func TestABurstLargerThanTheCaptureBoundStillRecordsEveryRun(t *testing.T) {
	sink := newBurstSink()
	w := &Watcher{Archive: sink, Logger: slog.New(slog.DiscardHandler)}

	const burst = maxConcurrentCaptures * 5
	for i := range burst {
		w.dispatch(t.Context(),
			namedTerminatedPod(fmt.Sprintf("burst-%02d", i), fmt.Sprintf("uid-%02d", i)))
	}

	// Asserted while every capture slot is still held — nothing has been released — so this is
	// the saturated state and not the state after it drained.
	eventually(t, "every run in the burst to be recorded", func() bool {
		rows, _, _, _ := sink.counts()
		return rows == burst
	})
	rows, captured, _, _ := sink.counts()
	if rows != burst {
		t.Fatalf("%d of %d runs were archived while the capture pool was saturated; the rest were "+
			"dropped, which loses the run and not merely its output", rows, burst)
	}
	// And the bound still means something: only the slot-holders read any logs.
	if captured != maxConcurrentCaptures {
		t.Errorf("%d runs had their output read, want %d — the bound on concurrent log streams is "+
			"what stops a burst opening fifty of them at once", captured, maxConcurrentCaptures)
	}
	close(sink.release)
}

// TestConcurrentCapturesNeverExceedTheBound keeps the other half honest. Taking the row out from
// behind the slot must not have widened what the slot governs: unbounded concurrent log streams is
// audit BUG-2, and each one carries a whole job's output through this process.
func TestConcurrentCapturesNeverExceedTheBound(t *testing.T) {
	sink := newBurstSink()
	// Timed rather than gated, so slots are genuinely taken and given back and later deliveries
	// arrive while earlier captures are still running — which is what a resync does to a namespace
	// full of terminal pods.
	sink.delay = 2 * time.Millisecond
	w := &Watcher{Archive: sink, Logger: slog.New(slog.DiscardHandler)}

	for round := range 5 {
		for i := range 40 {
			w.dispatch(t.Context(), namedTerminatedPod(
				fmt.Sprintf("r%d-%02d", round, i), fmt.Sprintf("uid-r%d-%02d", round, i)))
		}
		time.Sleep(3 * time.Millisecond)
	}
	eventually(t, "the captures to drain", func() bool {
		_, _, inFlight, _ := sink.counts()
		return inFlight == 0
	})

	_, captured, _, peak := sink.counts()
	if peak > maxConcurrentCaptures {
		t.Errorf("%d captures ran at once, bound is %d", peak, maxConcurrentCaptures)
	}
	// Without this, a run that captured nothing at all would satisfy the assertion above.
	if captured == 0 {
		t.Fatal("nothing was ever captured, so the bound was never exercised")
	}
}

// TestARunRecordedWithoutItsOutputIsUpgradedByTheDeliveryThatCapturesIt is the pair of properties
// that make the split safe: what a slot-less delivery writes, and what becomes of it afterwards.
//
// It writes LogStateNone and not LogStateMissing — "nobody has read this yet" rather than "the
// output is gone" — because the pod is still there and a later delivery still can. And that later
// delivery has to land on the same row: the archive upserts on pod UID, so two deliveries that
// produced two rows would double somebody's history.
func TestARunRecordedWithoutItsOutputIsUpgradedByTheDeliveryThatCapturesIt(t *testing.T) {
	arc := newFakeArchive()
	w := &Watcher{
		Archive: newTestArchiver(t, arc),
		Logs:    staticLogs{body: "hello\nworld\n"},
		Logger:  slog.New(slog.DiscardHandler),
	}

	// Saturate the capture pool by taking the slots directly, rather than through four hanging
	// streams. What is under test is the decision dispatch makes when there is no slot, and four
	// real hangs would only add ways for this to be flaky.
	for range maxConcurrentCaptures {
		if !w.takeCapture() {
			t.Fatal("could not fill the capture pool")
		}
	}

	pod := terminatedPod(nil)
	w.dispatch(t.Context(), pod)

	row, ok := arc.row(string(pod.UID))
	if !ok {
		t.Fatal("a delivery that could not take a capture slot lost the run entirely: no row, so " +
			"the execution is absent from history rather than recorded without its output")
	}
	if got := arc.state(row.ID); got != archive.LogStateNone {
		t.Errorf("log state = %q, want none: the pod is still there and its output has not been "+
			"read, which is a different thing from output that is gone for good", got)
	}
	if arc.storeCount() != 0 {
		t.Errorf("%d captures were made without holding a slot", arc.storeCount())
	}

	// A slot frees up and the pod is delivered again, which is the resync's whole job.
	w.releaseCapture()
	w.dispatch(t.Context(), pod)
	eventually(t, "the second delivery to capture the output", func() bool {
		return arc.state(row.ID) == archive.LogStateStored
	})
	if n := arc.rowCount(); n != 1 {
		t.Errorf("%d rows for one pod; the upgrade must land on the row the first delivery wrote, "+
			"because the archive upserts on pod UID", n)
	}
}

// TestAPodDeletedBeforeItWasCapturedIsRecordedWithItsOutputMissing is why DeleteFunc exists at all.
//
// The watcher registered Add and Update only, on the reasoning that a deletion tells us nothing new:
// "either it already terminated and was archived, or it never terminated and there is nothing to
// record". The measurement above is what made the first half false — a pod can have terminated and
// not been archived — and ARC is where it bites, because the EphemeralRunner controller deletes a
// runner pod the moment it finishes and there is no later resync to retry against. The run simply
// was not in history, which reads as a run that never happened.
func TestAPodDeletedBeforeItWasCapturedIsRecordedWithItsOutputMissing(t *testing.T) {
	arc := newFakeArchive()
	w := &Watcher{
		Archive: newTestArchiver(t, arc),
		Logs:    staticLogs{body: "there is no container left to read this from"},
		Logger:  slog.New(slog.DiscardHandler),
	}

	pod := terminatedPod(nil)
	w.deleted(t.Context(), pod)

	row, ok := arc.row(string(pod.UID))
	if !ok {
		t.Fatal("a pod deleted before anything archived it left no row: the run is absent from " +
			"history, which is indistinguishable from one that never ran")
	}
	if got := arc.state(row.ID); got != archive.LogStateMissing {
		t.Errorf("log state = %q, want missing: the run happened and its output is gone for good, "+
			"which is the one thing the page can honestly say", got)
	}
	if arc.storeCount() != 0 {
		t.Errorf("%d captures were attempted against a pod that no longer exists", arc.storeCount())
	}
}

// TestADeleteDoesNotForgetOutputThatWasAlreadyStored is the trap on the other side of it.
//
// Every pod is deleted eventually, so DeleteFunc fires for runs that were archived perfectly hours
// earlier — and SetLogState overwrites unconditionally. Without the already-captured check ahead of
// the deletion branch, the TTL controller would walk the namespace once a day and quietly relabel
// every stored log as missing.
func TestADeleteDoesNotForgetOutputThatWasAlreadyStored(t *testing.T) {
	arc := newFakeArchive()
	w := &Watcher{
		Archive: newTestArchiver(t, arc),
		Logs:    staticLogs{body: "hello\n"},
		Logger:  slog.New(slog.DiscardHandler),
	}

	pod := terminatedPod(nil)
	w.dispatch(t.Context(), pod)
	var row archive.Execution
	eventually(t, "the ordinary path to store the output", func() bool {
		e, ok := arc.row(string(pod.UID))
		if !ok {
			return false
		}
		row = e
		return arc.state(row.ID) == archive.LogStateStored
	})

	// Hours later, the TTL controller collects the pod.
	w.deleted(t.Context(), pod)
	if got := arc.state(row.ID); got != archive.LogStateStored {
		t.Errorf("log state after the pod was deleted = %q, want stored: the blob is still in the "+
			"day shard and the page can still show it", got)
	}
}

// TestAPodDeletedWhileStillRunningRecordsNothing is the half of the old reasoning that survives.
//
// A pod removed before it produced an outcome has no outcome to record, and writing one would put a
// run in the history that never ended. Cancellation is the case where somebody deliberately wants a
// running pod recorded, and it has its own path — CaptureNow, which reads the output first because
// it is the one deletion krow knows about in advance.
func TestAPodDeletedWhileStillRunningRecordsNothing(t *testing.T) {
	arc := newFakeArchive()
	w := &Watcher{
		Archive: newTestArchiver(t, arc),
		Logs:    staticLogs{body: "still going"},
		Logger:  slog.New(slog.DiscardHandler),
	}

	running := terminatedPod(func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodRunning
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: emit.ContainerMain,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{
				StartedAt: metav1.Time{Time: born},
			}},
		}}
	})
	w.deleted(t.Context(), running)

	if n := arc.rowCount(); n != 0 {
		t.Errorf("%d rows for a pod deleted while it was still running; the archive would be "+
			"claiming an outcome nothing ever produced", n)
	}
}

// TestADeletionTombstoneIsUnwrappedRatherThanIgnored: an informer that lost its watch reports the
// deletion as a DeletedFinalStateUnknown carrying the last state it held — which, for a pod nobody
// has archived, is the only copy of that run left anywhere. Dropping it would make the loss depend
// on whether the connection happened to survive.
func TestADeletionTombstoneIsUnwrappedRatherThanIgnored(t *testing.T) {
	arc := newFakeArchive()
	w := &Watcher{
		Archive: newTestArchiver(t, arc),
		Logs:    staticLogs{body: "gone"},
		Logger:  slog.New(slog.DiscardHandler),
	}

	pod := terminatedPod(nil)
	w.deleted(t.Context(), cache.DeletedFinalStateUnknown{
		Key: pod.Namespace + "/" + pod.Name, Obj: pod,
	})

	row, ok := arc.row(string(pod.UID))
	if !ok {
		t.Fatal("a tombstone was ignored, so a run was lost because a watch connection dropped")
	}
	if got := arc.state(row.ID); got != archive.LogStateMissing {
		t.Errorf("log state = %q, want missing", got)
	}

	// And a tombstone around something that is not a pod is not a run at all.
	w.deleted(t.Context(), cache.DeletedFinalStateUnknown{Key: "x", Obj: "not a pod"})
	if n := arc.rowCount(); n != 1 {
		t.Errorf("%d rows; something that is not a pod produced one", n)
	}
}

// deleteSpy records whether a delivery said the pod had been deleted.
type deleteSpy struct {
	mu      sync.Mutex
	total   int
	deleted int
}

func (s *deleteSpy) OnTerminated(_ context.Context, ev archive.TerminationEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.total++
	if ev.PodDeleted {
		s.deleted++
	}
	return nil
}

func (s *deleteSpy) counts() (total, deleted int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total, s.deleted
}

// TestADeletionReachesTheArchiveThroughTheInformer is the wiring test the ones above cannot be.
//
// They call deleted() directly, so all of them would still pass if the DeleteFunc registration were
// removed from Run — and a handler nothing is subscribed to is precisely the shape of the bug this
// change is fixing, an ARC run that quietly never reaches the archive. This one goes through the
// real informer against the fake clientset's object tracker, which serves watch, so what is under
// test is the wiring that ships.
func TestADeletionReachesTheArchiveThroughTheInformer(t *testing.T) {
	client := fake.NewClientset()
	spy := &deleteSpy{}
	startWatcher(t, client, spy)

	ctx := context.Background()
	pod := succeededPod("krow-nightly-report-del12345-x1", "pod-del")
	if _, err := client.CoreV1().Pods(watchNS).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create pod: %v", err)
	}
	eventually(t, "the pod to be archived the ordinary way", func() bool {
		total, _ := spy.counts()
		return total >= 1
	})

	if err := client.CoreV1().Pods(watchNS).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete pod: %v", err)
	}
	eventually(t, "the deletion to be delivered to the archive", func() bool {
		_, deleted := spy.counts()
		return deleted >= 1
	})
}
