package sqlitearchive

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"krow/internal/archive"
	"krow/internal/sqlitex"
	"krow/schema"
)

// TestOnlyTodaysShardStaysOpen is PERF-9. Retention runs in another pod and unlinks old days; a handle
// this process kept on one held the file's space until a restart. A past day is closed once used, and
// a dropped day is never reopened, which would recreate its file empty.
func TestOnlyTodaysShardStaysOpen(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	meta, err := sqlitex.Open(ctx, filepath.Join(dir, "meta.db"), sqlitex.RoleMeta)
	if err != nil {
		t.Fatalf("open meta: %v", err)
	}
	t.Cleanup(func() { meta.Close() })
	if err := sqlitex.Migrate(ctx, meta, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("migrate meta: %v", err)
	}
	s := New(meta, dir)
	t.Cleanup(func() { s.Close() })
	today := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return today }

	store := func(at time.Time) error {
		_, err := s.Store(ctx, "01"+Day(at), at, []archive.LogSectionReader{{
			Container: "main",
			Open: func(context.Context) (io.ReadCloser, error) {
				return io.NopCloser(strings.NewReader("hello\n")), nil
			},
		}})
		return err
	}
	open := func() []string {
		s.mu.Lock()
		defer s.mu.Unlock()
		var days []string
		for d := range s.shards {
			days = append(days, d)
		}
		return days
	}

	yesterday := today.Add(-24 * time.Hour)
	if err := store(yesterday); err != nil {
		t.Fatalf("store yesterday: %v", err)
	}
	if got := open(); len(got) != 0 {
		t.Errorf("after a write to yesterday, open shards = %v, want none", got)
	}
	if err := store(today); err != nil {
		t.Fatalf("store today: %v", err)
	}
	if got := open(); len(got) != 1 || got[0] != Day(today) {
		t.Errorf("open shards = %v, want only today's %s", got, Day(today))
	}

	// Midnight: today's handle is a past day's now, and the next call closes it.
	today = today.Add(24 * time.Hour)
	if err := store(today); err != nil {
		t.Fatalf("store the next day: %v", err)
	}
	if got := open(); len(got) != 1 || got[0] != Day(today) {
		t.Errorf("after midnight, open shards = %v, want only %s", got, Day(today))
	}

	// Retention in another process dropped a day: unlinked, then marked.
	gone := Day(yesterday)
	path := sqlitex.ShardPath(dir, gone)
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		os.Remove(p)
	}
	if _, err := meta.ExecContext(ctx, `UPDATE log_shard SET state = 'dropped' WHERE day = ?`, gone); err != nil {
		t.Fatalf("mark dropped: %v", err)
	}
	if err := store(yesterday); !errors.Is(err, archive.ErrShardDropped) {
		t.Errorf("a write to a dropped day returned %v, want ErrShardDropped", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the dropped shard's file was recreated (stat: %v)", err)
	}
}
