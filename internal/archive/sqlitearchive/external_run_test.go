package sqlitearchive_test

import (
	"testing"
	"time"

	"krow/internal/archive"
)

// runnerExecution is an ARC runner pod as the watcher files it: observed, owned by an
// EphemeralRunner, and carrying the link back to the Actions run it served. The link is the only
// thing on this row that answers "which run was this" — there is no definition behind it and no
// spec hash to match, which is why losing it is not cosmetic.
func runnerExecution(id, podUID string, created time.Time) archive.Execution {
	e := execution(id, podUID, created, archive.PhaseSucceeded)
	e.SourceKind = archive.SourceKindObserved
	e.SourceKey = ""
	e.SourceName = "krow-runner-abc12"
	e.WorkloadKind = "EphemeralRunner"
	e.WorkloadName = "krow-runner-abc12"
	e.ExternalRunURL = "https://github.com/acme/platform/actions/runs/17542309981"
	e.ExternalRunName = "acme/platform · build"
	return e
}

// TestTheExternalRunLinkRoundTrips.
//
// The column list, the placeholder count and the scan order are three things that must agree, and
// the failure when they do not is a value landing in the neighbouring column rather than an error.
// Both fields are asserted through Get *and* GetByPodUID because the two read paths share a column
// list but not a caller: the watcher resolves the idempotency key with the second one.
//
// The name is stored verbatim, including the separator: the archive does not construct, parse or
// normalise either value — it is handed a display name and an absolute URL by whatever read ARC's
// object, and rewriting either would be inventing a fact.
func TestTheExternalRunLinkRoundTrips(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	e := runnerExecution("01RUNLINK", "pod-uid-runlink", now)
	if err := s.Put(ctx, e); err != nil {
		t.Fatalf("put: %v", err)
	}

	got, err := s.Get(ctx, e.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ExternalRunURL != e.ExternalRunURL {
		t.Errorf("external run url = %q, want %q", got.ExternalRunURL, e.ExternalRunURL)
	}
	if got.ExternalRunName != e.ExternalRunName {
		t.Errorf("external run name = %q, want %q", got.ExternalRunName, e.ExternalRunName)
	}
	// A neighbouring column would only be visibly wrong if something else is read too.
	if got.GitRevision != e.GitRevision || got.WorkloadKind != "EphemeralRunner" {
		t.Errorf("the columns either side moved: revision=%q kind=%q", got.GitRevision, got.WorkloadKind)
	}

	byPod, err := s.GetByPodUID(ctx, e.PodUID)
	if err != nil {
		t.Fatalf("get by pod uid: %v", err)
	}
	if byPod.ExternalRunURL != e.ExternalRunURL || byPod.ExternalRunName != e.ExternalRunName {
		t.Errorf("the watcher's own read path lost the link: url=%q name=%q",
			byPod.ExternalRunURL, byPod.ExternalRunName)
	}
}

// TestARunWithNoExternalCounterpartStoresEmptyAndReadsBackEmpty.
//
// Empty is the normal value, not a gap: a CronJob krow emitted has no forge run behind it, and so
// does every row archived before the columns existed. Worth its own assertion because the write
// path treats emptiness specially — the exception below must not have turned "there is none" into
// something a fresh row cannot express.
func TestARunWithNoExternalCounterpartStoresEmptyAndReadsBackEmpty(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	e := execution("01NOLINK", "pod-uid-nolink", now, archive.PhaseSucceeded)
	if err := s.Put(ctx, e); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, err := s.Get(ctx, e.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ExternalRunURL != "" || got.ExternalRunName != "" {
		t.Errorf("a krow-authored job came back claiming an external run: url=%q name=%q",
			got.ExternalRunURL, got.ExternalRunName)
	}
}

// TestASecondDeliveryWithNoRunLinkDoesNotEraseTheFirstOnes is the whole reason Put carries an
// exception to "the last delivery wins".
//
// The failure it reproduces is silent and is caused by the reliability mechanism itself. Delivery
// to the watcher is at-least-once, and ARC deletes the EphemeralRunner *with* the runner pod — so
// the first delivery resolves the link and every later one (an informer resync, a product restart,
// the DELETE handler) legitimately reads nothing. With a plain `external_run_url=excluded.…` the
// second delivery writes that emptiness through, and the archive quietly loses the only pointer
// back to the Actions run, on a row that is otherwise correct and on a code path whose entire
// purpose is to be harmless. Nothing on any screen would say the link had ever been there.
//
// Both halves are asserted together on purpose. Pinning only the link would pass just as happily
// against an upsert that had stopped updating anything, which would be a far worse bug: a
// redelivery that carries a pod's real outcome has to keep landing.
func TestASecondDeliveryWithNoRunLinkDoesNotEraseTheFirstOnes(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	first := runnerExecution("01REDELIVER", "pod-uid-redeliver", now)
	if err := s.Put(ctx, first); err != nil {
		t.Fatalf("first delivery: %v", err)
	}

	// The resync. Same pod, same row; the EphemeralRunner is gone, so the watcher has nothing to
	// put in either field. Everything else it still reads from the pod.
	second := first
	second.ExternalRunURL = ""
	second.ExternalRunName = ""
	second.Phase = archive.PhaseFailed
	second.Message = "second observation"
	if err := s.Put(ctx, second); err != nil {
		t.Fatalf("second delivery: %v", err)
	}

	got, err := s.Get(ctx, first.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ExternalRunURL != first.ExternalRunURL {
		t.Errorf("the run link was erased by a redelivery: url = %q, want %q",
			got.ExternalRunURL, first.ExternalRunURL)
	}
	if got.ExternalRunName != first.ExternalRunName {
		t.Errorf("the run name was erased by a redelivery: name = %q, want %q",
			got.ExternalRunName, first.ExternalRunName)
	}
	if got.Phase != archive.PhaseFailed || got.Message != "second observation" {
		t.Errorf("the exception leaked into the rest of the row: phase=%q message=%q",
			got.Phase, got.Message)
	}
}

// TestADeliveryThatResolvesTheRunLinkLateStillWritesIt is the same rule read forwards, and it is
// the ordering the watcher actually produces for a krow-emitted job: the execution row is written
// the moment the pod terminates, outside the capture bound, and a second Put upgrades it once the
// output has been read. A rule spelled "never overwrite" rather than "never overwrite with
// nothing" would make the link unwritable on every run whose first delivery could not resolve it.
func TestADeliveryThatResolvesTheRunLinkLateStillWritesIt(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	bare := runnerExecution("01LATELINK", "pod-uid-latelink", now)
	bare.ExternalRunURL = ""
	bare.ExternalRunName = ""
	if err := s.Put(ctx, bare); err != nil {
		t.Fatalf("first delivery: %v", err)
	}

	resolved := runnerExecution("01LATELINK", "pod-uid-latelink", now)
	if err := s.Put(ctx, resolved); err != nil {
		t.Fatalf("second delivery: %v", err)
	}

	got, err := s.Get(ctx, resolved.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ExternalRunURL != resolved.ExternalRunURL || got.ExternalRunName != resolved.ExternalRunName {
		t.Errorf("a later delivery that knew the run could not record it: url=%q name=%q",
			got.ExternalRunURL, got.ExternalRunName)
	}
}

// TestAResyncDoesNotEraseTheGitRevision is the same rule for the commit that ran (audit BUG-35). The
// archiver writes the row when the pod terminates, again with the revision once the clone's output
// is read, and then once per informer resync for as long as the pod exists — mapped from the pod,
// which does not carry the revision. Before the fix the third Put emptied the column.
func TestAResyncDoesNotEraseTheGitRevision(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	terminated := execution("01REVISION", "pod-uid-revision", now, archive.PhaseSucceeded)
	captured := terminated
	captured.GitRevision = "9f1c2e4b7a0d3c5e8f6a1b2c4d7e9f0a1b3c5d7e"
	resync := terminated
	resync.Message = "resync"
	for i, e := range []archive.Execution{terminated, captured, resync} {
		if err := s.Put(ctx, e); err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
	}

	got, err := s.Get(ctx, terminated.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.GitRevision != captured.GitRevision {
		t.Errorf("a resync erased the revision: got %q, want %q", got.GitRevision, captured.GitRevision)
	}
	if got.Message != "resync" {
		t.Errorf("the rest of the row did not follow the last delivery: message = %q", got.Message)
	}
}
