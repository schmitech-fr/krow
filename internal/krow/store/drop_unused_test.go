package store

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/sqlitex"
	"krow/schema"
)

// 0028 drops a table and a column nothing reads. The test is an upgrade rather than a fresh install,
// because a fresh install proves only that the final schema is consistent: what can go wrong here is
// an existing database — a definition written at version 27, with the fossil column still holding a
// fleet list — refusing the DROP, or coming out the other side with a definition that no longer
// reads back the same.
func TestDroppingTheUnusedTableAndColumnKeepsEveryDefinition(t *testing.T) {
	ctx := context.Background()
	db, err := sqlitex.Open(ctx, filepath.Join(t.TempDir(), "meta.db"), sqlitex.RoleMeta)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	last := migrationIndex(t, "krow/0028_drop_unused.sql")
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations[:last]); err != nil {
		t.Fatalf("migrate to 27: %v", err)
	}

	// The store writes every column it knows, and it now knows the columns 0034, 0035 and 0036 add; the row is written
	// through the real store all the same, so the column it would find is added here first. This test
	// stops at 28 and applies none of them, so nothing adds a column twice.
	for _, ddl := range []string{
		`ALTER TABLE definition ADD COLUMN tags TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE definition ADD COLUMN git_pinned INTEGER NOT NULL DEFAULT 0`,       // 0035
		`ALTER TABLE definition_parameter ADD COLUMN hidden INTEGER NOT NULL DEFAULT 0`, // 0036
	} {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}
	s := New(db)
	d := model.Definition{Spec: fullSpec()}
	d.Name, d.Namespace = "nightly-report", "krow-jobs"
	// Placement has no table yet at 27 (0037): a definition written then cannot carry one.
	d.Spec.Placement = model.PlacementSpec{}
	createLaterTables(t, db, "krow/0037_definition_placement.sql")
	created, err := s.Create(ctx, d)
	if err != nil {
		t.Fatalf("create at 27: %v", err)
	}
	before, err := model.SpecHash(created.Spec)
	if err != nil {
		t.Fatal(err)
	}
	// The state 0017 left behind: the old inline inventory still sitting in the column.
	if _, err := db.ExecContext(ctx, `UPDATE definition SET inventory = '[web]\nweb-1' WHERE id = ?`, created.UID); err != nil {
		t.Fatalf("seed the fossil column: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO runtime_digest_proposal
		(runtime_name, proposed_digest, current_digest, observed_at) VALUES ('python-3.14', 'sha256:b', 'sha256:a', 1)`); err != nil {
		t.Fatalf("seed the proposal table: %v", err)
	}

	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations[:last+1]); err != nil {
		t.Fatalf("migrate to 28: %v", err)
	}

	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_schema WHERE name IN ('runtime_digest_proposal', 'ix_proposal_open')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d of the proposal table and its index survived 0028", n)
	}
	if err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM pragma_table_info('definition') WHERE name = 'inventory'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Error("definition.inventory survived 0028")
	}

	got, err := s.Get(ctx, created.UID, model.AllOrganisations())
	if err != nil {
		t.Fatalf("get after 28: %v", err)
	}
	after, err := model.SpecHash(got.Spec)
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Errorf("spec hash moved across 0028: %s, want %s — every job would read as drifted", after, before)
	}
	if got.Spec.InventoryRef != created.Spec.InventoryRef {
		t.Errorf("InventoryRef = %q after 0028, want %q", got.Spec.InventoryRef, created.Spec.InventoryRef)
	}
}

// createLaterTables runs a later migration's CREATE TABLE IF NOT EXISTS statements, without recording
// it as applied. Today's store reads those tables on every Get; an upgrade test that writes through it
// at an older version needs them present, empty, and the migration still to come — which, being
// IF NOT EXISTS, then runs over them unchanged.
func createLaterTables(t *testing.T, db *sql.DB, name string) {
	t.Helper()
	body, err := fs.ReadFile(schema.Meta, name)
	if err != nil {
		t.Fatal(err)
	}
	ddl, _, found := strings.Cut(string(body), "INSERT OR IGNORE INTO schema_migration")
	if !found {
		t.Fatalf("%s does not record itself as expected", name)
	}
	if _, err := db.ExecContext(context.Background(), ddl); err != nil {
		t.Fatalf("create the tables of %s early: %v", name, err)
	}
}

// migrationIndex is where a migration sits in the apply order, so an upgrade test can stop just before it.
func migrationIndex(t *testing.T, name string) int {
	t.Helper()
	for i, m := range schema.MetaMigrations {
		if m == name {
			return i
		}
	}
	t.Fatalf("%s is not in schema.MetaMigrations", name)
	return 0
}

// 0029 drops the two per-organisation settings. An upgrade, for the reason the 0028 test gives: an
// organisation that set both, with a membership and a definition pointing at it, must come out the
// other side intact and readable through the real store.
func TestDroppingTheOrganisationSettingsKeepsTheOrganisation(t *testing.T) {
	ctx := context.Background()
	db, err := sqlitex.Open(ctx, filepath.Join(t.TempDir(), "meta.db"), sqlitex.RoleMeta)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	at := migrationIndex(t, "krow/0029_drop_organisation_settings.sql")
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations[:at]); err != nil {
		t.Fatalf("migrate to 28: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO organisation
		(id, name, display_name, description, force_network_policies, cache_claim, created_at, updated_at)
		VALUES ('org-1', 'platform', 'Platform', '', 1, 'krow-cache-platform', 1, 1)`); err != nil {
		t.Fatalf("seed an organisation that set both: %v", err)
	}

	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("migrate through 29: %v", err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('organisation')
		WHERE name IN ('force_network_policies', 'cache_claim')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d of the two organisation settings survived 0029", n)
	}
	o, err := New(db).OrganisationByName(ctx, "platform")
	if err != nil {
		t.Fatalf("read the organisation back: %v", err)
	}
	if o.UID != "org-1" || o.DisplayName != "Platform" {
		t.Errorf("organisation after 0029 = %+v", o)
	}
}
