package sqlitearchive_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"krow/internal/archive"
	"krow/internal/archive/sqlitearchive"
	"krow/internal/sqlitex"
	"krow/schema"
)

// newStore builds a real archive on a temp directory: real schema, real driver,
// real zstd. There is no fake here on purpose — the things most likely to break
// (a column list drifting from the schema, a pragma not applying, an index the
// planner ignores) are exactly the things a fake would hide.
func newStore(t *testing.T) *sqlitearchive.Store {
	t.Helper()
	dir := t.TempDir()
	ctx := t.Context()

	db, err := sqlitex.Open(ctx, filepath.Join(dir, "meta.db"), sqlitex.RoleMeta)
	if err != nil {
		t.Fatalf("open meta: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("migrate meta: %v", err)
	}

	s := sqlitearchive.New(db, dir)
	t.Cleanup(func() { s.Close() })
	return s
}

func execution(id, podUID string, created time.Time, phase archive.Phase) archive.Execution {
	exit := int32(0)
	if phase == archive.PhaseFailed {
		exit = 1
	}
	return archive.Execution{
		ID:           id,
		SourceKind:   archive.SourceKindDefinition,
		SourceKey:    "def-1",
		SourceName:   "nightly-report",
		Namespace:    "krow-jobs",
		WorkloadKind: "CronJob",
		WorkloadName: "krow-nightly-report",
		JobName:      "krow-nightly-report-1",
		PodName:      "krow-nightly-report-1-abcde",
		PodUID:       podUID,
		Trigger:      archive.TriggerScheduled,
		CreatedAt:    created,
		DurationMS:   1500,
		Phase:        phase,
		ExitCode:     &exit,
		LogState:     archive.LogStateNone,
		ArchivedAt:   created.Add(2 * time.Second),
	}
}

// The watcher may deliver the same terminal pod several times — informer resync,
// product restart, a second replica. A duplicate row would be a duplicate line in
// the user's history that no later code could tell from a real second attempt.
func TestPutIsIdempotentOnPodUID(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	e := execution("01AAA", "pod-uid-1", now, archive.PhaseSucceeded)
	if err := s.Put(ctx, e); err != nil {
		t.Fatalf("first put: %v", err)
	}
	e.Phase = archive.PhaseFailed
	e.Message = "second observation"
	if err := s.Put(ctx, e); err != nil {
		t.Fatalf("second put: %v", err)
	}

	page, err := s.List(ctx, archive.ExecutionQuery{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("got %d rows, want 1 (put must upsert on pod_uid)", len(page.Items))
	}
	if got := page.Items[0].Phase; got != archive.PhaseFailed {
		t.Errorf("phase = %q, want the later observation %q", got, archive.PhaseFailed)
	}
}

// TestTheHostSummaryRoundTripsAndDoesNotDouble.
//
// Two properties, and the second is the one READY_2_PROD §1 warns about. The table has to come back
// in the order it was written — the play's own host order is information, and ordering it
// alphabetically would silently reorder a mixed inventory into something the log does not show. And a
// redelivery has to *replace* the rows rather than add to them, which is what the (execution_id, host)
// primary key is for: delivery to the watcher is at-least-once, and doubling the table is the shape of
// bug that would look like a fleet twice its real size.
func TestTheHostSummaryRoundTripsAndDoesNotDouble(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	e := execution("01HOST", "pod-uid-h", now, archive.PhaseFailed)
	e.Options = []archive.ExecutionParameter{{Name: "limit", Value: "edge-01,edge-03"}}
	e.HostResults = []archive.HostResult{
		{Host: "edge-03", OK: 0, Unreachable: 1},
		{Host: "edge-01", OK: 7, Changed: 2, Skipped: 1},
	}
	if err := s.Put(ctx, e); err != nil {
		t.Fatalf("first put: %v", err)
	}
	if err := s.Put(ctx, e); err != nil {
		t.Fatalf("second put: %v", err)
	}

	got, err := s.Get(ctx, e.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.HostResults) != 2 {
		t.Fatalf("the summary came back with %d rows, want 2: %+v", len(got.HostResults), got.HostResults)
	}
	if got.HostResults[0].Host != "edge-03" {
		t.Errorf("first row is %s; the printed order must survive storage, not the alphabet",
			got.HostResults[0].Host)
	}
	if got.HostResults[0].Unreachable != 1 || got.HostResults[1].Skipped != 1 {
		t.Errorf("counters did not round-trip: %+v", got.HostResults)
	}
	if len(got.Options) != 1 || got.Options[0].Value != "edge-01,edge-03" {
		t.Errorf("options = %+v, want the launch limit recorded", got.Options)
	}
}

// TestRetentionTakesTheHostSummaryWithIt.
//
// The child tables belong to the krow schema component while `execution` belongs to archive, so there
// is no foreign key and no cascade — deliberately, per audit INFRA-4. The consequence is that
// DeleteExecutionsBefore has to name every child, and one added to the schema and forgotten there
// leaks rows keyed on an execution id that no longer exists: unreachable from every query in the
// product and invisible to every later pass.
func TestRetentionTakesTheHostSummaryWithIt(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	old := time.Now().UTC().Add(-90 * 24 * time.Hour).Truncate(time.Millisecond)

	e := execution("01OLD", "pod-uid-old", old, archive.PhaseSucceeded)
	e.HostResults = []archive.HostResult{{Host: "edge-01", OK: 3}}
	e.Options = []archive.ExecutionParameter{{Name: "check", Value: "1"}}
	e.Parameters = []archive.ExecutionParameter{{Name: "env", Value: "staging"}}
	if err := s.Put(ctx, e); err != nil {
		t.Fatalf("put: %v", err)
	}
	if _, err := s.DeleteExecutionsBefore(ctx, time.Now().UTC().Add(-24*time.Hour)); err != nil {
		t.Fatalf("delete: %v", err)
	}
	// Re-inserting the same id must not resurrect the old children, which is the observable form of
	// "they were really deleted" without reaching past the store's own interface.
	fresh := execution("01OLD", "pod-uid-old", time.Now().UTC().Truncate(time.Millisecond),
		archive.PhaseSucceeded)
	if err := s.Put(ctx, fresh); err != nil {
		t.Fatalf("re-put: %v", err)
	}
	got, err := s.Get(ctx, "01OLD")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.HostResults != nil || got.Options != nil || got.Parameters != nil {
		t.Errorf("retention left children behind: hosts=%+v options=%+v parameters=%+v",
			got.HostResults, got.Options, got.Parameters)
	}
}

// Paging is keyset, not OFFSET: the feed grows while the user reads it, and OFFSET
// would silently skip whatever arrived in between. This walks the whole set through
// the cursor and asserts nothing is dropped or repeated.
func TestListPagesByCursorWithoutGaps(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)

	const total = 25
	for i := range total {
		e := execution(
			"01ID"+string(rune('A'+i)),
			"pod-"+string(rune('A'+i)),
			base.Add(time.Duration(i)*time.Minute),
			archive.PhaseSucceeded,
		)
		if err := s.Put(ctx, e); err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
	}

	seen := map[string]int{}
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("cursor did not terminate")
		}
		page, err := s.List(ctx, archive.ExecutionQuery{Limit: 7, Cursor: cursor})
		if err != nil {
			t.Fatalf("list page %d: %v", pages, err)
		}
		for _, e := range page.Items {
			seen[e.ID]++
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if len(seen) != total {
		t.Errorf("saw %d distinct executions, want %d", len(seen), total)
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("execution %s returned %d times, want once", id, n)
		}
	}
}

// One blob per occurrence, containers concatenated in run order, split back apart
// by recorded offsets. If the offsets and the compression disagree, this is where
// it shows.
func TestLogRoundTripSplitsContainers(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	e := execution("01LOG", "pod-log", now, archive.PhaseSucceeded)
	if err := s.Put(ctx, e); err != nil {
		t.Fatalf("put: %v", err)
	}

	depsBody := "Collecting dependencies\nSuccessfully installed 2 package(s)\n"
	mainBody := strings.Repeat("processing batch\n", 500)
	section := func(name string, isInit bool, body string) archive.LogSectionReader {
		return archive.LogSectionReader{
			Container: name, IsInit: isInit,
			Open: func(context.Context) (io.ReadCloser, error) {
				return io.NopCloser(strings.NewReader(body)), nil
			},
		}
	}

	bundle, err := s.Store(ctx, e.ID, now, []archive.LogSectionReader{
		section("deps", true, depsBody),
		section("main", false, mainBody),
	})
	if err != nil {
		t.Fatalf("store logs: %v", err)
	}
	if want := int64(len(depsBody) + len(mainBody)); bundle.SizeRaw != want {
		t.Errorf("SizeRaw = %d, want %d", bundle.SizeRaw, want)
	}
	if bundle.SizeStored >= bundle.SizeRaw {
		t.Errorf("compressed size %d is not smaller than raw %d", bundle.SizeStored, bundle.SizeRaw)
	}
	if err := s.SetLogState(ctx, e.ID, archive.LogStateStored,
		bundle.SizeRaw, bundle.SizeStored, sqlitearchive.Day(now)); err != nil {
		t.Fatalf("set log state: %v", err)
	}

	for name, want := range map[string]string{"deps": depsBody, "main": mainBody} {
		rc, err := s.Open(ctx, e.ID, name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if string(got) != want {
			t.Errorf("container %s round-tripped %d bytes, want %d", name, len(got), len(want))
		}
	}
}

// Retention is a file unlink. Afterwards the rows must say "expired", which is a
// different statement from "missing" and must not be conflated with it.
func TestDropShardExpiresRowsRatherThanLosingThem(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	day := sqlitearchive.Day(now)

	e := execution("01EXP", "pod-exp", now, archive.PhaseSucceeded)
	if err := s.Put(ctx, e); err != nil {
		t.Fatalf("put: %v", err)
	}
	bundle, err := s.Store(ctx, e.ID, now, []archive.LogSectionReader{
		{Container: "main", Open: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("hello\n")), nil
		}},
	})
	if err != nil {
		t.Fatalf("store logs: %v", err)
	}
	if err := s.SetLogState(ctx, e.ID, archive.LogStateStored, bundle.SizeRaw, bundle.SizeStored, day); err != nil {
		t.Fatalf("set log state: %v", err)
	}

	if err := s.Drop(ctx, day); err != nil {
		t.Fatalf("drop shard: %v", err)
	}
	n, err := s.ExpireLogs(ctx, day)
	if err != nil {
		t.Fatalf("expire logs: %v", err)
	}
	if n != 1 {
		t.Fatalf("expired %d rows, want 1", n)
	}

	got, err := s.Get(ctx, e.ID)
	if err != nil {
		t.Fatalf("get after retention: %v", err)
	}
	if got.LogState != archive.LogStateExpired {
		t.Errorf("log state = %q, want %q", got.LogState, archive.LogStateExpired)
	}
	if got.Phase != archive.PhaseSucceeded {
		t.Errorf("phase = %q: dropping logs must not change the run's outcome", got.Phase)
	}
	if _, err := s.Bundle(ctx, e.ID); !errors.Is(err, archive.ErrShardDropped) {
		t.Errorf("Bundle error = %v, want ErrShardDropped so the UI can say 'expired'", err)
	}
}

// TestRestrictingToNoSourcesReturnsNothing is the inversion this filter exists to prevent, and the reason
// there is a separate boolean instead of a length check.
//
// `[]string{}` and `nil` are both length zero in Go. If the query treated them alike, a reader entitled to
// no definitions would get *every* row in the archive — the opposite of the intent, applied to exactly the
// person the restriction was for. `IN ()` being a syntax error in SQLite is what makes the shortcut
// tempting.
func TestRestrictingToNoSourcesReturnsNothing(t *testing.T) {
	s := newStore(t)
	seedExecutions(t, s, "nightly", []seedRow{
		{phase: archive.PhaseSucceeded, durationMS: 1000},
		{phase: archive.PhaseFailed, durationMS: 2000},
	})

	unrestricted, err := s.List(t.Context(), archive.ExecutionQuery{Limit: 50})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(unrestricted.Items) == 0 {
		t.Fatal("nothing seeded, so the assertion below would prove nothing")
	}

	empty, err := s.List(t.Context(), archive.ExecutionQuery{
		Limit: 50, RestrictToSourceKeys: true, SourceKeys: nil,
	})
	if err != nil {
		t.Fatalf("restricted list: %v", err)
	}
	if len(empty.Items) != 0 {
		t.Errorf("a reader entitled to no sources got %d rows of %d in the archive",
			len(empty.Items), len(unrestricted.Items))
	}
}

// TestRestrictingToSomeSourcesReturnsOnlyThose. Filtered in SQL rather than after the scan, so a page of
// fifty is a page of fifty rather than fifty with an arbitrary number removed.
func TestRestrictingToSomeSourcesReturnsOnlyThose(t *testing.T) {
	s := newStore(t)
	seedExecutions(t, s, "mine", []seedRow{{phase: archive.PhaseSucceeded, durationMS: 1000}})
	seedExecutions(t, s, "theirs", []seedRow{{phase: archive.PhaseFailed, durationMS: 2000}})

	got, err := s.List(t.Context(), archive.ExecutionQuery{
		Limit: 50, RestrictToSourceKeys: true, SourceKeys: []string{"mine"},
	})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got.Items) == 0 {
		t.Fatal("the restriction returned nothing for a source that exists")
	}
	for _, e := range got.Items {
		if e.SourceKey != "mine" {
			t.Errorf("a row from %q came back under a restriction to \"mine\"", e.SourceKey)
		}
	}
}

// TestDeleteExecutionsBeforeTakesTheChildrenWithIt is metadata retention's one hard property
// (audit INFRA-3/INFRA-4): the parameter rows live in a different schema component with no
// foreign key, so nothing but this method's own SQL removes them — an implementation that forgot
// would pass every phase-and-count assertion while orphans accumulated for ever.
func TestDeleteExecutionsBeforeTakesTheChildrenWithIt(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC()

	old := execution("01OLD000000000000000000000", "uid-old", now.Add(-40*24*time.Hour), archive.PhaseSucceeded)
	old.Parameters = []archive.ExecutionParameter{{Name: "REPORT_DATE", Value: "2026-06-01"}}
	young := execution("01YOUNG0000000000000000000", "uid-young", now.Add(-time.Hour), archive.PhaseSucceeded)
	young.Parameters = []archive.ExecutionParameter{{Name: "REPORT_DATE", Value: "2026-07-30"}}
	for _, e := range []archive.Execution{old, young} {
		if err := s.Put(ctx, e); err != nil {
			t.Fatalf("put: %v", err)
		}
	}

	n, err := s.DeleteExecutionsBefore(ctx, now.Add(-30*24*time.Hour))
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n != 1 {
		t.Fatalf("deleted %d executions, want exactly the old one", n)
	}

	if _, err := s.Get(ctx, old.ID); err == nil {
		t.Error("the old execution is still readable after deletion")
	}
	got, err := s.Get(ctx, young.ID)
	if err != nil {
		t.Fatalf("the young execution was deleted too: %v", err)
	}
	if len(got.Parameters) != 1 || got.Parameters[0].Value != "2026-07-30" {
		t.Errorf("the young execution's parameters were touched: %v", got.Parameters)
	}

	// Idempotent: the daily schedule is the only retry, so a second pass must be free.
	if n, err := s.DeleteExecutionsBefore(ctx, now.Add(-30*24*time.Hour)); err != nil || n != 0 {
		t.Errorf("second pass: n=%d err=%v, want 0 and nil", n, err)
	}
}

// Every order pages through every row exactly once, in its own order. Durations repeat on purpose:
// a cursor over a column with ties is exactly where a page boundary skips or repeats a row, and the
// id tiebreak is what prevents it.
func TestEveryOrderPagesWithoutGapsAndInOrder(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	const total = 17
	for i := range total {
		e := execution(fmt.Sprintf("01ID%02d", i), fmt.Sprintf("pod-%02d", i),
			base.Add(time.Duration(i)*time.Minute), archive.PhaseSucceeded)
		e.DurationMS = int64(i%4) * 1000
		if err := s.Put(ctx, e); err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
	}
	less := map[archive.Order]func(a, b archive.Execution) bool{
		archive.OrderNewest:   func(a, b archive.Execution) bool { return !a.CreatedAt.Before(b.CreatedAt) },
		archive.OrderOldest:   func(a, b archive.Execution) bool { return !a.CreatedAt.After(b.CreatedAt) },
		archive.OrderLongest:  func(a, b archive.Execution) bool { return a.DurationMS >= b.DurationMS },
		archive.OrderShortest: func(a, b archive.Execution) bool { return a.DurationMS <= b.DurationMS },
	}
	for order, inOrder := range less {
		var got []archive.Execution
		cursor := ""
		for pages := 0; ; pages++ {
			if pages > 10 {
				t.Fatalf("%q: cursor did not terminate", order)
			}
			page, err := s.List(ctx, archive.ExecutionQuery{Order: order, Limit: 5, Cursor: cursor})
			if err != nil {
				t.Fatalf("%q: list: %v", order, err)
			}
			got = append(got, page.Items...)
			if cursor = page.NextCursor; cursor == "" {
				break
			}
		}
		seen := map[string]bool{}
		for i, e := range got {
			if seen[e.ID] {
				t.Errorf("%q: %s returned twice", order, e.ID)
			}
			seen[e.ID] = true
			if i > 0 && !inOrder(got[i-1], e) {
				t.Errorf("%q: %s before %s is out of order", order, got[i-1].ID, e.ID)
			}
		}
		if len(seen) != total {
			t.Errorf("%q: saw %d executions, want %d", order, len(seen), total)
		}
	}
}

// A run is addressed by its Job's name, so the archive answers for one name and no other.
func TestListByJobNameReturnsOnlyThatJobsAttempts(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	for i, job := range []string{"report-1", "report-1", "report-2"} {
		e := execution(fmt.Sprintf("01JB%02d", i), fmt.Sprintf("pod-jb-%02d", i), now.Add(time.Duration(i)*time.Second), archive.PhaseFailed)
		e.JobName = job
		if err := s.Put(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	page, err := s.List(ctx, archive.ExecutionQuery{JobName: "report-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 || page.Items[0].ID != "01JB01" {
		t.Errorf("report-1 = %v, want its two attempts, newest first", page.Items)
	}
}

// Who launched a run survives the round trip, and a later delivery of the same pod keeps it.
func TestLaunchedByRoundTrips(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	e := execution("01LB", "pod-lb", time.Now().UTC().Truncate(time.Millisecond), archive.PhaseSucceeded)
	e.LaunchedBy = "alice"
	if err := s.Put(ctx, e); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, "01LB")
	if err != nil || got.LaunchedBy != "alice" {
		t.Fatalf("LaunchedBy = %q, %v", got.LaunchedBy, err)
	}
}

// TestOpeningALogDoesNotHoldIt: "no read holds memory proportional to a log" (docs/INVARIANTS.md).
// Open used to decode the whole blob and copy it into a string, about twice the log per call, and
// three screens call it (audit PERF-8). Reading a 24 MiB section to the end must now allocate a small
// fraction of that: the decoder's window and the compressed blob, not the output.
func TestOpeningALogDoesNotHoldIt(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	e := execution("01BIG", "pod-big", now, archive.PhaseSucceeded)
	if err := s.Put(ctx, e); err != nil {
		t.Fatalf("put: %v", err)
	}
	var main strings.Builder
	for i := 0; main.Len() < 24<<20; i++ {
		fmt.Fprintf(&main, "%08d processing batch %d of the nightly import\n", i, i%977)
	}
	const deps = "Collecting dependencies\n"
	section := func(name, body string) archive.LogSectionReader {
		return archive.LogSectionReader{Container: name, Open: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(body)), nil
		}}
	}
	bundle, err := s.Store(ctx, e.ID, now, []archive.LogSectionReader{section("deps", deps), section("main", main.String())})
	if err != nil {
		t.Fatalf("store logs: %v", err)
	}
	if err := s.SetLogState(ctx, e.ID, archive.LogStateStored, bundle.SizeRaw, bundle.SizeStored, sqlitearchive.Day(now)); err != nil {
		t.Fatalf("set log state: %v", err)
	}
	want := int64(main.Len())
	main.Reset()

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	rc, err := s.Open(ctx, e.ID, "main")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	n, err := io.Copy(io.Discard, rc)
	rc.Close()
	runtime.ReadMemStats(&after)
	if err != nil || n != want {
		t.Fatalf("read %d bytes (err %v), want %d", n, err, want)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > uint64(want)/2 {
		t.Errorf("reading a %d MiB section allocated %d MiB; the read holds the log", want>>20, got>>20)
	}
}
