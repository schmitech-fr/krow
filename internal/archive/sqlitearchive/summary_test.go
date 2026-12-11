package sqlitearchive_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"krow/internal/archive"
	"krow/internal/archive/sqlitearchive"
)

// The batched reads exist to make one page cheaper, which means the only thing that matters
// about them is that they return what the per-key methods return. An optimisation that changes
// the numbers is not an optimisation, and the numbers here are a success rate and a median
// duration that someone will make a decision from.
//
// So this compares the two implementations against the same data rather than asserting
// hand-computed values: Stats and List are the behaviour that shipped, and they are the
// specification.

func TestBatchedStatsAgreeWithPerKeyStats(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	since := time.Now().Add(-7 * 24 * time.Hour).UTC()

	// Three definitions with deliberately different shapes: mixed outcomes, all-success, and
	// one with no executions at all — the last is the case a sparse map has to get right.
	seedExecutions(t, s, "def-mixed", []seedRow{
		{phase: archive.PhaseSucceeded, durationMS: 1000},
		{phase: archive.PhaseSucceeded, durationMS: 3000},
		{phase: archive.PhaseSucceeded, durationMS: 5000},
		{phase: archive.PhaseFailed, durationMS: 500},
		{phase: archive.PhaseUnknown, durationMS: 0},
	})
	seedExecutions(t, s, "def-clean", []seedRow{
		{phase: archive.PhaseSucceeded, durationMS: 2000},
		{phase: archive.PhaseSucceeded, durationMS: 4000},
	})

	keys := []string{"def-mixed", "def-clean", "def-never-run"}
	batched, err := s.StatsBySource(ctx, archive.SourceKindDefinition, keys, since)
	if err != nil {
		t.Fatalf("StatsBySource: %v", err)
	}

	for _, key := range keys {
		want, err := s.Stats(ctx, archive.SourceKindDefinition, key, since)
		if err != nil {
			t.Fatalf("Stats(%s): %v", key, err)
		}
		got := batched[key]

		if got.Total != want.Total || got.Succeeded != want.Succeeded ||
			got.Failed != want.Failed || got.Unknown != want.Unknown {
			t.Errorf("%s counts: batched %+v, per-key %+v", key, got, want)
		}
		if got.MedianDuration != want.MedianDuration {
			t.Errorf("%s median: batched %v, per-key %v", key, got.MedianDuration, want.MedianDuration)
		}
		if got.P95Duration != want.P95Duration {
			t.Errorf("%s p95: batched %v, per-key %v", key, got.P95Duration, want.P95Duration)
		}
		switch {
		case (got.LastFinishedAt == nil) != (want.LastFinishedAt == nil):
			t.Errorf("%s lastFinished presence: batched %v, per-key %v",
				key, got.LastFinishedAt, want.LastFinishedAt)
		case got.LastFinishedAt != nil && !got.LastFinishedAt.Equal(*want.LastFinishedAt):
			t.Errorf("%s lastFinished: batched %v, per-key %v",
				key, *got.LastFinishedAt, *want.LastFinishedAt)
		}
	}

	// A definition with no runs must be absent rather than present-and-zero, because the
	// caller distinguishes the two by presence.
	if _, present := batched["def-never-run"]; present {
		t.Error("a definition with no executions should be absent from the map")
	}
}

func TestBatchedLatestAgreesWithAOneRowList(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	seedExecutions(t, s, "def-a", []seedRow{
		{phase: archive.PhaseSucceeded, durationMS: 1000},
		{phase: archive.PhaseFailed, durationMS: 2000},
	})
	seedExecutions(t, s, "def-b", []seedRow{
		{phase: archive.PhaseSucceeded, durationMS: 1000},
	})

	keys := []string{"def-a", "def-b", "def-none"}
	batched, err := s.LatestBySource(ctx, archive.SourceKindDefinition, keys)
	if err != nil {
		t.Fatalf("LatestBySource: %v", err)
	}

	for _, key := range keys {
		page, err := s.List(ctx, archive.ExecutionQuery{
			SourceKind: archive.SourceKindDefinition, SourceKey: key, Limit: 1,
		})
		if err != nil {
			t.Fatalf("List(%s): %v", key, err)
		}
		got, present := batched[key]
		if len(page.Items) == 0 {
			if present {
				t.Errorf("%s: batched returned a row where List returned none", key)
			}
			continue
		}
		if !present {
			t.Errorf("%s: batched returned no row where List returned %s", key, page.Items[0].ID)
			continue
		}
		if got.ID != page.Items[0].ID {
			t.Errorf("%s: batched latest is %s, List says %s", key, got.ID, page.Items[0].ID)
		}
		if got.Phase != page.Items[0].Phase {
			t.Errorf("%s: phase batched %s, List %s", key, got.Phase, page.Items[0].Phase)
		}
	}
}

// TestBatchedReadsHandleAnEmptyKeySet: the definitions page calls these before it knows whether
// there are any definitions, and an IN () clause is a syntax error in SQLite.
func TestBatchedReadsHandleAnEmptyKeySet(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	stats, err := s.StatsBySource(ctx, archive.SourceKindDefinition, nil, time.Now().Add(-time.Hour))
	if err != nil {
		t.Errorf("StatsBySource with no keys: %v", err)
	}
	if len(stats) != 0 {
		t.Errorf("expected an empty map, got %v", stats)
	}

	latest, err := s.LatestBySource(ctx, archive.SourceKindDefinition, nil)
	if err != nil {
		t.Errorf("LatestBySource with no keys: %v", err)
	}
	if len(latest) != 0 {
		t.Errorf("expected an empty map, got %v", latest)
	}
}

// ---------------------------------------------------------------------------

type seedRow struct {
	phase      archive.Phase
	durationMS int64
}

// seedExecutions writes rows spaced a minute apart so their ULIDs order predictably, which is
// what "latest" means.
func seedExecutions(t *testing.T, s *sqlitearchive.Store, key string, rows []seedRow) {
	t.Helper()
	base := time.Now().UTC().Add(-time.Duration(len(rows)+1) * time.Minute)
	for i, r := range rows {
		created := base.Add(time.Duration(i) * time.Minute)
		finished := created.Add(time.Duration(r.durationMS) * time.Millisecond)
		e := archive.Execution{
			ID:           seedID(created, i),
			SourceKind:   archive.SourceKindDefinition,
			SourceKey:    key,
			SourceName:   key,
			Namespace:    "krow-jobs",
			WorkloadKind: "CronJob",
			WorkloadName: "krow-" + key,
			JobName:      "krow-" + key + "-1",
			JobUID:       key + "-job",
			PodName:      key + "-pod",
			PodUID:       seedID(created, i) + "-pod",
			Trigger:      archive.TriggerScheduled,
			CreatedAt:    created,
			StartedAt:    &created,
			FinishedAt:   &finished,
			DurationMS:   r.durationMS,
			Phase:        r.phase,
			LogState:     archive.LogStateNone,
			ArchivedAt:   finished,
		}
		if err := s.Put(context.Background(), e); err != nil {
			t.Fatalf("seed %s row %d: %v", key, i, err)
		}
	}
}

// seedID is a sortable id built from the row's instant, which is what makes "latest" mean the
// same thing to both implementations. The real archive uses a ULID; the only property either
// query relies on is that lexical order matches creation order.
func seedID(created time.Time, i int) string {
	return fmt.Sprintf("01%013d%04d", created.UnixMilli(), i)
}
