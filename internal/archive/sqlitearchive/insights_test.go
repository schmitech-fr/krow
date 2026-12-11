package sqlitearchive_test

import (
	"fmt"
	"testing"
	"time"

	"krow/internal/archive"
)

// The fleet-wide aggregates. Against the real schema, because what breaks in an aggregate is
// the SQL — a bucket expression that truncates the wrong way, a GROUP BY that drops a phase,
// an OFFSET off by one — and a fake would agree with whatever the code did.

// forSource is execution() with the source overridden, for the fleet-wide cases.
func forSource(id, podUID, key, name string, created time.Time, phase archive.Phase) archive.Execution {
	e := execution(id, podUID, created, phase)
	e.SourceKey = key
	e.SourceName = name
	// execution() leaves FinishedAt nil, which is right for its own tests and wrong here:
	// max(finished_at) is what "last run" reads, and a fixture that never finishes cannot
	// exercise it.
	finished := created.Add(time.Duration(e.DurationMS) * time.Millisecond)
	e.FinishedAt = &finished
	return e
}

// TestTotalsCoverEverySourceAndEveryPhase is the difference between the overview and the
// per-definition widget: a pod krow did not create still ran in the cluster the operator is
// looking at, and a screen that silently omits it under-reports the failures.
func TestTotalsCoverEverySourceAndEveryPhase(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	rows := []archive.Execution{
		forSource("01A", "uid-a", "def-1", "alpha", now.Add(-2*time.Hour), archive.PhaseSucceeded),
		forSource("01B", "uid-b", "def-1", "alpha", now.Add(-3*time.Hour), archive.PhaseFailed),
		forSource("01C", "uid-c", "def-2", "beta", now.Add(-4*time.Hour), archive.PhaseSucceeded),
		forSource("01D", "uid-d", "def-2", "beta", now.Add(-5*time.Hour), archive.PhaseUnknown),
		// Outside the window: it must not be counted, or every number on the page is the
		// lifetime number wearing a window's label.
		forSource("01E", "uid-e", "def-1", "alpha", now.Add(-48*time.Hour), archive.PhaseFailed),
	}
	// And one the product never created, which is the case ExecutionStore.Stats cannot see.
	observed := forSource("01F", "uid-f", "", "someone-elses-job", now.Add(-1*time.Hour), archive.PhaseFailed)
	observed.SourceKind = archive.SourceKindObserved
	rows = append(rows, observed)

	for _, e := range rows {
		if err := s.Put(ctx, e); err != nil {
			t.Fatalf("put %s: %v", e.ID, err)
		}
	}

	got, err := s.Totals(ctx, now.Add(-24*time.Hour), archive.UnscopedInsights())
	if err != nil {
		t.Fatalf("totals: %v", err)
	}
	if got.Total != 5 {
		t.Errorf("Total = %d, want 5 (the 48h-old row must be outside the window)", got.Total)
	}
	if got.Succeeded != 2 || got.Failed != 2 || got.Unknown != 1 {
		t.Errorf("succeeded/failed/unknown = %d/%d/%d, want 2/2/1",
			got.Succeeded, got.Failed, got.Unknown)
	}
	if got.Total != got.Succeeded+got.Failed+got.Unknown {
		t.Errorf("the phases do not partition the total: %d vs %d+%d+%d", got.Total,
			got.Succeeded, got.Failed, got.Unknown)
	}
	if got.LastFinishedAt == nil {
		t.Error("LastFinishedAt is nil with finished executions in the window")
	}
}

// TestPercentilesAgreeWithTheOrderedSet checks the two-query OFFSET form against the answer
// read off a sorted list. The fleet-wide path deliberately does not use the same code as the
// per-definition one — it must still produce the same number for the same window, or two
// screens disagree about what "median" means.
func TestPercentilesAgreeWithTheOrderedSet(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	// 20 durations, 100ms..2000ms, inserted out of order so nothing can pass by accident of
	// insertion sequence.
	for i := 20; i >= 1; i-- {
		d := int64(i) * 100
		e := forSource(fmt.Sprintf("01D%02d", i), fmt.Sprintf("uid-d%02d", i),
			"def-1", "alpha", now.Add(-time.Duration(i)*time.Minute), archive.PhaseSucceeded)
		e.DurationMS = d
		if err := s.Put(ctx, e); err != nil {
			t.Fatalf("put: %v", err)
		}
	}

	got, err := s.Totals(ctx, now.Add(-time.Hour), archive.UnscopedInsights())
	if err != nil {
		t.Fatalf("totals: %v", err)
	}
	// The same arithmetic the implementation documents, and the same *indexing*: sorted[n/2]
	// and sorted[n*95/100], zero-based. For 100..2000 in steps of 100 that is sorted[10] and
	// sorted[19] — the 11th and the 20th values. Stated explicitly because the interesting
	// property here is not the number but that both code paths pick the same one.
	wantMedian := 1100 * time.Millisecond // sorted[10]
	wantP95 := 2000 * time.Millisecond    // sorted[19], the largest of the twenty
	if got.MedianDuration != wantMedian {
		t.Errorf("median = %s, want %s", got.MedianDuration, wantMedian)
	}
	if got.P95Duration != wantP95 {
		t.Errorf("p95 = %s, want %s", got.P95Duration, wantP95)
	}
	// A window with no durations must report zero rather than fail: a fresh install has
	// nothing to average, which is not an error.
	empty, err := s.Totals(ctx, now.Add(time.Hour), archive.UnscopedInsights())
	if err != nil {
		t.Fatalf("totals over an empty window: %v", err)
	}
	if empty.Total != 0 || empty.MedianDuration != 0 {
		t.Errorf("an empty window reported %+v, want zeroes", empty)
	}
}

// TestTheTimelineIsContiguousAndAligned is the finding this test exists for: SQL returns only
// buckets that have rows, and a chart drawn from those alone removes the quiet hours — so an
// outage renders as ordinary spacing between bars.
func TestTheTimelineIsContiguousAndAligned(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	// A fixed, hour-aligned anchor. Not time.Now(): the assertion is about alignment, and a
	// clock landing mid-hour is the thing being asserted against.
	anchor := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)

	// Rows in two hours only, six hours apart, so there are empty buckets on both sides and
	// in the middle.
	for i, at := range []time.Time{
		anchor.Add(-6 * time.Hour).Add(11 * time.Minute),
		anchor.Add(-6 * time.Hour).Add(47 * time.Minute),
		anchor.Add(-1 * time.Hour).Add(3 * time.Minute),
	} {
		phase := archive.PhaseSucceeded
		if i == 1 {
			phase = archive.PhaseFailed
		}
		e := forSource(fmt.Sprintf("01T%d", i), fmt.Sprintf("uid-t%d", i), "def-1", "alpha", at, phase)
		if err := s.Put(ctx, e); err != nil {
			t.Fatalf("put: %v", err)
		}
	}

	buckets, err := s.Timeline(ctx, anchor.Add(-8*time.Hour), time.Hour, archive.UnscopedInsights())
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	if len(buckets) < 8 {
		t.Fatalf("got %d buckets over an 8-hour window, want at least 8", len(buckets))
	}

	for i, b := range buckets {
		// Aligned: every bucket starts exactly on the hour.
		if !b.Start.Equal(b.Start.Truncate(time.Hour)) {
			t.Errorf("bucket %d starts at %s, which is not hour-aligned", i, b.Start)
		}
		// Contiguous: no gap, no overlap, no duplicate.
		if i > 0 {
			want := buckets[i-1].Start.Add(time.Hour)
			if !b.Start.Equal(want) {
				t.Errorf("bucket %d starts at %s, want %s — the series has a hole in it",
					i, b.Start, want)
			}
		}
	}

	// And the rows landed in the right buckets, with the two in the same hour summed.
	byStart := map[time.Time]archive.TimeBucket{}
	for _, b := range buckets {
		byStart[b.Start] = b
	}
	six := byStart[anchor.Add(-6*time.Hour).Truncate(time.Hour)]
	if six.Succeeded != 1 || six.Failed != 1 || six.Total() != 2 {
		t.Errorf("the bucket six hours back = %+v, want 1 succeeded and 1 failed", six)
	}
	if one := byStart[anchor.Add(-1*time.Hour).Truncate(time.Hour)]; one.Succeeded != 1 {
		t.Errorf("the bucket one hour back = %+v, want 1 succeeded", one)
	}
	if quiet := byStart[anchor.Add(-4*time.Hour).Truncate(time.Hour)]; quiet.Total() != 0 {
		t.Errorf("a quiet hour = %+v, want a present, zeroed bucket", quiet)
	}
	// A zero step is a caller bug and must not divide by zero.
	if _, err := s.Timeline(ctx, anchor, 0, archive.UnscopedInsights()); err == nil {
		t.Error("Timeline accepted a zero step")
	}
}

// TestLogStatesReportTheArchivesOwnGaps: `missing` and `failed` are output nobody can
// recover, and they are invisible on every per-execution screen because you have to already
// be looking at the run that lost them.
func TestLogStatesReportTheArchivesOwnGaps(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	states := []archive.LogState{
		archive.LogStateStored, archive.LogStateStored,
		archive.LogStateMissing, archive.LogStateFailed, archive.LogStateNone,
	}
	for i, st := range states {
		e := forSource(fmt.Sprintf("01L%d", i), fmt.Sprintf("uid-l%d", i), "def-1", "alpha",
			now.Add(-time.Duration(i+1)*time.Minute), archive.PhaseSucceeded)
		e.LogState = st
		if err := s.Put(ctx, e); err != nil {
			t.Fatalf("put: %v", err)
		}
	}

	got, err := s.LogStates(ctx, now.Add(-time.Hour), archive.UnscopedInsights())
	if err != nil {
		t.Fatalf("log states: %v", err)
	}
	for state, want := range map[archive.LogState]int64{
		archive.LogStateStored:  2,
		archive.LogStateMissing: 1,
		archive.LogStateFailed:  1,
		archive.LogStateNone:    1,
	} {
		if got[state] != want {
			t.Errorf("log state %q = %d, want %d", state, got[state], want)
		}
	}
	// A state with no rows is absent rather than zero, which is what lets the view decide
	// whether "0 expired" is worth a line on the screen.
	if _, present := got[archive.LogStateExpired]; present {
		t.Error("an unused log state appeared in the result")
	}
}

// TestAScopedReaderSeesOnlyItsOwnDurations is SEC-42: the counts honoured the scope and the
// median and p95 beside them did not, so a member restricted to one organisation read a figure
// computed over everyone's runs.
func TestAScopedReaderSeesOnlyItsOwnDurations(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	// Mine run for a second, theirs for an hour: any leak moves the median by orders of magnitude.
	for i := range 3 {
		mine := forSource(fmt.Sprintf("01M%d", i), fmt.Sprintf("uid-m%d", i), "mine", "alpha",
			now.Add(-time.Duration(i+1)*time.Minute), archive.PhaseSucceeded)
		mine.DurationMS = 1000
		theirs := forSource(fmt.Sprintf("01O%d", i), fmt.Sprintf("uid-o%d", i), "theirs", "beta",
			now.Add(-time.Duration(i+1)*time.Minute), archive.PhaseSucceeded)
		theirs.DurationMS = 3_600_000
		for _, e := range []archive.Execution{mine, theirs} {
			if err := s.Put(ctx, e); err != nil {
				t.Fatalf("put %s: %v", e.ID, err)
			}
		}
	}

	got, err := s.Totals(ctx, now.Add(-time.Hour), archive.InsightScope{Restrict: true, Keys: []string{"mine"}})
	if err != nil {
		t.Fatalf("totals: %v", err)
	}
	if got.Total != 3 || got.MedianDuration != time.Second || got.P95Duration != time.Second {
		t.Errorf("scoped to mine: total %d, median %s, p95 %s; want 3, 1s, 1s",
			got.Total, got.MedianDuration, got.P95Duration)
	}

	none, err := s.Totals(ctx, now.Add(-time.Hour), archive.InsightScope{Restrict: true})
	if err != nil {
		t.Fatalf("totals with no source: %v", err)
	}
	if none.Total != 0 || none.MedianDuration != 0 || none.P95Duration != 0 {
		t.Errorf("a reader entitled to nothing read %+v", none)
	}
}
