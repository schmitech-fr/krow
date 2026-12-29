// Package sqlitearchive is the SQLite implementation of the execution archive.
//
// Shared with KubeCron: it implements archive.ExecutionStore, archive.LogSink,
// archive.LogSource and archive.ShardStore, and it knows nothing about krow
// definitions.
//
// Metadata lives in one meta.db; logs live in one file per UTC day under logsDir.
// Shard handles are opened lazily and cached, one at a time — never ATTACHed, since
// SQLITE_MAX_ATTACHED defaults to 10 and a month of retention would exceed it.
package sqlitearchive

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"krow/internal/archive"
	"krow/internal/sqlitex"
	"krow/schema"
)

// Store implements the archive interfaces over SQLite.
type Store struct {
	meta    *sql.DB
	logsDir string

	mu     sync.Mutex
	shards map[string]*shardHandle
	now    func() time.Time // the clock that decides which day is today; a test moves it
}

// shardHandle is a cached shard and how many calls are using it right now.
type shardHandle struct {
	db   *sql.DB
	refs int
}

// New returns a Store over an already-migrated meta.db and a directory for shards.
func New(meta *sql.DB, logsDir string) *Store {
	return &Store{meta: meta, logsDir: logsDir, shards: map[string]*shardHandle{}, now: time.Now}
}

// Close releases every cached shard handle. The meta handle belongs to the caller.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for day, h := range s.shards {
		if err := h.db.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close shard %s: %w", day, err))
		}
	}
	clear(s.shards)
	return errors.Join(errs...)
}

// Day returns the shard day for t. UTC, so a DST boundary can never make two shards
// claim the same hour.
func Day(t time.Time) string { return t.UTC().Format("2006-01-02") }

const executionColumns = `id, source_kind, source_key, source_name, source_generation,
	cluster, namespace, workload_kind, workload_name, job_name, job_uid, pod_name,
	pod_uid, node_name, trigger_kind, scheduled_for, created_at, started_at,
	finished_at, duration_ms, phase, reason, message, exit_code, failed_container,
	restart_count, image_requested, image_digest, spec_hash, log_day, log_state,
	log_bytes_raw, log_bytes_stored, archived_at, git_revision, external_run_url,
	external_run_name, launched_by`

// Put writes or replaces an execution. Idempotent on pod_uid: the watcher may
// deliver the same terminal pod on resync, on restart, or from a second replica, and
// a duplicate row here is a duplicate line in the user's history that no later code
// could tell from a genuine second attempt.
func (s *Store) Put(ctx context.Context, e archive.Execution) error {
	const q = `INSERT INTO execution (` + executionColumns + `)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(pod_uid) DO UPDATE SET
			phase=excluded.phase, reason=excluded.reason, message=excluded.message,
			exit_code=excluded.exit_code, failed_container=excluded.failed_container,
			restart_count=excluded.restart_count, finished_at=excluded.finished_at,
			duration_ms=excluded.duration_ms, image_digest=excluded.image_digest,
			node_name=excluded.node_name, archived_at=excluded.archived_at,
			-- git_revision is read out of the clone container's output, so it is only known
			-- on the *second* Put — the one the archiver makes after the capture succeeded.
			-- Leaving it out of this list would mean the column was written once, empty, and
			-- never again. Every informer resync then delivers the pod again, mapped afresh and
			-- without the revision: an empty value means "not read this time", as for the run
			-- link below, and the stored commit stands (audit BUG-35).
			git_revision=CASE WHEN excluded.git_revision <> ''
				THEN excluded.git_revision ELSE execution.git_revision END,
			-- The one exception to "the last delivery wins", and it is deliberate rather than a
			-- COALESCE nobody would read twice.
			--
			-- Every other column above is a fact about the pod, which the informer still holds on
			-- every delivery. These two are read from ARC's EphemeralRunner, which ARC deletes
			-- *with* the pod — so the first delivery may resolve them and every later one (a
			-- resync, a restart, a second replica) legitimately reads nothing. Writing that
			-- emptiness through would erase the link by the very mechanism that exists to make
			-- archiving reliable: the redelivery whose whole purpose is to be harmless.
			--
			-- So an empty incoming value means "I could not look it up", never "there is none",
			-- and the stored value stands. Both columns follow the rule because they come from the
			-- same object and disappear together; keeping the name and losing the URL would leave
			-- a row displaying a run it cannot link to.
			--
			-- The cost is that a link cannot be *cleared* through Put, only corrected. Nothing
			-- asks to clear one — an EphemeralRunner that existed does not stop having existed —
			-- and paying for that with a lost link on every resync is the wrong trade.
			external_run_url=CASE WHEN excluded.external_run_url <> ''
				THEN excluded.external_run_url ELSE execution.external_run_url END,
			external_run_name=CASE WHEN excluded.external_run_name <> ''
				THEN excluded.external_run_name ELSE execution.external_run_name END`
	_, err := s.meta.ExecContext(ctx, q,
		e.ID, string(e.SourceKind), nullString(e.SourceKey), e.SourceName, e.SourceGeneration,
		e.Cluster, e.Namespace, e.WorkloadKind, e.WorkloadName, e.JobName, e.JobUID,
		e.PodName, e.PodUID, e.NodeName, string(e.Trigger), nullMillis(e.ScheduledFor),
		e.CreatedAt.UnixMilli(), nullMillis(e.StartedAt), nullMillis(e.FinishedAt),
		e.DurationMS, string(e.Phase), e.Reason, e.Message, nullInt32(e.ExitCode),
		e.FailedContainer, e.RestartCount, e.ImageRequested, e.ImageDigest, e.SpecHash,
		nullString(e.LogDay), string(e.LogState), e.LogBytesRaw, e.LogBytesStored,
		e.ArchivedAt.UnixMilli(), e.GitRevision, e.ExternalRunURL, e.ExternalRunName, e.LaunchedBy)
	if err != nil {
		return fmt.Errorf("put execution %s (pod %s): %w", e.ID, e.PodUID, err)
	}
	if len(e.Parameters) == 0 && len(e.Options) == 0 && len(e.HostResults) == 0 &&
		len(e.Dependencies) == 0 && len(e.Steps) == 0 {
		return nil
	}
	tx, err := s.meta.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin children for execution %s: %w", e.ID, err)
	}
	defer tx.Rollback()
	for _, p := range e.Parameters {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO execution_parameter (execution_id, name, value) VALUES (?,?,?)`,
			e.ID, p.Name, p.Value); err != nil {
			return fmt.Errorf("put parameter %s of execution %s: %w", p.Name, e.ID, err)
		}
	}
	for _, o := range e.Options {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO execution_option (execution_id, name, value) VALUES (?,?,?)`,
			e.ID, o.Name, o.Value); err != nil {
			return fmt.Errorf("put option %s of execution %s: %w", o.Name, e.ID, err)
		}
	}
	// REPLACE on (execution_id, host), which is the whole of the idempotency here: delivery is
	// at-least-once, and a redelivered pod must produce the same table rather than a doubled one.
	// The ordinal is rewritten with it, so a re-parse that read the hosts in a different order
	// corrects itself instead of interleaving two orderings.
	for i, h := range e.HostResults {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO execution_host_result
			 (execution_id, host, ordinal, ok, changed, unreachable, failed, skipped, rescued, ignored)
			 VALUES (?,?,?,?,?,?,?,?,?,?)`,
			e.ID, h.Host, i, h.OK, h.Changed, h.Unreachable, h.Failed, h.Skipped, h.Rescued,
			h.Ignored); err != nil {
			return fmt.Errorf("put host result %s of execution %s: %w", h.Host, e.ID, err)
		}
	}
	for i, d := range e.Dependencies {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO execution_dependency (execution_id, name, ordinal, version)
			 VALUES (?,?,?,?)`,
			e.ID, d.Name, i, d.Version); err != nil {
			return fmt.Errorf("put dependency %s of execution %s: %w", d.Name, e.ID, err)
		}
	}
	// REPLACE on (execution_id, ordinal): a redelivered pod has the same containers in the same order,
	// so it rewrites the same rows — with the later delivery's states, which is the point when the
	// first one was a provisional row for a blocked pod. An empty Steps writes nothing and leaves the
	// stored ones standing, for the same reason as the run link above: "not read this time" is not
	// "there were none".
	for i, st := range e.Steps {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO execution_step
			 (execution_id, ordinal, container, is_init, state, exit_code, reason, started_at, finished_at)
			 VALUES (?,?,?,?,?,?,?,?,?)`,
			e.ID, i, st.Container, boolInt(st.IsInit), string(st.State), nullInt32(st.ExitCode), st.Reason,
			nullMillis(st.StartedAt), nullMillis(st.FinishedAt)); err != nil {
			return fmt.Errorf("put step %s of execution %s: %w", st.Container, e.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit children for execution %s: %w", e.ID, err)
	}
	return nil
}

// Get returns one execution with its parameters.
func (s *Store) Get(ctx context.Context, id string) (archive.Execution, error) {
	row := s.meta.QueryRowContext(ctx,
		`SELECT `+executionColumns+` FROM execution WHERE id = ?`, id)
	e, err := scanExecution(row)
	if errors.Is(err, sql.ErrNoRows) {
		return archive.Execution{}, fmt.Errorf("execution %s: %w", id, archive.ErrNotFound)
	}
	if err != nil {
		return archive.Execution{}, fmt.Errorf("get execution %s: %w", id, err)
	}
	if e.Parameters, err = s.parameters(ctx, id); err != nil {
		return archive.Execution{}, err
	}
	if e.Options, err = s.options(ctx, id); err != nil {
		return archive.Execution{}, err
	}
	if e.HostResults, err = s.hostResults(ctx, id); err != nil {
		return archive.Execution{}, err
	}
	if e.Dependencies, err = s.dependencies(ctx, id); err != nil {
		return archive.Execution{}, err
	}
	if e.Steps, err = s.steps(ctx, id); err != nil {
		return archive.Execution{}, err
	}
	return e, nil
}

// GetByPodUID resolves the watcher's idempotency key.
func (s *Store) GetByPodUID(ctx context.Context, podUID string) (archive.Execution, error) {
	row := s.meta.QueryRowContext(ctx,
		`SELECT `+executionColumns+` FROM execution WHERE pod_uid = ?`, podUID)
	e, err := scanExecution(row)
	if errors.Is(err, sql.ErrNoRows) {
		return archive.Execution{}, fmt.Errorf("pod %s: %w", podUID, archive.ErrNotFound)
	}
	if err != nil {
		return archive.Execution{}, fmt.Errorf("get execution by pod %s: %w", podUID, err)
	}
	return e, nil
}

func (s *Store) parameters(ctx context.Context, id string) ([]archive.ExecutionParameter, error) {
	rows, err := s.meta.QueryContext(ctx,
		`SELECT name, value FROM execution_parameter WHERE execution_id = ? ORDER BY name`, id)
	if err != nil {
		return nil, fmt.Errorf("read parameters of execution %s: %w", id, err)
	}
	defer rows.Close()
	var out []archive.ExecutionParameter
	for rows.Next() {
		var p archive.ExecutionParameter
		if err := rows.Scan(&p.Name, &p.Value); err != nil {
			return nil, fmt.Errorf("scan parameter of execution %s: %w", id, err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) options(ctx context.Context, id string) ([]archive.ExecutionParameter, error) {
	rows, err := s.meta.QueryContext(ctx,
		`SELECT name, value FROM execution_option WHERE execution_id = ? ORDER BY name`, id)
	if err != nil {
		return nil, fmt.Errorf("read options of execution %s: %w", id, err)
	}
	defer rows.Close()
	var out []archive.ExecutionParameter
	for rows.Next() {
		var o archive.ExecutionParameter
		if err := rows.Scan(&o.Name, &o.Value); err != nil {
			return nil, fmt.Errorf("scan option of execution %s: %w", id, err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// hostResults returns the per-host summary in the order the runtime printed it.
//
// ORDER BY ordinal and not by host: the play's own order is information — it is the order the hosts
// were acted on — and alphabetical would silently reorder a mixed inventory into something the log
// does not show. Nil when there are no rows, which is the case the run page must render as "—".
func (s *Store) hostResults(ctx context.Context, id string) ([]archive.HostResult, error) {
	rows, err := s.meta.QueryContext(ctx,
		`SELECT host, ok, changed, unreachable, failed, skipped, rescued, ignored
		 FROM execution_host_result WHERE execution_id = ? ORDER BY ordinal`, id)
	if err != nil {
		return nil, fmt.Errorf("read host results of execution %s: %w", id, err)
	}
	defer rows.Close()
	var out []archive.HostResult
	for rows.Next() {
		var h archive.HostResult
		if err := rows.Scan(&h.Host, &h.OK, &h.Changed, &h.Unreachable, &h.Failed,
			&h.Skipped, &h.Rescued, &h.Ignored); err != nil {
			return nil, fmt.Errorf("scan host result of execution %s: %w", id, err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// steps returns the containers in the order they ran. Nil for a row archived before steps were.
func (s *Store) steps(ctx context.Context, id string) ([]archive.Step, error) {
	rows, err := s.meta.QueryContext(ctx,
		`SELECT container, is_init, state, exit_code, reason, started_at, finished_at
		 FROM execution_step WHERE execution_id = ? ORDER BY ordinal`, id)
	if err != nil {
		return nil, fmt.Errorf("read steps of execution %s: %w", id, err)
	}
	defer rows.Close()
	var out []archive.Step
	for rows.Next() {
		var (
			st              archive.Step
			state           string
			exit            sql.NullInt32
			started, finish sql.NullInt64
		)
		if err := rows.Scan(&st.Container, &st.IsInit, &state, &exit, &st.Reason, &started, &finish); err != nil {
			return nil, fmt.Errorf("scan step of execution %s: %w", id, err)
		}
		st.State = archive.StepState(state)
		if exit.Valid {
			st.ExitCode = &exit.Int32
		}
		st.StartedAt, st.FinishedAt = fromNullMillis(started), fromNullMillis(finish)
		out = append(out, st)
	}
	return out, rows.Err()
}

// dependencies returns what the installer reported, in the order it printed — which puts a
// collection before the requirements it dragged in.
func (s *Store) dependencies(ctx context.Context, id string) ([]archive.ResolvedPackage, error) {
	rows, err := s.meta.QueryContext(ctx,
		`SELECT name, version FROM execution_dependency WHERE execution_id = ? ORDER BY ordinal`, id)
	if err != nil {
		return nil, fmt.Errorf("read dependencies of execution %s: %w", id, err)
	}
	defer rows.Close()
	var out []archive.ResolvedPackage
	for rows.Next() {
		var p archive.ResolvedPackage
		if err := rows.Scan(&p.Name, &p.Version); err != nil {
			return nil, fmt.Errorf("scan dependency of execution %s: %w", id, err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// List returns executions newest first, paged by keyset cursor.
//
// Keyset and not OFFSET: the feed grows while the user pages through it, and OFFSET
// would silently skip the rows that arrived in between.
func (s *Store) List(ctx context.Context, q archive.ExecutionQuery) (archive.ExecutionPage, error) {
	var where []string
	var args []any

	if q.SourceKind != "" {
		where = append(where, "source_kind = ?")
		args = append(args, string(q.SourceKind))
	}
	if q.SourceKey != "" {
		where = append(where, "source_key = ?")
		args = append(args, q.SourceKey)
	}
	// The access-control filter. Applied in SQL rather than after the scan for two reasons: a row the
	// reader may not see is never in this process, and filtering afterwards would break the cursor —
	// a page of fifty rows would arrive with an arbitrary number of them removed.
	if q.RestrictToSourceKeys {
		if len(q.SourceKeys) == 0 {
			// Entitled to nothing means see nothing. `IN ()` is a syntax error in SQLite, so the
			// shortcut is to emit no clause — which returns every row to the one reader who may
			// have none. A contradiction is the correct clause here.
			where = append(where, "1 = 0")
		} else {
			where = append(where, "source_key IN (?"+strings.Repeat(",?", len(q.SourceKeys)-1)+")")
			for _, k := range q.SourceKeys {
				args = append(args, k)
			}
		}
	}
	if q.Namespace != "" {
		where = append(where, "namespace = ?")
		args = append(args, q.Namespace)
	}
	if q.JobName != "" {
		where = append(where, "job_name = ?")
		args = append(args, q.JobName)
	}
	if len(q.Phases) > 0 {
		marks := make([]string, len(q.Phases))
		for i, p := range q.Phases {
			marks[i] = "?"
			args = append(args, string(p))
		}
		where = append(where, "phase IN ("+strings.Join(marks, ",")+")")
	}
	if q.Since != nil {
		where = append(where, "created_at >= ?")
		args = append(args, q.Since.UnixMilli())
	}
	if q.Until != nil {
		where = append(where, "created_at < ?")
		args = append(args, q.Until.UnixMilli())
	}
	// The column and direction the cursor continues along. A cursor is (value, id) whichever the
	// column: both sort keys are integers, so one encoding serves every order.
	column, cmp, dir := "created_at", "<", "DESC"
	switch q.Order {
	case archive.OrderOldest:
		cmp, dir = ">", "ASC"
	case archive.OrderLongest:
		column = "duration_ms"
	case archive.OrderShortest:
		column, cmp, dir = "duration_ms", ">", "ASC"
	}
	if q.Cursor != "" {
		value, id, err := decodeCursor(q.Cursor)
		if err != nil {
			return archive.ExecutionPage{}, err
		}
		where = append(where, "("+column+", id) "+cmp+" (?, ?)")
		args = append(args, value, id)
	}

	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}

	sb := `SELECT ` + executionColumns + ` FROM execution`
	if len(where) > 0 {
		sb += " WHERE " + strings.Join(where, " AND ")
	}
	// One extra row decides whether there is a next page, without a COUNT.
	// By duration there is no index to walk: SQLite sorts the filtered rows. Acceptable for a sort a
	// reader asks for, and why newest-first, which the index serves, stays the default.
	sb += " ORDER BY " + column + " " + dir + ", id " + dir + " LIMIT ?"
	args = append(args, limit+1)

	rows, err := s.meta.QueryContext(ctx, sb, args...)
	if err != nil {
		return archive.ExecutionPage{}, fmt.Errorf("list executions: %w", err)
	}
	defer rows.Close()

	page := archive.ExecutionPage{Items: make([]archive.Execution, 0, limit)}
	for rows.Next() {
		e, err := scanExecution(rows)
		if err != nil {
			return archive.ExecutionPage{}, fmt.Errorf("scan execution row: %w", err)
		}
		page.Items = append(page.Items, e)
	}
	if err := rows.Err(); err != nil {
		return archive.ExecutionPage{}, fmt.Errorf("iterate executions: %w", err)
	}
	if len(page.Items) > limit {
		last := page.Items[limit-1]
		page.Items = page.Items[:limit]
		value := last.CreatedAt.UnixMilli()
		if column == "duration_ms" {
			value = last.DurationMS
		}
		page.NextCursor = encodeCursor(value, last.ID)
	}
	return page, nil
}

// SetLogState records the outcome of a capture attempt, separately from the run's
// own outcome: a successful run whose logs we could not capture is a real result and
// must not be reported as a failed run.
func (s *Store) SetLogState(ctx context.Context, id string, state archive.LogState, raw, stored int64, day string) error {
	_, err := s.meta.ExecContext(ctx,
		`UPDATE execution SET log_state=?, log_bytes_raw=?, log_bytes_stored=?, log_day=? WHERE id=?`,
		string(state), raw, stored, nullString(day), id)
	if err != nil {
		return fmt.Errorf("set log state %s on execution %s: %w", state, id, err)
	}
	return nil
}

// ExpireLogs marks every row pointing at a dropped shard. Called after the file is
// unlinked, so a crash in between leaves rows claiming logs that are gone —
// recoverable on the next pass — rather than a file nobody references.
func (s *Store) ExpireLogs(ctx context.Context, day string) (int64, error) {
	res, err := s.meta.ExecContext(ctx,
		`UPDATE execution SET log_state='expired', log_day=NULL WHERE log_day = ?`, day)
	if err != nil {
		return 0, fmt.Errorf("expire logs for %s: %w", day, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count expired rows for %s: %w", day, err)
	}
	return n, nil
}

// DeleteExecutionsBefore removes history older than the cutoff, children first.
//
// The children are deleted explicitly because they cannot be deleted any other way:
// execution_parameter and execution_notification belong to the *krow* schema component while
// execution belongs to *archive*, and a foreign key across components was deliberately never
// declared — the archive schema is shared with KubeCron and must not reference tables that other
// deployment does not have (audit INFRA-4). One transaction, children then parent, so a crash
// leaves either everything or a fully consistent smaller everything.
//
// It deletes by created_at, not by log_day: rows whose logs were already expired have no log_day
// left to filter on, and they are precisely the rows old enough to be here.
func (s *Store) DeleteExecutionsBefore(ctx context.Context, before time.Time) (int64, error) {
	tx, err := s.meta.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("delete executions before %s: %w", before.Format(time.RFC3339), err)
	}
	defer tx.Rollback()

	// Every krow-component child of `execution`. A table added to schema/krow and forgotten here
	// leaks rows no later pass can find: retention deletes the parent by created_at, and an orphan
	// keyed on an execution id that no longer exists is unreachable from every query in the product.
	for _, child := range []string{
		"execution_parameter", "execution_option", "execution_host_result",
		"execution_dependency", "execution_notification", "execution_step",
	} {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM `+child+` WHERE execution_id IN
			   (SELECT id FROM execution WHERE created_at < ?)`, before.UnixMilli()); err != nil {
			return 0, fmt.Errorf("delete %s rows before %s: %w", child, before.Format(time.RFC3339), err)
		}
	}
	res, err := tx.ExecContext(ctx,
		`DELETE FROM execution WHERE created_at < ?`, before.UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("delete executions before %s: %w", before.Format(time.RFC3339), err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count deleted executions: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit execution deletion: %w", err)
	}
	return n, nil
}

// Stats aggregates in SQL rather than streaming a day of rows into the UI process.
func (s *Store) Stats(ctx context.Context, kind archive.SourceKind, key string, since time.Time) (archive.ExecutionStats, error) {
	rows, err := s.meta.QueryContext(ctx,
		`SELECT phase, count(*), max(finished_at) FROM execution
		 WHERE source_kind=? AND source_key=? AND created_at >= ? GROUP BY phase`,
		string(kind), key, since.UnixMilli())
	if err != nil {
		return archive.ExecutionStats{}, fmt.Errorf("stats for %s/%s: %w", kind, key, err)
	}
	defer rows.Close()

	var out archive.ExecutionStats
	var lastFinished int64
	for rows.Next() {
		var phase string
		var count int64
		var finished sql.NullInt64
		if err := rows.Scan(&phase, &count, &finished); err != nil {
			return archive.ExecutionStats{}, fmt.Errorf("scan stats row: %w", err)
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
		return archive.ExecutionStats{}, fmt.Errorf("iterate stats: %w", err)
	}
	if lastFinished > 0 {
		t := time.UnixMilli(lastFinished).UTC()
		out.LastFinishedAt = &t
	}

	// Durations come from a second, bounded pass: percentiles are not expressible in
	// the GROUP BY above without a window function over the same window twice.
	if err := s.durations(ctx, kind, key, since, &out); err != nil {
		return archive.ExecutionStats{}, err
	}
	return out, nil
}

func (s *Store) durations(ctx context.Context, kind archive.SourceKind, key string, since time.Time, out *archive.ExecutionStats) error {
	rows, err := s.meta.QueryContext(ctx,
		`SELECT duration_ms FROM execution
		 WHERE source_kind=? AND source_key=? AND created_at >= ? AND duration_ms > 0
		 ORDER BY duration_ms`,
		string(kind), key, since.UnixMilli())
	if err != nil {
		return fmt.Errorf("durations for %s/%s: %w", kind, key, err)
	}
	defer rows.Close()
	var ds []int64
	for rows.Next() {
		var d int64
		if err := rows.Scan(&d); err != nil {
			return fmt.Errorf("scan duration: %w", err)
		}
		ds = append(ds, d)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate durations: %w", err)
	}
	if len(ds) == 0 {
		return nil
	}
	out.MedianDuration = time.Duration(ds[len(ds)/2]) * time.Millisecond
	out.P95Duration = time.Duration(ds[(len(ds)*95)/100]) * time.Millisecond
	return nil
}

// ---------------------------------------------------------------------------
// Logs
// ---------------------------------------------------------------------------

// Store compresses the sections in order into a single blob for the execution's day.
//
// One blob per occurrence, not one row per line. The sections are read lazily and
// streamed through the encoder, so only the compressed blob is held, never the raw output:
// buffering the raw stream, copying it and encoding the copy peaked near three times
// MaxLogBytesPerExecution per capture, times maxConcurrentCaptures (PERF-10).
// MaxLogBytesPerExecution is enforced here, because a runaway loop must not be able to fill
// the archive volume and take the product down with it. Over it, each section keeps its head and its
// tail (headtail.go), and room for the tails of the sections still to come is set aside, so a noisy
// clone cannot cost the main container its last lines.
func (s *Store) Store(ctx context.Context, executionID string, createdAt time.Time, sections []archive.LogSectionReader) (archive.LogBundle, error) {
	day := Day(createdAt)
	db, release, err := s.shard(ctx, day)
	if err != nil {
		return archive.LogBundle{}, err
	}
	defer release()

	// One goroutine and a small window: a capture is one stream among maxConcurrentCaptures, and the
	// default encoder starts a goroutine per core with buffers to match.
	var blob bytes.Buffer
	enc, err := zstd.NewWriter(&blob, zstd.WithEncoderLevel(zstd.SpeedDefault),
		zstd.WithEncoderConcurrency(1), zstd.WithLowerEncoderMem(true))
	if err != nil {
		return archive.LogBundle{}, fmt.Errorf("create zstd encoder for %s: %w", executionID, err)
	}
	defer enc.Close()
	var written int64
	bundle := archive.LogBundle{
		ExecutionID: executionID,
		Codec:       "zstd",
		CapturedAt:  time.Now().UTC(),
	}
	tail := tailPerSection(len(sections))
	for i, sec := range sections {
		offset := written
		head := archive.MaxLogBytesPerExecution - offset - int64(len(sections)-i)*(tail+maxCutMarker)
		rc, err := sec.Open(ctx)
		if err != nil {
			return archive.LogBundle{}, fmt.Errorf("open log stream for %s/%s: %w", executionID, sec.Container, err)
		}
		n, dropped, copyErr := copyHeadTail(enc, rc, head, tail)
		rc.Close()
		written += n
		if copyErr != nil {
			return archive.LogBundle{}, fmt.Errorf("read log stream for %s/%s: %w", executionID, sec.Container, copyErr)
		}
		if dropped > 0 {
			bundle.Truncated = true
		}
		bundle.Sections = append(bundle.Sections, archive.LogSection{
			Container: sec.Container, IsInit: sec.IsInit, Offset: offset, Length: n,
		})
	}

	if err := enc.Close(); err != nil {
		return archive.LogBundle{}, fmt.Errorf("finish the zstd stream for %s: %w", executionID, err)
	}

	bundle.SizeRaw = written
	bundle.SizeStored = int64(blob.Len())
	bundle.Blob = blob.Bytes()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return archive.LogBundle{}, fmt.Errorf("begin log write for %s: %w", executionID, err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`INSERT OR REPLACE INTO execution_log
		 (execution_id, codec, size_raw, size_stored, truncated, captured_at, blob)
		 VALUES (?,?,?,?,?,?,?)`,
		executionID, bundle.Codec, bundle.SizeRaw, bundle.SizeStored,
		boolInt(bundle.Truncated), bundle.CapturedAt.UnixMilli(), bundle.Blob); err != nil {
		return archive.LogBundle{}, fmt.Errorf("write log blob for %s: %w", executionID, err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM execution_log_section WHERE execution_id = ?`, executionID); err != nil {
		return archive.LogBundle{}, fmt.Errorf("clear log sections for %s: %w", executionID, err)
	}
	for i, sec := range bundle.Sections {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO execution_log_section
			 (execution_id, ordinal, container, is_init, offset_bytes, length_bytes)
			 VALUES (?,?,?,?,?,?)`,
			executionID, i, sec.Container, boolInt(sec.IsInit), sec.Offset, sec.Length); err != nil {
			return archive.LogBundle{}, fmt.Errorf("write log section %s/%s: %w", executionID, sec.Container, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return archive.LogBundle{}, fmt.Errorf("commit log write for %s: %w", executionID, err)
	}
	if err := s.touchShard(ctx, day, bundle.SizeStored); err != nil {
		return archive.LogBundle{}, err
	}
	return bundle, nil
}

// Bundle returns the metadata for an execution's logs without the blob.
func (s *Store) Bundle(ctx context.Context, executionID string) (archive.LogBundle, error) {
	day, state, err := s.logLocation(ctx, executionID)
	if err != nil {
		return archive.LogBundle{}, err
	}
	if state == archive.LogStateExpired {
		return archive.LogBundle{}, fmt.Errorf("execution %s: %w", executionID, archive.ErrShardDropped)
	}
	if day == "" {
		return archive.LogBundle{}, fmt.Errorf("execution %s has no logs: %w", executionID, archive.ErrNotFound)
	}
	db, release, err := s.shard(ctx, day)
	if err != nil {
		return archive.LogBundle{}, err
	}
	defer release()
	b := archive.LogBundle{ExecutionID: executionID}
	var truncated int
	var captured int64
	err = db.QueryRowContext(ctx,
		`SELECT codec, size_raw, size_stored, truncated, captured_at
		 FROM execution_log WHERE execution_id = ?`, executionID).
		Scan(&b.Codec, &b.SizeRaw, &b.SizeStored, &truncated, &captured)
	if errors.Is(err, sql.ErrNoRows) {
		return archive.LogBundle{}, fmt.Errorf("logs for execution %s: %w", executionID, archive.ErrNotFound)
	}
	if err != nil {
		return archive.LogBundle{}, fmt.Errorf("read log bundle %s: %w", executionID, err)
	}
	b.Truncated = truncated == 1
	b.CapturedAt = time.UnixMilli(captured).UTC()

	rows, err := db.QueryContext(ctx,
		`SELECT container, is_init, offset_bytes, length_bytes
		 FROM execution_log_section WHERE execution_id = ? ORDER BY ordinal`, executionID)
	if err != nil {
		return archive.LogBundle{}, fmt.Errorf("read log sections %s: %w", executionID, err)
	}
	defer rows.Close()
	for rows.Next() {
		var sec archive.LogSection
		var isInit int
		if err := rows.Scan(&sec.Container, &isInit, &sec.Offset, &sec.Length); err != nil {
			return archive.LogBundle{}, fmt.Errorf("scan log section %s: %w", executionID, err)
		}
		sec.IsInit = isInit == 1
		b.Sections = append(b.Sections, sec)
	}
	return b, rows.Err()
}

// Open streams the decompressed output. An empty container returns the whole stream.
//
// Streamed, and that is the point of it: decoding with DecodeAll and handing back a string held the
// whole log twice per call, up to 64 MiB for a 32 MiB log, and the run page, the API and the download
// all call it, the first once per section. A viewer opening a few large logs at once took the pod past
// its memory limit (audit PERF-8). The decoder now runs over the compressed blob as the caller reads,
// with one window of memory, and a section is the stream skipped to its offset and cut at its length.
// What stays in memory is the compressed blob, a fraction of the log for anything a job prints.
func (s *Store) Open(ctx context.Context, executionID, container string) (io.ReadCloser, error) {
	b, err := s.Bundle(ctx, executionID)
	if err != nil {
		return nil, err
	}
	var offset, length int64 = 0, -1
	if container != "" {
		found := false
		for _, sec := range b.Sections {
			if sec.Container == container {
				offset, length, found = sec.Offset, sec.Length, true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("container %s in execution %s: %w", container, executionID, archive.ErrNotFound)
		}
	}
	db, release, err := s.shard(ctx, mustDay(ctx, s, executionID))
	if err != nil {
		return nil, err
	}
	var blob []byte
	err = db.QueryRowContext(ctx,
		`SELECT blob FROM execution_log WHERE execution_id = ?`, executionID).Scan(&blob)
	release() // the blob is in memory now; the decoder below never touches the file
	if err != nil {
		return nil, fmt.Errorf("read log blob %s: %w", executionID, err)
	}
	// One goroutine and low memory: a log is read by one person at a time, and the default decoder
	// starts a goroutine per core with buffers to match.
	dec, err := zstd.NewReader(bytes.NewReader(blob), zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
	if err != nil {
		return nil, fmt.Errorf("create zstd decoder for %s: %w", executionID, err)
	}
	if offset > 0 {
		if _, err := io.CopyN(io.Discard, dec, offset); err != nil {
			dec.Close()
			return nil, fmt.Errorf("decompress logs for %s: %w", executionID, err)
		}
	}
	var r io.Reader = dec
	if length >= 0 {
		r = io.LimitReader(dec, length)
	}
	return decoderCloser{Reader: r, dec: dec}, nil
}

// decoderCloser releases the decoder when the caller is done with the stream.
type decoderCloser struct {
	io.Reader
	dec *zstd.Decoder
}

func (d decoderCloser) Close() error {
	d.dec.Close()
	return nil
}

func mustDay(ctx context.Context, s *Store, executionID string) string {
	day, _, _ := s.logLocation(ctx, executionID)
	return day
}

func (s *Store) logLocation(ctx context.Context, executionID string) (string, archive.LogState, error) {
	var day sql.NullString
	var state string
	err := s.meta.QueryRowContext(ctx,
		`SELECT log_day, log_state FROM execution WHERE id = ?`, executionID).Scan(&day, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("execution %s: %w", executionID, archive.ErrNotFound)
	}
	if err != nil {
		return "", "", fmt.Errorf("locate logs for execution %s: %w", executionID, err)
	}
	return day.String, archive.LogState(state), nil
}

// ---------------------------------------------------------------------------
// Shards
// ---------------------------------------------------------------------------

// Ensure opens (creating and migrating if needed) the shard for a UTC day.
func (s *Store) Ensure(ctx context.Context, day string) (archive.Shard, error) {
	_, release, err := s.shard(ctx, day)
	if err != nil {
		return archive.Shard{}, err
	}
	release()
	return s.shardRow(ctx, day)
}

// shard returns the day's handle and the release the caller must call once it is done with it.
//
// Only today's shard stays open between calls. A past day's handle is closed as soon as its last user
// releases it (PERF-9): retention runs in its own pod and unlinks the files of old days, and a handle
// this process kept open held their space allocated until krow restarted, while retention reported
// them dropped. Reopening a past day costs an open per log read, which is what reading an old log is
// worth. Today's handle becomes a past day's at midnight and is closed by the next call that finds it
// idle.
//
// A shard retention has dropped is refused rather than reopened: opening its path would create an
// empty file in its place, which no retention pass would ever remove again.
func (s *Store) shard(ctx context.Context, day string) (*sql.DB, func(), error) {
	if day == "" {
		return nil, nil, errors.New("shard: empty day")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	today := Day(s.now())
	for d, h := range s.shards {
		if d != today && d != day && h.refs == 0 {
			h.db.Close()
			delete(s.shards, d)
		}
	}
	h, ok := s.shards[day]
	if !ok {
		var state string
		err := s.meta.QueryRowContext(ctx, `SELECT state FROM log_shard WHERE day = ?`, day).Scan(&state)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return nil, nil, fmt.Errorf("read the state of shard %s: %w", day, err)
		case archive.ShardState(state) == archive.ShardDropped:
			return nil, nil, fmt.Errorf("shard %s: %w", day, archive.ErrShardDropped)
		}
		path := sqlitex.ShardPath(s.logsDir, day)
		db, err := sqlitex.Open(ctx, path, sqlitex.RoleShard)
		if err != nil {
			return nil, nil, err
		}
		if err := sqlitex.Migrate(ctx, db, schema.Shard, schema.ShardMigrations); err != nil {
			db.Close()
			return nil, nil, err
		}
		if _, err := s.meta.ExecContext(ctx,
			`INSERT OR IGNORE INTO log_shard (day, path, state, created_at) VALUES (?,?, 'open', ?)`,
			day, path, time.Now().UnixMilli()); err != nil {
			db.Close()
			return nil, nil, fmt.Errorf("register shard %s: %w", day, err)
		}
		h = &shardHandle{db: db}
		s.shards[day] = h
	}
	h.refs++
	return h.db, func() { s.release(day, h) }, nil
}

// release gives a handle back, and closes it if it is a past day's and nobody else holds it. A handle
// Drop already took out of the cache was closed there and is only counted down.
func (s *Store) release(day string, h *shardHandle) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h.refs--
	if h.refs == 0 && s.shards[day] == h && day != Day(s.now()) {
		h.db.Close()
		delete(s.shards, day)
	}
}

func (s *Store) touchShard(ctx context.Context, day string, addedBytes int64) error {
	if _, err := s.meta.ExecContext(ctx,
		`UPDATE log_shard SET bytes = bytes + ?, entries = entries + 1 WHERE day = ?`,
		addedBytes, day); err != nil {
		return fmt.Errorf("update shard counters %s: %w", day, err)
	}
	return nil
}

// ListShards returns every known shard, newest day first.
func (s *Store) ListShards(ctx context.Context) ([]archive.Shard, error) {
	rows, err := s.meta.QueryContext(ctx,
		`SELECT day, path, state, bytes, entries, created_at, sealed_at, dropped_at
		 FROM log_shard ORDER BY day DESC`)
	if err != nil {
		return nil, fmt.Errorf("list shards: %w", err)
	}
	defer rows.Close()
	var out []archive.Shard
	for rows.Next() {
		var sh archive.Shard
		var state string
		var created int64
		var sealed, dropped sql.NullInt64
		if err := rows.Scan(&sh.Day, &sh.Path, &state, &sh.Bytes, &sh.Entries, &created, &sealed, &dropped); err != nil {
			return nil, fmt.Errorf("scan shard row: %w", err)
		}
		sh.State = archive.ShardState(state)
		sh.CreatedAt = time.UnixMilli(created).UTC()
		if sealed.Valid {
			t := time.UnixMilli(sealed.Int64).UTC()
			sh.SealedAt = &t
		}
		if dropped.Valid {
			t := time.UnixMilli(dropped.Int64).UTC()
			sh.DroppedAt = &t
		}
		out = append(out, sh)
	}
	return out, rows.Err()
}

func (s *Store) shardRow(ctx context.Context, day string) (archive.Shard, error) {
	all, err := s.ListShards(ctx)
	if err != nil {
		return archive.Shard{}, err
	}
	for _, sh := range all {
		if sh.Day == day {
			return sh, nil
		}
	}
	return archive.Shard{}, fmt.Errorf("shard %s: %w", day, archive.ErrNotFound)
}

// Seal marks a past day read-only.
func (s *Store) Seal(ctx context.Context, day string) error {
	if _, err := s.meta.ExecContext(ctx,
		`UPDATE log_shard SET state='sealed', sealed_at=? WHERE day=? AND state='open'`,
		time.Now().UnixMilli(), day); err != nil {
		return fmt.Errorf("seal shard %s: %w", day, err)
	}
	return nil
}

// Drop unlinks the day file. This is the whole of log retention: no DELETE over a
// blob table, no VACUUM holding a write lock while the archive is unreadable.
func (s *Store) Drop(ctx context.Context, day string) error {
	s.mu.Lock()
	if h, ok := s.shards[day]; ok {
		h.db.Close()
		delete(s.shards, day)
	}
	s.mu.Unlock()

	path := sqlitex.ShardPath(s.logsDir, day)
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove shard file %s: %w", p, err)
		}
	}
	if _, err := s.meta.ExecContext(ctx,
		`UPDATE log_shard SET state='dropped', dropped_at=? WHERE day=?`,
		time.Now().UnixMilli(), day); err != nil {
		return fmt.Errorf("mark shard %s dropped: %w", day, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

type rowScanner interface{ Scan(dest ...any) error }

func scanExecution(row rowScanner) (archive.Execution, error) {
	var e archive.Execution
	var sourceKind, trigger, phase, logState string
	var sourceKey, logDay sql.NullString
	var scheduledFor, startedAt, finishedAt sql.NullInt64
	var exitCode sql.NullInt64
	var createdAt, archivedAt int64

	if err := row.Scan(
		&e.ID, &sourceKind, &sourceKey, &e.SourceName, &e.SourceGeneration,
		&e.Cluster, &e.Namespace, &e.WorkloadKind, &e.WorkloadName, &e.JobName, &e.JobUID,
		&e.PodName, &e.PodUID, &e.NodeName, &trigger, &scheduledFor, &createdAt,
		&startedAt, &finishedAt, &e.DurationMS, &phase, &e.Reason, &e.Message,
		&exitCode, &e.FailedContainer, &e.RestartCount, &e.ImageRequested,
		&e.ImageDigest, &e.SpecHash, &logDay, &logState, &e.LogBytesRaw,
		&e.LogBytesStored, &archivedAt, &e.GitRevision, &e.ExternalRunURL, &e.ExternalRunName,
		&e.LaunchedBy,
	); err != nil {
		return archive.Execution{}, err
	}

	e.SourceKind = archive.SourceKind(sourceKind)
	e.SourceKey = sourceKey.String
	e.Trigger = archive.Trigger(trigger)
	e.Phase = archive.Phase(phase)
	e.LogState = archive.LogState(logState)
	e.LogDay = logDay.String
	e.CreatedAt = time.UnixMilli(createdAt).UTC()
	e.ArchivedAt = time.UnixMilli(archivedAt).UTC()
	if scheduledFor.Valid {
		t := time.UnixMilli(scheduledFor.Int64).UTC()
		e.ScheduledFor = &t
	}
	if startedAt.Valid {
		t := time.UnixMilli(startedAt.Int64).UTC()
		e.StartedAt = &t
	}
	if finishedAt.Valid {
		t := time.UnixMilli(finishedAt.Int64).UTC()
		e.FinishedAt = &t
	}
	if exitCode.Valid {
		v := int32(exitCode.Int64)
		e.ExitCode = &v
	}
	return e, nil
}

func encodeCursor(millis int64, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(millis, 10) + ":" + id))
}

func decodeCursor(cursor string) (int64, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, "", fmt.Errorf("decode cursor %q: %w", cursor, err)
	}
	millis, id, ok := strings.Cut(string(raw), ":")
	if !ok {
		return 0, "", fmt.Errorf("malformed cursor %q", cursor)
	}
	n, err := strconv.ParseInt(millis, 10, 64)
	if err != nil {
		return 0, "", fmt.Errorf("malformed cursor timestamp in %q: %w", cursor, err)
	}
	return n, id, nil
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullMillis(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixMilli()
}

// fromNullMillis is nullMillis read back: NULL stays nil, which is "never happened" and not the epoch.
func fromNullMillis(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := time.UnixMilli(v.Int64).UTC()
	return &t
}

func nullInt32(v *int32) any {
	if v == nil {
		return nil
	}
	return int64(*v)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
