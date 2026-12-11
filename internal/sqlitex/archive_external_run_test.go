package sqlitex_test

import (
	"strings"
	"testing"

	"krow/internal/sqlitex"
	"krow/schema"
)

// TestTheRunLinkColumnsArriveEmptyOnRowsWrittenBeforeThem.
//
// DEFINITION_OF_DONE §3: a new column's default must mean what the old absence meant. Here it does
// exactly, rather than approximately — empty reads "this run has no external counterpart krow knows
// of", which is a true statement about every row archived before archive/0004 and about every
// krow-authored job written after it. There is no backfill and none is possible: the values come
// from ARC's EphemeralRunner, which is deleted with the pod, so a later pass would have nothing to
// read.
//
// The test builds the pre-migration database and migrates it rather than asserting the DDL, because
// what matters is the row: an ALTER TABLE that dropped NOT NULL, or defaulted to NULL, would leave
// every historic row scanning into a Go string through a nil that database/sql refuses — a read
// failure on the oldest half of somebody's history, from a migration that reported success.
func TestTheRunLinkColumnsArriveEmptyOnRowsWrittenBeforeThem(t *testing.T) {
	ctx := t.Context()
	db := openDB(t)

	const migration = "archive/0004_external_run_link.sql"
	if err := sqlitex.Migrate(ctx, db, schema.Meta, migrationsBefore(t, migration)); err != nil {
		t.Fatalf("migrate to the state before %s: %v", migration, err)
	}
	// An insert naming every column the old schema had, which is what a writer of that era emitted.
	seedExecutionWithEveryChild(t, db, "01BEFORE")

	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("apply %s: %v", migration, err)
	}

	var url, name, revision string
	if err := db.QueryRowContext(ctx,
		`SELECT external_run_url, external_run_name, git_revision FROM execution WHERE id = '01BEFORE'`).
		Scan(&url, &name, &revision); err != nil {
		t.Fatalf("read the pre-migration row: %v", err)
	}
	if url != "" || name != "" {
		t.Errorf("a row written before the columns existed claims an external run: url=%q name=%q", url, name)
	}
	if revision != "0123456789abcdef0123456789abcdef01234567" {
		t.Errorf("the row itself changed: git_revision = %q", revision)
	}

	// Restarting must not fail because the schema is already there. ALTER TABLE ADD COLUMN has no
	// IF NOT EXISTS form and re-running it is an error rather than a no-op, so the ledger check in
	// Migrate is the entire guard — and this is the migration that would prove it missing.
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("second run of the whole migration set: %v", err)
	}
}

// TestTheRunLinkColumnsAreNotNullWithAnEmptyDefault pins the DDL that makes the row assertion above
// true for rows nobody has written yet, including ones a second product writes into this shared
// component. A nullable column here would be indistinguishable from the empty one in every query
// the product runs, right up to the first scan into a Go string.
func TestTheRunLinkColumnsAreNotNullWithAnEmptyDefault(t *testing.T) {
	ctx := t.Context()
	db := openDB(t)
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	sig := columnSignature(t, db, "execution")
	for _, want := range []string{
		"external_run_url TEXT notnull=1 default='' pk=0",
		"external_run_name TEXT notnull=1 default='' pk=0",
	} {
		if !strings.Contains(sig, want) {
			t.Errorf("execution is missing %q; its columns are:\n%s", want, sig)
		}
	}
}
