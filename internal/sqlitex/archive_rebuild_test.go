package sqlitex_test

import (
	"database/sql"
	"strconv"
	"strings"
	"testing"

	"krow/internal/sqlitex"
	"krow/schema"
)

// archive/0003 rebuilds `execution`, and it is the first rebuild in the *shared* component. Two
// things make it worth its own file rather than another case beside the definition ones.
//
// The table is the archive's whole content: a rebuild that lost a row loses history that nothing
// can regenerate, because the pod it described has been garbage-collected by Kubernetes long since.
//
// And it carries six indexes, three of them non-obvious — one UNIQUE index that Put upserts on and
// two partial ones. A DROP takes all six with it, and a rebuild that recreated five, or recreated
// the sixth without its WHERE clause, would be invisible: every query still returns the right rows,
// just slowly, and the missing UNIQUE would show up only as duplicated history months later. So the
// index definitions are compared as *text*, before and after — sqlite_master stores the statement
// verbatim, which turns "I copied them faithfully" into something the build can check.

// migrationsBefore and migrationsThrough bracket one migration: the list that builds the database
// as it was before it, and the list that stops at it. Both keep every other component whole, since
// the seeded children below live in krow's tables.
//
// The cut is by *version within the component*, not by removing the one named file, and that
// distinction became load-bearing the moment the archive component grew a fourth version.
// sqlitex.Migrate skips by highest applied version per component: a "before" list that still
// carried archive/0004 would record the component at 4, and the migration under test would then be
// skipped rather than applied — a test asserting a rebuild's blast radius against a database no
// rebuild ever touched. Green, and proving nothing.
//
// The "through" half exists for the same arithmetic seen from the other end: applying every later
// migration in the same step would compare a column set taken before the rebuild against one that
// has since grown columns from a migration this test is not about, and report the rebuild as having
// changed the table.
func migrationsBefore(t *testing.T, file string) []string {
	t.Helper()
	return migrationsUpTo(t, file, false)
}

func migrationsThrough(t *testing.T, file string) []string {
	t.Helper()
	return migrationsUpTo(t, file, true)
}

func migrationsUpTo(t *testing.T, file string, inclusive bool) []string {
	t.Helper()
	component, version := migrationID(t, file)
	var out []string
	var found bool
	for _, f := range schema.MetaMigrations {
		c, v := migrationID(t, f)
		if f == file {
			found = true
		}
		if c == component && (v > version || (v == version && !inclusive)) {
			continue
		}
		out = append(out, f)
	}
	if !found {
		t.Fatalf("%s is not in schema.MetaMigrations: the migration is written but not registered", file)
	}
	return out
}

// migrationID splits "archive/0003_observed_workload_kind.sql" into ("archive", 3). It repeats
// sqlitex's own unexported parser rather than exporting it: the production code has no caller for
// it, and an exported function that exists only for a test is one a future reader has to check is
// not part of the contract.
func migrationID(t *testing.T, file string) (string, int) {
	t.Helper()
	component, base, ok := strings.Cut(file, "/")
	if !ok {
		t.Fatalf("migration %s: expected a <component>/<version>_<name>.sql path", file)
	}
	digits, _, ok := strings.Cut(strings.TrimPrefix(base, "shard_"), "_")
	if !ok {
		t.Fatalf("migration %s: expected a <version>_<name>.sql file name", file)
	}
	version, err := strconv.Atoi(digits)
	if err != nil {
		t.Fatalf("migration %s: %q is not a version number", file, digits)
	}
	return component, version
}

// executionChildren are the krow-component tables keyed on execution_id. They carry no declared
// FOREIGN KEY — `execution` belongs to the shared archive component and a second product must not
// inherit krow's tables — so DROP TABLE execution should cascade to none of them. "Should" is what
// this list turns into "does".
var executionChildren = []string{
	"execution_parameter",
	"execution_option",
	"execution_host_result",
	"execution_dependency",
	"execution_notification",
}

func seedExecutionWithEveryChild(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	ctx := t.Context()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("seed (%s): %v", q[:min(48, len(q))], err)
		}
	}
	// 'CronJob' because this row is written against the *old* schema, where it is the only thing
	// a krow.definition row may say. That it survives the rebuild unchanged is half the point.
	exec(`INSERT INTO execution
		(id,source_kind,source_key,source_name,source_generation,cluster,namespace,
		 workload_kind,workload_name,job_name,job_uid,pod_name,pod_uid,node_name,
		 trigger_kind,scheduled_for,created_at,started_at,finished_at,duration_ms,
		 phase,reason,message,exit_code,failed_container,restart_count,
		 image_requested,image_digest,spec_hash,log_day,log_state,log_bytes_raw,
		 log_bytes_stored,archived_at,git_revision)
		VALUES (?, 'krow.definition','def-1','nightly-report',7,'','krow-jobs',
		        'CronJob','krow-nightly-report','krow-nightly-report-1','job-uid-1',
		        'krow-nightly-report-1-abcde','pod-uid-1','node-3',
		        'scheduled',1700000000000,1700000001000,1700000002000,1700000003000,1500,
		        'Failed','Error','container exited 1',1,'main',2,
		        'python:3.12','python@sha256:beef','sha256:spec','2026-09-01','stored',4096,
		        1024,1700000004000,'0123456789abcdef0123456789abcdef01234567')`, id)
	exec(`INSERT INTO execution_parameter (execution_id,name,value) VALUES (?,'REPORT_DATE','2026-09-01')`, id)
	exec(`INSERT INTO execution_option (execution_id,name,value) VALUES (?,'check','true')`, id)
	exec(`INSERT INTO execution_host_result
	      (execution_id,host,ordinal,ok,changed,unreachable,failed,skipped,rescued,ignored)
	      VALUES (?,'edge-01',0,3,1,0,0,2,0,0)`, id)
	exec(`INSERT INTO execution_dependency (execution_id,name,ordinal,version)
	      VALUES (?,'community.general',0,'9.0.1')`, id)
	exec(`INSERT INTO execution_notification (execution_id,target,state,error,attempts,updated_at)
	      VALUES (?,'ops-slack','sent','',1,1700000005000)`, id)
}

// columnSignature is (name, type, notnull, default, pk) for every column, in declaration order.
// A transcription slip in the rebuilt DDL — a dropped column, a changed default, an INTEGER become
// TEXT — moves this string.
func columnSignature(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `SELECT name, type, "notnull", ifnull(dflt_value,'<none>'), pk
		FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		t.Fatalf("table_info %s: %v", table, err)
	}
	defer rows.Close()
	var sig string
	for rows.Next() {
		var name, typ, dflt string
		var notnull, pk int
		if err := rows.Scan(&name, &typ, &notnull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		sig += name + " " + typ + " notnull=" + itoa(notnull) + " default=" + dflt + " pk=" + itoa(pk) + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("table_info rows: %v", err)
	}
	return sig
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	return "1"
}

// indexStatements returns the stored CREATE INDEX text for every explicit index on a table, keyed
// by name. Auto-indexes (the PRIMARY KEY's own) are excluded: they have no statement text, and the
// primary key is already covered by columnSignature.
func indexStatements(t *testing.T, db *sql.DB, table string) map[string]string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(),
		`SELECT name, sql FROM sqlite_master WHERE type = 'index' AND tbl_name = ? AND sql IS NOT NULL`,
		table)
	if err != nil {
		t.Fatalf("sqlite_master indexes on %s: %v", table, err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, stmt string
		if err := rows.Scan(&name, &stmt); err != nil {
			t.Fatalf("scan index row: %v", err)
		}
		out[name] = stmt
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("index rows: %v", err)
	}
	return out
}

// TestTheExecutionRebuildKeepsTheRowsTheChildrenAndAllSixIndexes.
//
// The migration's blast radius, checked rather than reasoned about. Everything here would be silent
// in production: a lost row is history Kubernetes cannot re-issue, a cascaded child is a play's host
// table gone, and a missing UNIQUE index turns every informer redelivery into a second line in
// somebody's run history.
func TestTheExecutionRebuildKeepsTheRowsTheChildrenAndAllSixIndexes(t *testing.T) {
	ctx := t.Context()
	db := openDB(t)

	const migration = "archive/0003_observed_workload_kind.sql"
	before := migrationsBefore(t, migration)
	if err := sqlitex.Migrate(ctx, db, schema.Meta, before); err != nil {
		t.Fatalf("migrate to the state before %s: %v", migration, err)
	}
	seedExecutionWithEveryChild(t, db, "01SEED")

	wantIndexes := indexStatements(t, db, "execution")
	if len(wantIndexes) != 6 {
		t.Fatalf("expected 6 explicit indexes on execution before the rebuild, got %d: %v",
			len(wantIndexes), wantIndexes)
	}
	wantColumns := columnSignature(t, db, "execution")

	// The rebuild, and nothing after it: the column set is compared across this step, so a later
	// migration adding a column here would read as the rebuild having changed the table.
	if err := sqlitex.Migrate(ctx, db, schema.Meta, migrationsThrough(t, migration)); err != nil {
		t.Fatalf("apply %s: %v", migration, err)
	}

	if got := countRows(t, db, "execution"); got != 1 {
		t.Fatalf("execution has %d rows after the rebuild, want 1: the copy lost history", got)
	}
	// Named columns, because a shifted value would be worse than a lost one and count(*) cannot
	// see it.
	var kind, name, revision, logDay string
	var restarts int
	if err := db.QueryRowContext(ctx,
		`SELECT workload_kind, source_name, git_revision, log_day, restart_count
		   FROM execution WHERE id = '01SEED'`).
		Scan(&kind, &name, &revision, &logDay, &restarts); err != nil {
		t.Fatalf("read the carried-over row: %v", err)
	}
	if kind != "CronJob" || name != "nightly-report" || restarts != 2 ||
		revision != "0123456789abcdef0123456789abcdef01234567" || logDay != "2026-09-01" {
		t.Errorf("the carried-over row changed: kind=%q name=%q revision=%q log_day=%q restarts=%d",
			kind, name, revision, logDay, restarts)
	}

	// The cascade the rebuild marker exists for. It is not in play here — no table declares a
	// foreign key to execution — and this is what says so out loud.
	for _, child := range executionChildren {
		if got := countRows(t, db, child); got != 1 {
			t.Errorf("%s has %d rows after the rebuild, want 1: DROP TABLE execution cascaded", child, got)
		}
	}

	if got := columnSignature(t, db, "execution"); got != wantColumns {
		t.Errorf("the rebuilt column set differs.\nbefore:\n%s\nafter:\n%s", wantColumns, got)
	}

	gotIndexes := indexStatements(t, db, "execution")
	for name, want := range wantIndexes {
		got, ok := gotIndexes[name]
		if !ok {
			t.Errorf("index %s was dropped with the table and never recreated", name)
			continue
		}
		// Byte-for-byte: a partial index recreated without its WHERE clause, or the pod-uid index
		// recreated without UNIQUE, is a working database with a broken guarantee.
		if got != want {
			t.Errorf("index %s was recreated differently.\nbefore: %s\nafter:  %s", name, want, got)
		}
	}
	for name := range gotIndexes {
		if _, ok := wantIndexes[name]; !ok {
			t.Errorf("index %s appeared from nowhere: the rebuild is doing more than it says", name)
		}
	}
}

// TestTheRebuiltCheckConstrainsKrowsRowsAndNotTheClusters asserts the rule the migration exists for
// at the level it is written: SQL. The store-level version lives in internal/archive/sqlitearchive
// and is the one that reproduces the reported failure; this one pins the constraint itself, so a
// later rebuild of this table that quietly dropped the CHECK would be caught here.
func TestTheRebuiltCheckConstrainsKrowsRowsAndNotTheClusters(t *testing.T) {
	ctx := t.Context()
	db := openDB(t)
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	insert := func(id, sourceKind, sourceKey, workloadKind string) error {
		_, err := db.ExecContext(ctx,
			`INSERT INTO execution
			 (id,source_kind,source_key,namespace,workload_kind,workload_name,job_name,
			  pod_name,pod_uid,trigger_kind,created_at,phase,archived_at)
			 VALUES (?,?,?,'krow-jobs',?,'w','j','p',?,'unknown',1,'Succeeded',1)`,
			id, sourceKind, nullable(sourceKey), workloadKind, "uid-"+id)
		return err
	}

	// An owner krow could never have enumerated, which is the whole reason the list was the wrong
	// shape of constraint for these rows.
	if err := insert("A", "observed", "", "EphemeralRunner"); err != nil {
		t.Errorf("an observed row must accept the cluster's own kind: %v", err)
	}
	// An unowned pod. Named explicitly because it is the value most likely to be assumed a default.
	if err := insert("B", "observed", "", "Pod"); err != nil {
		t.Errorf("an unowned observed pod must be storable: %v", err)
	}
	// "Not known", which this table spells as the empty string everywhere else.
	if err := insert("C", "observed", "", ""); err != nil {
		t.Errorf("an observed row with no known owner kind must be storable: %v", err)
	}
	// krow's own rows keep the old rule, which is why the CHECK is conditional rather than gone.
	if err := insert("D", "krow.definition", "def-1", "EphemeralRunner"); err == nil {
		t.Error("a krow.definition row must still be a CronJob or a Job")
	}
	if err := insert("E", "krow.definition", "def-1", ""); err == nil {
		t.Error("a krow.definition row with no workload kind must still be refused")
	}
	// And the two that are krow's own remain acceptable.
	for i, k := range []string{"CronJob", "Job"} {
		if err := insert(string(rune('F'+i)), "krow.definition", "def-1", k); err != nil {
			t.Errorf("a krow.definition %s must still be storable: %v", k, err)
		}
	}
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
