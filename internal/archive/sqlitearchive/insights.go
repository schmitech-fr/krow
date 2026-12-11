package sqlitearchive

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"krow/internal/archive"
)

// archive.Insights: the fleet-wide aggregates behind the overview screen.
//
// The rule these three share, and the reason they are here rather than in the UI: the
// aggregation stays in SQL. A dashboard is the screen most likely to be left open on a wall
// display and refreshed every thirty seconds, so it is the last place that can afford to
// stream a month of rows into the process to count them.
//
// All three ride ix_execution_created — `WHERE created_at >= ?` is a range scan over its
// leading column. None of them is index-covered beyond that: phase, log_state and duration_ms
// are table lookups, and the schema documents why duration_ms is deliberately unindexed. The
// cost is therefore proportional to executions *in the window*, which is the property that
// matters — it does not grow with the age of the install.

// Totals aggregates every execution in the window regardless of what produced it.
func (s *Store) Totals(ctx context.Context, since time.Time, scope archive.InsightScope) (archive.ExecutionStats, error) {
	clause, scopeArgs := insightClause(scope)
	rows, err := s.meta.QueryContext(ctx,
		`SELECT phase, count(*), max(finished_at) FROM execution
		 WHERE created_at >= ?`+clause+` GROUP BY phase`,
		append([]any{since.UnixMilli()}, scopeArgs...)...)
	if err != nil {
		return archive.ExecutionStats{}, fmt.Errorf("archive totals: %w", err)
	}
	defer rows.Close()

	var out archive.ExecutionStats
	var lastFinished int64
	for rows.Next() {
		var phase string
		var count int64
		var finished sql.NullInt64
		if err := rows.Scan(&phase, &count, &finished); err != nil {
			return archive.ExecutionStats{}, fmt.Errorf("scan totals row: %w", err)
		}
		out.Total += count
		switch archive.Phase(phase) {
		case archive.PhaseSucceeded:
			out.Succeeded = count
		case archive.PhaseFailed:
			out.Failed = count
		default:
			out.Unknown = count
		}
		if finished.Valid && finished.Int64 > lastFinished {
			lastFinished = finished.Int64
		}
	}
	if err := rows.Err(); err != nil {
		return archive.ExecutionStats{}, fmt.Errorf("iterate totals: %w", err)
	}
	if lastFinished > 0 {
		t := time.UnixMilli(lastFinished).UTC()
		out.LastFinishedAt = &t
	}

	// The same clause as the counts above: a tile showing a restricted member everyone's median is the
	// leak InsightScope exists to prevent, one query over.
	if err := s.fleetDurations(ctx, since, clause, scopeArgs, &out); err != nil {
		return archive.ExecutionStats{}, err
	}
	return out, nil
}

// fleetDurations fills the percentiles.
//
// Deliberately different from durations(), which streams every value into a slice and indexes
// it. That is defensible per definition and not fleet-wide: the same code over every source
// for thirty days would hold every duration in the window in the product's heap to read two
// of them. Here SQLite does the ordering — it has to sort either way, duration_ms being
// unindexed on purpose — and LIMIT 1 OFFSET n returns the one row wanted.
//
// Two round trips rather than one, because OFFSET needs the count. Both are cheap next to the
// sort they share.
func (s *Store) fleetDurations(ctx context.Context, since time.Time, clause string, scopeArgs []any, out *archive.ExecutionStats) error {
	var n int64
	err := s.meta.QueryRowContext(ctx,
		`SELECT count(*) FROM execution WHERE created_at >= ? AND duration_ms > 0`+clause,
		append([]any{since.UnixMilli()}, scopeArgs...)...).Scan(&n)
	if err != nil {
		return fmt.Errorf("count durations: %w", err)
	}
	if n == 0 {
		return nil
	}
	// Same index arithmetic as durations(), so the two screens cannot disagree about what
	// "median" means for the same window.
	for _, p := range []struct {
		offset int64
		into   *time.Duration
	}{
		{offset: n / 2, into: &out.MedianDuration},
		{offset: (n * 95) / 100, into: &out.P95Duration},
	} {
		var ms int64
		err := s.meta.QueryRowContext(ctx,
			`SELECT duration_ms FROM execution
			 WHERE created_at >= ? AND duration_ms > 0`+clause+`
			 ORDER BY duration_ms LIMIT 1 OFFSET ?`,
			append(append([]any{since.UnixMilli()}, scopeArgs...), p.offset)...).Scan(&ms)
		if err != nil {
			return fmt.Errorf("percentile at offset %d: %w", p.offset, err)
		}
		*p.into = time.Duration(ms) * time.Millisecond
	}
	return nil
}

// Timeline returns contiguous, epoch-aligned buckets covering [since, now].
func (s *Store) Timeline(ctx context.Context, since time.Time, step time.Duration, scope archive.InsightScope) ([]archive.TimeBucket, error) {
	stepMS := step.Milliseconds()
	if stepMS <= 0 {
		return nil, fmt.Errorf("archive timeline: step must be positive, got %s", step)
	}

	// Alignment happens on the epoch, not on `since`. A daily bucket is then a UTC day and
	// stays one across a refresh; bucketing from "now minus seven days" would relabel every
	// column on every page load and make two screenshots of the same data disagree.
	start := (since.UnixMilli() / stepMS) * stepMS

	clause, scopeArgs := insightClause(scope)
	rows, err := s.meta.QueryContext(ctx,
		`SELECT (created_at / ?) * ? AS bucket, phase, count(*) FROM execution
		 WHERE created_at >= ?`+clause+` GROUP BY bucket, phase ORDER BY bucket`,
		append([]any{stepMS, stepMS, start}, scopeArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("archive timeline: %w", err)
	}
	defer rows.Close()

	found := map[int64]*archive.TimeBucket{}
	for rows.Next() {
		var bucket, count int64
		var phase string
		if err := rows.Scan(&bucket, &phase, &count); err != nil {
			return nil, fmt.Errorf("scan timeline row: %w", err)
		}
		b := found[bucket]
		if b == nil {
			b = &archive.TimeBucket{Start: time.UnixMilli(bucket).UTC()}
			found[bucket] = b
		}
		switch archive.Phase(phase) {
		case archive.PhaseSucceeded:
			b.Succeeded += count
		case archive.PhaseFailed:
			b.Failed += count
		default:
			b.Unknown += count
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate timeline: %w", err)
	}

	// Zero-fill. The gaps are the point of the chart: a night with no runs and a night the
	// scheduler was broken look identical in the SQL result and must not look identical on
	// the screen.
	//
	// The end is derived from the newest bucket in the data as well as from the clock, so a
	// test with an injected timeline is not silently truncated by the real time.Now.
	end := (time.Now().UTC().UnixMilli() / stepMS) * stepMS
	for at := range found {
		if at > end {
			end = at
		}
	}
	var out []archive.TimeBucket
	for at := start; at <= end; at += stepMS {
		if b := found[at]; b != nil {
			out = append(out, *b)
			continue
		}
		out = append(out, archive.TimeBucket{Start: time.UnixMilli(at).UTC()})
	}
	return out, nil
}

// LogStates counts capture outcomes in the window.
func (s *Store) LogStates(ctx context.Context, since time.Time, scope archive.InsightScope) (map[archive.LogState]int64, error) {
	clause, scopeArgs := insightClause(scope)
	rows, err := s.meta.QueryContext(ctx,
		`SELECT log_state, count(*) FROM execution WHERE created_at >= ?`+clause+` GROUP BY log_state`,
		append([]any{since.UnixMilli()}, scopeArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("archive log states: %w", err)
	}
	defer rows.Close()

	out := map[archive.LogState]int64{}
	for rows.Next() {
		var state string
		var count int64
		if err := rows.Scan(&state, &count); err != nil {
			return nil, fmt.Errorf("scan log state row: %w", err)
		}
		out[archive.LogState(state)] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate log states: %w", err)
	}
	return out, nil
}

// insightClause builds the source restriction the three aggregates share.
//
// One helper because the alternative is the same IN clause written three times, and the empty case got wrong
// once is enough: `IN ()` is a syntax error in SQLite, so the tempting shortcut is to emit no clause — which
// returns the whole archive to precisely the reader entitled to none of it. A contradiction is the correct
// clause, and it is why this returns args rather than letting each caller assemble them.
func insightClause(scope archive.InsightScope) (string, []any) {
	if !scope.Restrict {
		return "", nil
	}
	if len(scope.Keys) == 0 {
		return " AND 1 = 0", nil
	}
	args := make([]any, 0, len(scope.Keys))
	for _, k := range scope.Keys {
		args = append(args, k)
	}
	return " AND source_key IN (?" + strings.Repeat(",?", len(scope.Keys)-1) + ")", args
}
