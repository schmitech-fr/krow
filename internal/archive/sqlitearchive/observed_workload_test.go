package sqlitearchive_test

import (
	"strings"
	"testing"
	"time"

	"krow/internal/archive"
)

// TestAnObservedPodKeepsTheClusterSWorkloadKindAndKrowSOwnStaysConstrained.
//
// The half of `observed` that was never in the schema. `source_kind` has admitted 'observed' since
// archive/0001 — "nobody in this product created it, it was found by watching the cluster" — while
// `workload_kind` was still `IN ('CronJob', 'Job')`, the two kinds krow itself emits. Every pod krow
// did not create was therefore refused at the insert:
//
//	put execution …: constraint failed: CHECK constraint failed:
//	workload_kind IN ('CronJob', 'Job') (275)
//
// which on a real cluster read as "0 archived · 49 write failures". Nothing caught it because no
// test ever put an observed row through the real store — the fakes elsewhere have no CHECK
// constraints, so they cannot refuse anything.
//
// Both halves are asserted in one test on purpose. Widening the constraint is easy; widening it
// only for the rows that need it is the actual rule, and a test that checked only the first half
// would pass just as happily against a CHECK that had simply been deleted.
func TestAnObservedPodKeepsTheClustersWorkloadKindAndKrowsOwnStaysConstrained(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	// An ARC runner pod: owned by an EphemeralRunner, which is a custom resource this product
	// could not have enumerated in a CHECK even if it wanted to.
	e := execution("01OBSERVED", "pod-uid-observed", now, archive.PhaseSucceeded)
	e.SourceKind = archive.SourceKindObserved
	e.SourceKey = "" // NULL when observed: nothing in krow claims this workload
	e.SourceName = "krow-runner-abc12"
	e.WorkloadKind = "EphemeralRunner"
	e.WorkloadName = "krow-runner-abc12"

	if err := s.Put(ctx, e); err != nil {
		t.Fatalf("an observed pod owned by an EphemeralRunner must be archivable: %v", err)
	}

	got, err := s.Get(ctx, e.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.SourceKind != archive.SourceKindObserved {
		t.Errorf("source kind = %q, want %q", got.SourceKind, archive.SourceKindObserved)
	}
	// Read back, not merely accepted: a constraint change that silently normalised the value
	// would lose the one fact an observed row exists to carry.
	if got.WorkloadKind != "EphemeralRunner" {
		t.Errorf("workload kind = %q, want %q", got.WorkloadKind, "EphemeralRunner")
	}

	// An unowned pod, which the watcher records as owning itself. Same rule, and the value most
	// likely to be mistaken for a default.
	bare := execution("01BAREPOD", "pod-uid-bare", now, archive.PhaseFailed)
	bare.SourceKind = archive.SourceKindObserved
	bare.SourceKey = ""
	bare.WorkloadKind = "Pod"
	bare.WorkloadName = bare.PodName
	if err := s.Put(ctx, bare); err != nil {
		t.Fatalf("an unowned observed pod must be archivable: %v", err)
	}

	// The other direction, which is why the constraint is conditional rather than dropped. A row
	// krow claims to have emitted itself is a CronJob or a Job; anything else is a bug in the
	// emitter or in the watcher's mapping, and this table is the last place it could be caught.
	bad := execution("01BOGUS", "pod-uid-bogus", now, archive.PhaseSucceeded)
	bad.WorkloadKind = "EphemeralRunner" // with SourceKindDefinition, from the helper
	err = s.Put(ctx, bad)
	if err == nil {
		t.Fatal("a krow.definition row whose workload is neither a CronJob nor a Job must still be refused")
	}
	if !strings.Contains(err.Error(), "CHECK constraint failed") {
		t.Errorf("refusal should come from the CHECK, got: %v", err)
	}
}
