package sqlitex_test

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"krow/internal/sqlitex"
	"krow/schema"
)

// Migration 0003 rebuilds the definition table, and a rebuild is the most dangerous shape a
// migration can take in SQLite: with foreign keys enabled, DROP TABLE performs an implicit DELETE
// that fires ON DELETE CASCADE, so dropping the parent deletes every child row. A probe against
// this schema confirmed it — one parameter row became zero.
//
// So these tests are not about the new value being accepted. They are about the eight child
// tables surviving, the pragma being restored afterwards, and the column set being unchanged.
// Each of those failing would be silent in production and unrecoverable.

// upTo applies migrations through the given krow version, so a test can build a database in the
// state that existed *before* the rebuild and then migrate it.
func upTo(t *testing.T, db *sql.DB, version int) {
	t.Helper()
	var files []string
	for _, f := range schema.MetaMigrations {
		files = append(files, f)
		if strings.Contains(f, "krow/") && strings.HasPrefix(filepath.Base(f), pad(version)) {
			break
		}
	}
	if err := sqlitex.Migrate(t.Context(), db, schema.Meta, files); err != nil {
		t.Fatalf("migrate to krow v%d: %v", version, err)
	}
}

func pad(v int) string {
	s := "000" + string(rune('0'+v))
	return s[len(s)-4:]
}

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sqlitex.Open(t.Context(), filepath.Join(t.TempDir(), "meta.db"), sqlitex.RoleMeta)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// seedDefinitionWithEveryChild inserts one definition plus a row in each of the eight child
// tables, so the rebuild has something to lose in every relationship.
func seedDefinitionWithEveryChild(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	ctx := t.Context()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("seed (%s): %v", q[:min(40, len(q))], err)
		}
	}
	exec(`INSERT INTO definition
		(id,name,namespace,spec_hash,code_kind,snippet_filename,snippet_content,runtime_kind,
		 runtime_ref,service_account,cpu_request,cpu_limit,memory_request,memory_limit,
		 deps_manager,git_project_ref,git_credential_ref,created_at,updated_at)
		VALUES (?,?,'krow-jobs','sha256:h','snippet','main.py','print(1)','catalog','python-3.12',
		        'krow-job-default','100m','1','128Mi','512Mi','pip','data-pipelines','git-token',1,1)`,
		id, "def-"+id)
	exec(`INSERT INTO definition_parameter (definition_id,name,ordinal,type,default_value)
	      VALUES (?,'REPORT_DATE',0,'choice','a')`, id)
	exec(`INSERT INTO definition_parameter_option (definition_id,parameter_name,ordinal,value)
	      VALUES (?,'REPORT_DATE',0,'a')`, id)
	exec(`INSERT INTO definition_env (definition_id,name,ordinal,value)
	      VALUES (?,'LOG_LEVEL',0,'info')`, id)
	exec(`INSERT INTO definition_secret_ref
	      (definition_id,name,ordinal,credential_ref,secret_name,secret_key,target,env_name)
	      VALUES (?,'db',0,'reporting-db','reporting-db','password','env','DB_PASSWORD')`, id)
	exec(`INSERT INTO definition_dependency (definition_id,ordinal,requirement)
	      VALUES (?,0,'requests==2.32.3')`, id)
	exec(`INSERT INTO definition_argv (definition_id,kind,ordinal,token)
	      VALUES (?,'command',0,'python')`, id)
	exec(`INSERT INTO definition_egress_cidr (definition_id,ordinal,cidr)
	      VALUES (?,0,'10.0.0.0/8')`, id)
	exec(`INSERT INTO definition_egress_port (definition_id,ordinal,protocol,port)
	      VALUES (?,0,'TCP',443)`, id)
}

var childTables = []string{
	"definition_parameter",
	"definition_parameter_option",
	"definition_env",
	"definition_secret_ref",
	"definition_dependency",
	"definition_argv",
	"definition_egress_cidr",
	"definition_egress_port",
}

func countRows(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// TestGalaxyMigrationKeepsEveryChildRow is the test the rebuild exists to satisfy.
func TestGalaxyMigrationKeepsEveryChildRow(t *testing.T) {
	ctx := t.Context()
	db := openDB(t)

	// The state before the rebuild: schema at krow v2, with data.
	upTo(t, db, 2)
	seedDefinitionWithEveryChild(t, db, "01DEF")
	seedDefinitionWithEveryChild(t, db, "01XYZ")

	before := map[string]int{}
	for _, table := range childTables {
		before[table] = countRows(t, db, table)
		if before[table] == 0 {
			t.Fatalf("%s was not seeded; the test would prove nothing", table)
		}
	}

	// Now the rebuild.
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("apply the rebuild: %v", err)
	}

	for _, table := range childTables {
		if got := countRows(t, db, table); got != before[table] {
			t.Errorf("%s: %d rows before the rebuild, %d after — the migration deleted data",
				table, before[table], got)
		}
	}
	if got := countRows(t, db, "definition"); got != 2 {
		t.Errorf("definition: %d rows after the rebuild, want 2", got)
	}

	// The values came across, not just the row count.
	var name, manager, projectRef string
	if err := db.QueryRowContext(ctx,
		`SELECT name, deps_manager, git_project_ref FROM definition WHERE id='01DEF'`).
		Scan(&name, &manager, &projectRef); err != nil {
		t.Fatalf("read the migrated row: %v", err)
	}
	if name != "def-01DEF" || manager != "pip" || projectRef != "data-pipelines" {
		t.Errorf("migrated row = %q/%q/%q, values shifted or were lost", name, manager, projectRef)
	}
}

// TestGalaxyMigrationAcceptsTheNewManagerAndStillRefusesNonsense: the point of the rebuild, plus
// the property that made it worth the risk — the CHECK is still a closed set.
func TestGalaxyMigrationAcceptsTheNewManagerAndStillRefusesNonsense(t *testing.T) {
	ctx := t.Context()
	db := openDB(t)
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	seedDefinitionWithEveryChild(t, db, "01DEF")

	if _, err := db.ExecContext(ctx,
		`UPDATE definition SET deps_manager='galaxy' WHERE id='01DEF'`); err != nil {
		t.Errorf("galaxy must now be accepted: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE definition SET deps_manager='cargo' WHERE id='01DEF'`); err == nil {
		t.Error("the CHECK must still be a closed set; 'cargo' was accepted")
	}
}

// TestHTTPSEgressMigrationKeepsRowsAndWidensTheCheck: the 0008 rebuild, held to the same bar as
// 0003 — every child row survives, a legacy deny-all row crosses unchanged, the new value is
// accepted and the CHECK stays a closed set.
func TestHTTPSEgressMigrationKeepsRowsAndWidensTheCheck(t *testing.T) {
	ctx := t.Context()
	db := openDB(t)

	// The state before this rebuild: schema at krow v7, with data carrying the legacy value.
	upTo(t, db, 7)
	seedDefinitionWithEveryChild(t, db, "01DEF")
	if _, err := db.ExecContext(ctx,
		`UPDATE definition SET egress_mode='deny-all' WHERE id='01DEF'`); err != nil {
		t.Fatalf("seed the legacy mode: %v", err)
	}

	before := map[string]int{}
	for _, table := range childTables {
		before[table] = countRows(t, db, table)
	}

	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("apply the rebuild: %v", err)
	}

	for _, table := range childTables {
		if got := countRows(t, db, table); got != before[table] {
			t.Errorf("%s: %d rows before the rebuild, %d after — the migration deleted data",
				table, before[table], got)
		}
	}
	// The legacy value crosses as data, untouched: rewriting it here would re-author every stored
	// spec behind its hash. The *meaning* changed in the code, not in the rows.
	var mode string
	if err := db.QueryRowContext(ctx,
		`SELECT egress_mode FROM definition WHERE id='01DEF'`).Scan(&mode); err != nil {
		t.Fatalf("read the migrated row: %v", err)
	}
	if mode != "deny-all" {
		t.Errorf("egress_mode = %q after the rebuild; the migration rewrote stored data", mode)
	}

	if _, err := db.ExecContext(ctx,
		`UPDATE definition SET egress_mode='https' WHERE id='01DEF'`); err != nil {
		t.Errorf("https must now be accepted: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE definition SET egress_mode='yolo' WHERE id='01DEF'`); err == nil {
		t.Error("the CHECK must still be a closed set; 'yolo' was accepted")
	}
}

// TestTheRebuildRestoresForeignKeyEnforcement is the subtle one.
//
// applyRebuild disables foreign keys on a dedicated connection. If it failed to restore them, the
// connection would rejoin the pool with enforcement off and cascades would silently stop working
// for the rest of the process's life — a far worse bug than the one the migration fixed, and one
// no later test would attribute to a migration.
func TestTheRebuildRestoresForeignKeyEnforcement(t *testing.T) {
	ctx := t.Context()
	db := openDB(t)
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	seedDefinitionWithEveryChild(t, db, "01DEF")

	// The pragma is per-connection and the pool has several, so ask every one of them. Without
	// this the test could pass by hitting a connection the rebuild never touched.
	for i := range 8 {
		var on int
		if err := db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&on); err != nil {
			t.Fatalf("read pragma (attempt %d): %v", i, err)
		}
		if on != 1 {
			t.Fatalf("foreign_keys is off on a pooled connection after the rebuild")
		}
	}

	// And prove it behaviourally: deleting the parent must still cascade.
	if _, err := db.ExecContext(ctx, `DELETE FROM definition WHERE id='01DEF'`); err != nil {
		t.Fatalf("delete: %v", err)
	}
	for _, table := range childTables {
		if got := countRows(t, db, table); got != 0 {
			t.Errorf("%s still has %d rows after its definition was deleted; "+
				"ON DELETE CASCADE is no longer being enforced", table, got)
		}
	}
}

// TestTheRebuildPreservesTheColumnSet: the migration restates the whole table by hand, so a
// transcription slip is the likely failure. Comparing the columns before and after catches a
// dropped or reordered one, which the store's positional column list would otherwise turn into
// values landing in the wrong fields.
func TestTheRebuildPreservesTheColumnSet(t *testing.T) {
	ctx := t.Context()

	columnsOf := func(db *sql.DB) []string {
		rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info('definition') ORDER BY name`)
		if err != nil {
			t.Fatalf("table_info: %v", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatalf("scan: %v", err)
			}
			out = append(out, name)
		}
		return out
	}

	old := openDB(t)
	upTo(t, old, 2)
	want := columnsOf(old)

	// Up to v3 and not "every migration", because the claim under test is that *0003's rebuild*
	// preserves the column set. Later migrations are allowed to add columns — 0004 adds
	// organisation_id — and comparing against the head would turn this into a test that fails
	// whenever anyone legitimately extends the table, which is how a real assertion gets deleted.
	migrated := openDB(t)
	upTo(t, migrated, 3)
	got := columnsOf(migrated)

	if len(got) != len(want) {
		t.Fatalf("column count changed across the rebuild: %d -> %d\n  before: %v\n  after:  %v",
			len(want), len(got), want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("column %d: %q before the rebuild, %q after", i, want[i], got[i])
		}
	}
}

// TestTheRebuildIsSkippedOnASecondStart: the process re-runs Migrate on every boot, and this
// migration is emphatically not idempotent — running it twice would rebuild a table that no
// longer needs it, and the second DROP would cascade for real.
func TestTheRebuildIsSkippedOnASecondStart(t *testing.T) {
	ctx := t.Context()
	db := openDB(t)
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	seedDefinitionWithEveryChild(t, db, "01DEF")

	for i := range 3 {
		if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
			t.Fatalf("migrate pass %d: %v", i+2, err)
		}
	}
	for _, table := range childTables {
		if got := countRows(t, db, table); got != 1 {
			t.Errorf("%s has %d rows after re-running migrations; the rebuild ran again", table, got)
		}
	}
	applied, err := sqlitex.AppliedComponents(ctx, db)
	if err != nil {
		t.Fatalf("applied: %v", err)
	}
	if applied["krow"] < 3 {
		t.Errorf("krow schema version = %d, want at least 3", applied["krow"])
	}
}

// TestRenameComponentAdoptsAPreRenameLedger: the product was renamed and the migration component
// is derived from the schema directory, so a database from before the rename would re-apply
// migration 0001 into tables that already exist — the first CREATE TABLE refuses and the process
// never starts. The shim rewrites the ledger; this proves a renamed database migrates cleanly and
// applies nothing twice.
func TestRenameComponentAdoptsAPreRenameLedger(t *testing.T) {
	ctx := t.Context()
	db := openDB(t)
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// Forge the pre-rename state: the ledger under the old component name.
	if _, err := db.ExecContext(ctx,
		`UPDATE schema_migration SET component='krun' WHERE component='krow'`); err != nil {
		t.Fatalf("forge the old ledger: %v", err)
	}

	if err := sqlitex.RenameComponent(ctx, db, "krun", "krow"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	// Migrating again must be a no-op: everything reads as applied under the new name. Were the
	// ledger still on the old name, 0001's CREATE TABLE would fail right here.
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("re-migrate after adoption: %v", err)
	}

	// And on a database with no ledger at all, the shim is a quiet no-op.
	fresh := openDB(t)
	if err := sqlitex.RenameComponent(ctx, fresh, "krun", "krow"); err != nil {
		t.Fatalf("rename on a fresh database: %v", err)
	}
	if err := sqlitex.Migrate(ctx, fresh, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("migrate the fresh database: %v", err)
	}
}
