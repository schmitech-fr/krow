package sqlitearchive

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"krow/internal/archive"
)

// The batched reads behind the definitions list.
//
// That page shows, per definition, its last run and its seven-day statistics. Asking for those
// one definition at a time is two queries each: ten definitions is twenty-one round trips for a
// page nobody visits once, and it grows linearly with the thing users add most. SQLite makes
// each of those queries cheap, which is exactly why it stayed unnoticed — the cost is the
// per-statement overhead multiplied by the number of jobs, not any single query being slow.
//
// So these two methods answer for a set of source keys at once. They exist alongside Stats and
// List rather than replacing them: the detail page still wants one definition's numbers
// including percentiles, and the archive is a shared component whose existing interface other
// consumers depend on.
//
// Both are additive to archive.ExecutionReader by way of a separate interface — see
// ui.ArchiveReader — so a consumer that cannot batch keeps working.

// StatsBySource returns seven-day statistics for every key in one pass.
//
// Keys absent from the result had no executions in the window, which the caller renders as
// "never run" — an absent entry and a zeroed one mean the same thing here, so the map is left
// sparse rather than pre-filled.
func (s *Store) StatsBySource(ctx context.Context, kind archive.SourceKind, keys []string,
	since time.Time,
) (map[string]archive.ExecutionStats, error) {
	out := make(map[string]archive.ExecutionStats, len(keys))
	if len(keys) == 0 {
		return out, nil
	}

	args := make([]any, 0, len(keys)+2)
	args = append(args, string(kind))
	for _, k := range keys {
		args = append(args, k)
	}
	args = append(args, since.UnixMilli())
	in := placeholders(len(keys))

	// Grouped by (key, phase), which is the same shape Stats reads for one key. The index on
	// (source_kind, source_key, created_at) serves this unchanged.
	rows, err := s.meta.QueryContext(ctx,
		`SELECT source_key, phase, count(*), max(finished_at) FROM execution
		 WHERE source_kind = ? AND source_key IN (`+in+`) AND created_at >= ?
		 GROUP BY source_key, phase`, args...)
	if err != nil {
		return nil, fmt.Errorf("batch stats for %s: %w", kind, err)
	}
	defer rows.Close()

	lastFinished := make(map[string]int64, len(keys))
	for rows.Next() {
		var key, phase string
		var count int64
		var finished sql.NullInt64
		if err := rows.Scan(&key, &phase, &count, &finished); err != nil {
			return nil, fmt.Errorf("scan batch stats row: %w", err)
		}
		st := out[key]
		st.Total += count
		switch archive.Phase(phase) {
		case archive.PhaseSucceeded:
			st.Succeeded = count
		case archive.PhaseFailed:
			st.Failed = count
		default:
			st.Unknown = count
		}
		out[key] = st
		if finished.Valid && finished.Int64 > lastFinished[key] {
			lastFinished[key] = finished.Int64
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate batch stats: %w", err)
	}
	for key, ms := range lastFinished {
		if ms > 0 {
			t := time.UnixMilli(ms).UTC()
			st := out[key]
			st.LastFinishedAt = &t
			out[key] = st
		}
	}

	if err := s.batchDurations(ctx, kind, keys, since, out); err != nil {
		return nil, err
	}
	return out, nil
}

// batchDurations fills the median and p95 for every key in one pass.
//
// Percentiles are not expressible in SQLite without a window function per group, so this reads
// the durations ordered by (key, duration) and walks them — the same approach Stats takes for a
// single key, with the group boundary detected in Go. Reading them rather than aggregating is
// also what makes the result exact instead of an approximation nobody could reproduce.
func (s *Store) batchDurations(ctx context.Context, kind archive.SourceKind, keys []string,
	since time.Time, out map[string]archive.ExecutionStats,
) error {
	args := make([]any, 0, len(keys)+2)
	args = append(args, string(kind))
	for _, k := range keys {
		args = append(args, k)
	}
	args = append(args, since.UnixMilli())

	rows, err := s.meta.QueryContext(ctx,
		`SELECT source_key, duration_ms FROM execution
		 WHERE source_kind = ? AND source_key IN (`+placeholders(len(keys))+`)
		   AND created_at >= ? AND duration_ms > 0
		 ORDER BY source_key, duration_ms`, args...)
	if err != nil {
		return fmt.Errorf("batch durations for %s: %w", kind, err)
	}
	defer rows.Close()

	var current string
	var ds []int64
	flush := func() {
		if current == "" || len(ds) == 0 {
			return
		}
		st := out[current]
		st.MedianDuration = time.Duration(ds[len(ds)/2]) * time.Millisecond
		st.P95Duration = time.Duration(ds[(len(ds)*95)/100]) * time.Millisecond
		out[current] = st
	}
	for rows.Next() {
		var key string
		var d int64
		if err := rows.Scan(&key, &d); err != nil {
			return fmt.Errorf("scan batch duration: %w", err)
		}
		if key != current {
			flush()
			current, ds = key, ds[:0]
		}
		ds = append(ds, d)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate batch durations: %w", err)
	}
	flush()
	return nil
}

// LatestBySource returns the most recent execution for each key, in one query.
//
// "Most recent" is by id descending rather than by a timestamp, which is the same ordering List
// uses: ids are ULIDs, so they sort by creation time and break ties deterministically. A
// timestamp would need a tiebreaker of its own, and two executions in the same millisecond are
// exactly what a CronJob with concurrencyPolicy Allow produces.
func (s *Store) LatestBySource(ctx context.Context, kind archive.SourceKind, keys []string,
) (map[string]archive.Execution, error) {
	out := make(map[string]archive.Execution, len(keys))
	if len(keys) == 0 {
		return out, nil
	}

	args := make([]any, 0, len(keys)+1)
	args = append(args, string(kind))
	for _, k := range keys {
		args = append(args, k)
	}

	// max(id) per group, then join back for the row. The correlated form
	// (WHERE id = (SELECT max(id) ... )) would run once per key, which is the thing this
	// method exists to avoid.
	rows, err := s.meta.QueryContext(ctx,
		`SELECT `+executionColumns+` FROM execution
		 WHERE id IN (
		   SELECT max(id) FROM execution
		   WHERE source_kind = ? AND source_key IN (`+placeholders(len(keys))+`)
		   GROUP BY source_key
		 )`, args...)
	if err != nil {
		return nil, fmt.Errorf("batch latest for %s: %w", kind, err)
	}
	defer rows.Close()

	for rows.Next() {
		e, err := scanExecution(rows)
		if err != nil {
			return nil, fmt.Errorf("scan batch latest row: %w", err)
		}
		out[e.SourceKey] = e
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate batch latest: %w", err)
	}
	// Parameters are deliberately not loaded. The list page shows a phase and a time; the
	// values an occurrence ran with belong to the execution page, and fetching them here would
	// reintroduce the per-row query this method removed.
	return out, nil
}

// placeholders returns "?, ?, ?" for n arguments.
//
// Built rather than cached because n is the number of definitions and the string is trivial.
// The values are always bound as parameters — the only thing interpolated into the SQL is this
// punctuation, which is what keeps an IN clause from being a way to inject one.
func placeholders(n int) string {
	if n <= 0 {
		return "NULL"
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
