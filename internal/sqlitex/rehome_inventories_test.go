package sqlitex_test

import (
	"strings"
	"testing"

	"krow/internal/sqlitex"
	"krow/schema"
)

// TestOrphanedInventoriesMoveToTheDefaultOrganisation is migration 0038: an inventory whose
// organisation was deleted before BUG-36 was fixed is rehomed, and one whose organisation exists is
// not touched.
func TestOrphanedInventoriesMoveToTheDefaultOrganisation(t *testing.T) {
	ctx := t.Context()
	db := openDB(t)

	var before []string
	for _, f := range schema.MetaMigrations {
		if strings.HasPrefix(f, "krow/0038_") {
			break
		}
		before = append(before, f)
	}
	if err := sqlitex.Migrate(ctx, db, schema.Meta, before); err != nil {
		t.Fatalf("migrate to 0037: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO organisation (id, name, display_name, created_at, updated_at) VALUES ('01KEPT', 'kept', '', 1, 1)`,
		`INSERT INTO inventory (id, name, namespace, content, created_at, updated_at, organisation_id)
		 VALUES ('01ORPHAN', 'edge', 'krow-jobs', 'a', 1, 1, '01GONE'),
		        ('01OWNED', 'core', 'krow-jobs', 'b', 1, 1, '01KEPT')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("apply 0038: %v", err)
	}

	owner := func(id string) string {
		var org string
		if err := db.QueryRowContext(ctx, `SELECT organisation_id FROM inventory WHERE id = ?`, id).Scan(&org); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		return org
	}
	var fallback string
	if err := db.QueryRowContext(ctx, `SELECT id FROM organisation WHERE name = 'default'`).Scan(&fallback); err != nil {
		t.Fatalf("default organisation: %v", err)
	}
	if got := owner("01ORPHAN"); got != fallback {
		t.Errorf("the orphan is owned by %q, want the default organisation %q", got, fallback)
	}
	if got := owner("01OWNED"); got != "01KEPT" {
		t.Errorf("an owned inventory moved to %q", got)
	}
}
