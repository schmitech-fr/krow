package retain_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"krow/internal/archive"
	"krow/internal/archive/retain"
	"krow/internal/archive/sqlitearchive"
	"krow/internal/sqlitex"
	"krow/schema"
)

// Retention against the real archive: real schema, real files on disk, real unlink.
//
// A fake store would let every one of these pass while the bytes stayed on the volume, which
// is the entire finding this package closes (audit finding INFRA-1). So the assertions are on
// the filesystem and on the rows, never on a call count.

func newStore(t *testing.T) (*sqlitearchive.Store, string) {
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
	return s, dir
}

// storeLogsFor writes one execution with captured output on the given day, and returns its id.
func storeLogsFor(t *testing.T, s *sqlitearchive.Store, day time.Time, id, podUID string) string {
	t.Helper()
	ctx := t.Context()

	e := archive.Execution{
		ID: id, SourceKind: archive.SourceKindDefinition, SourceKey: "def-1",
		SourceName: "nightly", Namespace: "krow-jobs", WorkloadKind: "CronJob",
		WorkloadName: "krow-nightly", JobName: "krow-nightly-1", PodName: "krow-nightly-1-abc",
		PodUID: podUID, Trigger: archive.TriggerScheduled, CreatedAt: day,
		DurationMS: 1000, Phase: archive.PhaseSucceeded, LogState: archive.LogStateNone,
		ArchivedAt: day,
	}
	if err := s.Put(ctx, e); err != nil {
		t.Fatalf("put %s: %v", id, err)
	}
	bundle, err := s.Store(ctx, id, day, []archive.LogSectionReader{{
		Container: "main",
		Open:      openString("hello from " + id + "\n"),
	}})
	if err != nil {
		t.Fatalf("store logs for %s: %v", id, err)
	}
	if err := s.SetLogState(ctx, id, archive.LogStateStored,
		bundle.SizeRaw, bundle.SizeStored, sqlitearchive.Day(day)); err != nil {
		t.Fatalf("set log state for %s: %v", id, err)
	}
	return sqlitearchive.Day(day)
}

// TestAPassDeletesOldShardsAndLeavesRecentOnes is the finding, end to end: the bytes actually
// leave the volume.
func TestAPassDeletesOldShardsAndLeavesRecentOnes(t *testing.T) {
	s, dir := newStore(t)
	ctx := t.Context()
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)

	oldDay := storeLogsFor(t, s, now.AddDate(0, 0, -40), "01OLD", "uid-old")
	keepDay := storeLogsFor(t, s, now.AddDate(0, 0, -3), "01NEW", "uid-new")

	oldPath := sqlitex.ShardPath(dir, oldDay)
	keepPath := sqlitex.ShardPath(dir, keepDay)
	for _, p := range []string{oldPath, keepPath} {
		if !fileExists(p) {
			t.Fatalf("fixture did not create %s", p)
		}
	}

	res, err := retain.Run(ctx, s, retain.Policy{Logs: 30 * 24 * time.Hour}, now, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	// The bytes are gone. This is the assertion the whole package exists for.
	if fileExists(oldPath) {
		t.Error("the 40-day-old shard file is still on disk; retention did not free anything")
	}
	if !fileExists(keepPath) {
		t.Error("the 3-day-old shard file was deleted; retention took data inside the window")
	}
	if !slices.Contains(res.Dropped, oldDay) {
		t.Errorf("Dropped = %v, want it to name %s", res.Dropped, oldDay)
	}
	if slices.Contains(res.Dropped, keepDay) {
		t.Errorf("Dropped names %s, which is inside the window", keepDay)
	}

	// And the row says expired rather than pretending the logs are still there. "Expired" and
	// "we lost your logs" are different failures and the archive must not conflate them.
	old, err := s.Get(ctx, "01OLD")
	if err != nil {
		t.Fatalf("get the old execution: %v", err)
	}
	if old.LogState != archive.LogStateExpired {
		t.Errorf("log state = %q after its shard was dropped, want expired", old.LogState)
	}
	if res.Expired != 1 {
		t.Errorf("Expired = %d, want 1", res.Expired)
	}
	// The run itself is still in the history: retention drops output, never the fact that
	// something ran.
	if old.Phase != archive.PhaseSucceeded {
		t.Errorf("the execution row lost its phase: %+v", old)
	}

	// Reading the dropped logs reports expiry specifically, so the UI can say "expired on"
	// rather than "missing".
	if _, err := s.Open(ctx, "01OLD", ""); !errors.Is(err, archive.ErrShardDropped) {
		t.Errorf("opening dropped logs returned %v, want ErrShardDropped", err)
	}
	// And the one inside the window is still readable.
	if _, err := s.Open(ctx, "01NEW", ""); err != nil {
		t.Errorf("opening logs inside the window failed: %v", err)
	}
}

// TestAPassIsIdempotent: the CronJob runs daily and a failed pass is retried by the next one,
// so a second pass over the same state must be a no-op rather than an error.
func TestAPassIsIdempotent(t *testing.T) {
	s, _ := newStore(t)
	ctx := t.Context()
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	storeLogsFor(t, s, now.AddDate(0, 0, -40), "01OLD", "uid-old")

	first, err := retain.Run(ctx, s, retain.Policy{Logs: 30 * 24 * time.Hour}, now, nil)
	if err != nil {
		t.Fatalf("first pass: %v", err)
	}
	if len(first.Dropped) != 1 {
		t.Fatalf("first pass dropped %v, want one day", first.Dropped)
	}

	second, err := retain.Run(ctx, s, retain.Policy{Logs: 30 * 24 * time.Hour}, now, nil)
	if err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if len(second.Dropped) != 0 {
		t.Errorf("the second pass dropped %v; an already-dropped day must be skipped", second.Dropped)
	}
	if second.Repaired != 0 {
		t.Errorf("the second pass repaired %d rows; the first pass left nothing outstanding",
			second.Repaired)
	}
}

// TestTheCrashWindowIsRepairedByTheNextPass is the reason the order is unlink-then-expire.
//
// Simulated by doing exactly what an interrupted pass does — Drop with no ExpireLogs — and then
// running a normal pass over the result. If this did not work, the choice of ordering would be
// arbitrary and the comment on Run would be wrong.
func TestTheCrashWindowIsRepairedByTheNextPass(t *testing.T) {
	s, _ := newStore(t)
	ctx := t.Context()
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	day := storeLogsFor(t, s, now.AddDate(0, 0, -40), "01OLD", "uid-old")

	// The interrupted pass: file unlinked, shard marked dropped, rows never updated.
	if err := s.Drop(ctx, day); err != nil {
		t.Fatalf("drop: %v", err)
	}
	stale, err := s.Get(ctx, "01OLD")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if stale.LogState != archive.LogStateStored {
		t.Fatalf("the fixture is not the crash state: log state is already %q", stale.LogState)
	}

	res, err := retain.Run(ctx, s, retain.Policy{Logs: 30 * 24 * time.Hour}, now, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Repaired != 1 {
		t.Errorf("Repaired = %d, want 1 — the row left claiming deleted logs was not fixed",
			res.Repaired)
	}
	fixed, err := s.Get(ctx, "01OLD")
	if err != nil {
		t.Fatalf("get after the pass: %v", err)
	}
	if fixed.LogState != archive.LogStateExpired {
		t.Errorf("log state = %q, want expired: the row still claims logs that are gone",
			fixed.LogState)
	}
}

// TestSealingClosesPastDaysAndLeavesTodayOpen. Nothing called Seal before this package, so
// every shard on an existing install is 'open' whatever its age — and a day reported as
// complete must refuse a late write rather than silently accept one.
func TestSealingClosesPastDaysAndLeavesTodayOpen(t *testing.T) {
	s, _ := newStore(t)
	ctx := t.Context()
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)

	yesterday := storeLogsFor(t, s, now.AddDate(0, 0, -1), "01YDA", "uid-yda")
	today := storeLogsFor(t, s, now, "01TDY", "uid-tdy")

	res, err := retain.Run(ctx, s, retain.Policy{Logs: 30 * 24 * time.Hour}, now, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !slices.Contains(res.Sealed, yesterday) {
		t.Errorf("Sealed = %v, want it to include yesterday (%s)", res.Sealed, yesterday)
	}
	if slices.Contains(res.Sealed, today) {
		t.Errorf("Sealed includes today (%s); the open shard is still being written to", today)
	}

	byDay := map[string]archive.ShardState{}
	shards, err := s.ListShards(ctx)
	if err != nil {
		t.Fatalf("list shards: %v", err)
	}
	for _, sh := range shards {
		byDay[sh.Day] = sh.State
	}
	if byDay[yesterday] != archive.ShardSealed {
		t.Errorf("yesterday's shard is %q, want sealed", byDay[yesterday])
	}
	if byDay[today] != archive.ShardOpen {
		t.Errorf("today's shard is %q, want open", byDay[today])
	}
}

// TestZeroLogsPolicyDeletesNothing. The flag has to have an off position that is genuinely off:
// an operator who sets the retention window to zero expecting "keep everything" must not get
// "delete everything".
func TestZeroLogsPolicyDeletesNothing(t *testing.T) {
	s, dir := newStore(t)
	ctx := t.Context()
	now := time.Date(2026, 7, 26, 12, 0, 0, 0, time.UTC)
	day := storeLogsFor(t, s, now.AddDate(0, 0, -400), "01ANC", "uid-anc")

	res, err := retain.Run(ctx, s, retain.Policy{}, now, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(res.Dropped) != 0 {
		t.Errorf("a zero policy dropped %v", res.Dropped)
	}
	if !fileExists(sqlitex.ShardPath(dir, day)) {
		t.Error("a zero policy deleted a 400-day-old shard file")
	}
	// Sealing still happens: it is bookkeeping, and it is not destructive.
	if len(res.Sealed) != 1 {
		t.Errorf("Sealed = %v, want the past day sealed even with dropping disabled", res.Sealed)
	}
}

// ---------------------------------------------------------------------------

func openString(body string) func(context.Context) (io.ReadCloser, error) {
	return func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(body)), nil
	}
}

// fileExists is the assertion that matters: retention frees disk, and nothing else in this
// package's contract proves that it did.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
