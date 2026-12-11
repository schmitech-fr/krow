package watch

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// What the watcher says about itself, and why anything says it at all.
//
// The archive is the half of the product with nobody watching it: a UI failure is reported by
// the person looking at the screen, while a watcher that stopped is reported by nothing. It
// has no supervisor by design — there is no queue, no retry loop and no restart, because all
// three would be state on the path between a run happening and a run being recorded. The cost
// of that design is that "stopped" has to be *observable*, and this is that seam. See
// audit finding OBS-1.

// runWatcher starts a watcher and returns it, plus a function that stops it and waits.
func runWatcher(t *testing.T, client *fake.Clientset, sink Sink) (*Watcher, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w := New(client, sink, watchNS, slog.New(slog.DiscardHandler))
	w.Resync = time.Second

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.Run(ctx)
	}()
	stop := func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return w, stop
}

// waitForState polls until the watcher reaches want. Polling rather than a channel because
// Health is a snapshot read by HTTP handlers, and this is the same access the handlers have.
func waitForState(t *testing.T, w *Watcher, want State) Health {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		h := w.Health()
		if h.State == want {
			return h
		}
		if time.Now().After(deadline) {
			t.Fatalf("watcher state = %s, want %s after 10s", h.State, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestTheWatcherReportsWhatItIsDoing walks the three states.
//
// The two that matter are the ones that used to be indistinguishable from a healthy watcher
// with nothing to do: starting for ever (which is what a Role missing `list pods` produces,
// because the informer retries a forbidden LIST rather than failing) and stopped.
func TestTheWatcherReportsWhatItIsDoing(t *testing.T) {
	// Before Run: starting, and stamped — not a zero value, which would be
	// indistinguishable from a watcher stopped at the epoch.
	fresh := New(fake.NewClientset(), newRecorder(), watchNS, slog.New(slog.DiscardHandler))
	if h := fresh.Health(); h.State != Starting {
		t.Errorf("a constructed watcher reports %s, want starting", h.State)
	}
	if fresh.Health().Since.IsZero() {
		t.Error("Health.Since is zero on a constructed watcher; nothing could tell how long " +
			"it had been stuck")
	}

	w, stop := runWatcher(t, fake.NewClientset(), newRecorder())
	running := waitForState(t, w, Running)
	if !w.HasSynced() {
		t.Error("the watcher is running but HasSynced is false")
	}

	stop()
	stopped := waitForState(t, w, Stopped)
	if !stopped.Since.After(running.Since) && !stopped.Since.Equal(running.Since) {
		t.Errorf("Since went backwards on stop: running at %v, stopped at %v",
			running.Since, stopped.Since)
	}
	// A cancelled context is a shutdown, not a fault, and must not be reported as one:
	// /healthz already says the component stopped, and inventing an error would send whoever
	// reads it looking for a bug in a clean exit.
	if stopped.StopErr != "" {
		t.Errorf("a cancelled watcher reports StopErr = %q, want empty", stopped.StopErr)
	}
}

// TestAnUnstartableWatcherReportsWhyItStopped covers the configuration errors.
//
// These mean the process will archive nothing at all, which is the worst version of the
// silent failure — so the state has to be Stopped rather than Starting, and the reason has to
// travel with it. Liveness reads both.
func TestAnUnstartableWatcherReportsWhyItStopped(t *testing.T) {
	w := New(nil, nil, "", slog.New(slog.DiscardHandler))
	if err := w.Run(context.Background()); err == nil {
		t.Fatal("Run accepted a watcher with no client, no sink and no namespace")
	}
	h := w.Health()
	if h.State != Stopped {
		t.Errorf("state = %s after Run returned an error, want stopped", h.State)
	}
	if h.StopErr == "" {
		t.Error("StopErr is empty after Run failed; /healthz would report a stopped watcher " +
			"with no reason")
	}
}

// TestArchivingOutcomesAreCounted is the other silent failure: a watcher that is running,
// delivering, and failing every write.
//
// Nothing else surfaces it. The informer keeps calling the handler, every resync retries, and
// the log fills with identical lines that no aggregate reads — so an archive that has been
// unwritable since Tuesday looks exactly like a quiet week.
func TestArchivingOutcomesAreCounted(t *testing.T) {
	client := fake.NewClientset()
	rec := newRecorder()
	rec.fail = errors.New("archive: no space left on device")

	w, _ := runWatcher(t, client, rec)
	waitForState(t, w, Running)

	pod := succeededPod("krow-nightly-report-abc12345-x7k9p", "pod-1")
	if _, err := client.CoreV1().Pods(watchNS).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create pod: %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	var h Health
	for h = w.Health(); h.Failures == 0; h = w.Health() {
		if time.Now().After(deadline) {
			t.Fatal("a write that failed was never counted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if h.Archived != 0 {
		t.Errorf("Archived = %d with a failing archive, want 0", h.Archived)
	}
	if h.LastFailure == "" {
		t.Error("LastFailure is empty after a failed write; the reason would only be in the log")
	}
	// Still running: a failed write is retried by the next resync and is not a reason to stop.
	if h.State != Running {
		t.Errorf("state = %s after a failed write, want running", h.State)
	}

	// And a write that works is counted separately. Both totals are kept because one without
	// the other cannot distinguish "the archive is broken" from "the disk filled up today".
	rec.mu.Lock()
	rec.fail = nil
	rec.mu.Unlock()
	for h = w.Health(); h.Archived == 0; h = w.Health() {
		if time.Now().After(deadline) {
			t.Fatal("a write that succeeded after the archive recovered was never counted")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
