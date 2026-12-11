package watch

import (
	"context"
	"log/slog"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"krow/internal/archive"
)

// Tests for the dispatch layer between the informer and the archiver.
//
// The property is audit BUG-2's fix: one pod whose log capture hangs must not stall the archiving
// of every other pod. And its safety valve: the same pod delivered twice concurrently — Add racing
// Update, which informers do — must be captured once, because the capture-then-write sequence is
// idempotent between attempts and not during them.

// gatedSink blocks OnTerminated for one named pod and reports every arrival.
type gatedSink struct {
	gate    chan struct{}
	blockOn string
	got     chan string
}

func (s *gatedSink) OnTerminated(_ context.Context, ev archive.TerminationEvent) error {
	if ev.Execution.PodName == s.blockOn {
		<-s.gate
	}
	s.got <- ev.Execution.PodName
	return nil
}

func namedTerminatedPod(name, uid string) *corev1.Pod {
	p := terminatedPod(nil)
	p.Name = name
	p.UID = types.UID(uid)
	return p
}

func TestASlowCaptureDoesNotStallOtherPods(t *testing.T) {
	sink := &gatedSink{gate: make(chan struct{}), blockOn: "slow", got: make(chan string, 8)}
	w := &Watcher{Archive: sink, Logger: slog.New(slog.DiscardHandler)}

	w.dispatch(t.Context(), namedTerminatedPod("slow", "uid-slow"))
	w.dispatch(t.Context(), namedTerminatedPod("quick", "uid-quick"))

	// The quick pod's row lands while the slow pod's capture is still hanging — before this
	// dispatch existed, "quick" waited behind "slow" on the informer goroutine for the whole
	// capture timeout.
	select {
	case name := <-sink.got:
		if name != "quick" {
			t.Fatalf("first archived pod = %q; the slow capture stalled the quick one", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was archived while one capture hung: the stall this exists to remove")
	}

	close(sink.gate)
	select {
	case name := <-sink.got:
		if name != "slow" {
			t.Fatalf("second archived pod = %q, want the released slow one", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the slow pod was never archived after its capture unblocked")
	}
}

func TestTheSamePodIsCapturedOnceWhileInFlight(t *testing.T) {
	sink := &gatedSink{gate: make(chan struct{}), blockOn: "racy", got: make(chan string, 8)}
	w := &Watcher{Archive: sink, Logger: slog.New(slog.DiscardHandler)}

	// Add racing Update: the informer delivers the same pod twice in quick succession.
	w.dispatch(t.Context(), namedTerminatedPod("racy", "uid-racy"))
	w.dispatch(t.Context(), namedTerminatedPod("racy", "uid-racy"))
	close(sink.gate)

	select {
	case <-sink.got:
	case <-time.After(5 * time.Second):
		t.Fatal("the pod was never archived")
	}
	select {
	case <-sink.got:
		t.Fatal("the same in-flight pod was captured twice; the sequence is only idempotent " +
			"between attempts, not during them")
	case <-time.After(200 * time.Millisecond):
		// One capture: the second delivery was dropped and the resync owns the retry.
	}
}
