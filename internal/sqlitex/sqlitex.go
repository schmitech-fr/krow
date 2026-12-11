// Package sqlitex holds the SQLite conventions shared by krow and KubeCron: how a
// DSN is built, how pragmas are applied, and how migrations are run.
//
// It exists because every one of those is a correctness property that is easy to get
// wrong once per call site. Pragmas in particular: all but journal_mode are
// per-connection, so setting them with an Exec after Open applies them to whichever
// pooled connection happened to serve that call and silently not to the others. They
// belong in the DSN, and this package is the only place that knows that.
package sqlitex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"strconv"
	"strings"

	_ "modernc.org/sqlite" // pure Go, no cgo: mandatory for a distroless image
)

// Role selects the pragma set. Metadata and log shards have different access
// patterns and want different page sizes.
type Role string

const (
	// RoleMeta is meta.db: many small rows, read constantly by the UI.
	RoleMeta Role = "meta"
	// RoleShard is a per-day log file: few rows, each holding a large blob.
	RoleShard Role = "shard"
)

// DSN builds the connection string for path.
//
// synchronous=NORMAL under WAL means a crash can lose the last few commits. For a
// record of the past that is the right trade: the alternative costs an order of
// magnitude on write latency to protect data that the cluster will re-emit anyway.
func DSN(path string, role Role) string {
	pragmas := []string{
		"journal_mode(WAL)",
		"busy_timeout(5000)",
		"foreign_keys(1)",
		"synchronous(NORMAL)",
	}
	if role == RoleShard {
		// Blobs are large; 8 KiB pages roughly halve the overflow-chain walk versus
		// the 4 KiB default. Must precede the first write to take effect, which is
		// why it is in the DSN of a file we are about to create.
		pragmas = append(pragmas, "page_size(8192)")
	}
	q := make(url.Values, len(pragmas))
	for _, p := range pragmas {
		q.Add("_pragma", p)
	}
	return "file:" + path + "?" + q.Encode()
}

// Open opens path with the pragmas for role and verifies the connection.
//
// The pool is capped at one writer's worth of connections: SQLite serialises writes
// anyway, and a larger pool converts contention that would be a fast mutex into
// SQLITE_BUSY retries.
func Open(ctx context.Context, path string, role Role) (*sql.DB, error) {
	db, err := sql.Open("sqlite", DSN(path, role))
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s (%s): %w", path, role, err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping sqlite %s (%s): %w", path, role, err)
	}
	return db, nil
}

// Migrate applies the named files from fsys, in the order given, inside one
// transaction per file, skipping the ones already recorded in schema_migration.
//
// Restarting must never fail because the schema is already there — a product that
// refuses to start for that reason pages someone at 3am for nothing. Version 1 got
// that property from every statement being individually idempotent (CREATE TABLE IF
// NOT EXISTS, INSERT OR IGNORE), which worked exactly as long as no migration needed
// a statement SQLite cannot make idempotent. ALTER TABLE ADD COLUMN is the first one:
// there is no IF NOT EXISTS form, and re-running it is an error rather than a no-op.
//
// So the skip is done here, once, from the ledger the migrations already write into,
// rather than by asking every future migration author to find an idempotent spelling
// of their change. Files still carry their INSERT OR IGNORE into schema_migration: it
// is what this function reads on the next start, and belt-and-braces if a migration is
// ever applied by hand.
//
// The first migration of a component is a special case worth naming: schema_migration
// itself does not exist yet, so nothing can be looked up. appliedVersions treats a
// missing table as an empty ledger, which makes a fresh database apply everything.
// RenameComponent rewrites a migration component's ledger rows under a new name.
//
// It exists for exactly one kind of event: the product itself being renamed. The component is
// derived from the migration file paths, so renaming the schema directory silently renames the
// component — and an existing database, whose ledger still says the old name, would then re-apply
// every migration from 0001, starting with a CREATE TABLE that the table's own existence refuses.
// The caller (the composition root, which is where naming decisions live) runs this before
// Migrate; on a fresh database there is no ledger yet and there is nothing to do.
func RenameComponent(ctx context.Context, db *sql.DB, from, to string) error {
	_, err := db.ExecContext(ctx,
		`UPDATE schema_migration SET component = ? WHERE component = ?`, to, from)
	if err != nil && strings.Contains(err.Error(), "no such table") {
		// A fresh database: Migrate will create the ledger and record the new name directly.
		return nil
	}
	if err != nil {
		return fmt.Errorf("rename migration component %s to %s: %w", from, to, err)
	}
	return nil
}

func Migrate(ctx context.Context, db *sql.DB, fsys fs.FS, files []string) error {
	if len(files) == 0 {
		return errors.New("migrate: no migration files given")
	}
	applied, err := appliedVersions(ctx, db)
	if err != nil {
		return err
	}
	for _, name := range files {
		component, version, err := migrationID(name)
		if err != nil {
			return err
		}
		if applied[component] >= version {
			continue
		}
		body, err := fs.ReadFile(fsys, name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		apply := applyInTransaction
		if strings.Contains(string(body), RebuildMarker) {
			apply = applyRebuild
		}
		if err := apply(ctx, db, name, string(body)); err != nil {
			return err
		}
		applied[component] = version
	}
	return nil
}

// RebuildMarker opts a migration into the table-rebuild procedure below.
//
// A migration carrying this line is run with foreign keys disabled, on a dedicated connection,
// and is checked for dangling references afterwards. Nothing else needs it, and using it where
// it is not needed only widens the window in which a bug could break referential integrity.
const RebuildMarker = "-- krow:rebuild-table"

// applyInTransaction is the ordinary path: one transaction per migration.
func applyInTransaction(ctx context.Context, db *sql.DB, name, body string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration %s: %w", name, err)
	}
	if _, err := tx.ExecContext(ctx, body); err != nil {
		tx.Rollback()
		return fmt.Errorf("apply migration %s: %w", name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration %s: %w", name, err)
	}
	return nil
}

// applyRebuild runs a migration that recreates a table, with foreign keys disabled.
//
// SQLite cannot alter a CHECK constraint, so widening one — a new dependency manager, a new
// parameter type, a new egress mode — means creating a new table, copying the rows, dropping the
// old one and renaming. And that is where it becomes dangerous: with foreign keys enabled,
// DROP TABLE performs an implicit DELETE, which fires ON DELETE CASCADE. Every parameter, env
// var, secret reference, dependency, argv token and egress rule of every definition would be
// deleted, silently, by a migration whose stated purpose was to accept one more string.
//
// That is not hypothetical; it is what a probe against this schema does. So this exists, and it
// does the four things such a migration needs:
//
//  1. A dedicated connection. `PRAGMA foreign_keys` is per-connection, and database/sql pools
//     connections — so setting it through the pool would apply to whichever connection happened
//     to serve that call, and the rebuild would run with foreign keys still on.
//  2. Foreign keys off around the rebuild, restored afterwards on every path. A connection
//     returned to the pool with them off would silently stop enforcing cascades for the rest of
//     the process's life, which is a far worse bug than the one being fixed.
//  3. `PRAGMA foreign_key_check` after committing, because with enforcement off the rebuild is
//     free to leave children pointing at nothing. Verifying is the only thing that turns "we
//     were careful" into "it is correct".
//  4. The pragmas outside the transaction, since `PRAGMA foreign_keys` is a no-op inside one.
func applyRebuild(ctx context.Context, db *sql.DB, name, body string) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("dedicated connection for migration %s: %w", name, err)
	}
	// LIFO: foreign keys are restored before the connection goes back to the pool.
	defer conn.Close()
	defer func() {
		if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = ON`); err != nil {
			// Nothing left to do but be loud: this connection is about to rejoin the pool with
			// enforcement off, and the next writer would not notice.
			panic("sqlitex: could not restore PRAGMA foreign_keys after migration " + name +
				": " + err.Error())
		}
	}()

	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return fmt.Errorf("disable foreign keys for migration %s: %w", name, err)
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin rebuild migration %s: %w", name, err)
	}
	if _, err := tx.ExecContext(ctx, body); err != nil {
		tx.Rollback()
		return fmt.Errorf("apply rebuild migration %s: %w", name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit rebuild migration %s: %w", name, err)
	}

	// Enforcement was off for the whole rebuild, so nothing stopped it leaving a child row
	// pointing at a definition that no longer exists.
	dangling, err := foreignKeyViolations(ctx, conn)
	if err != nil {
		return fmt.Errorf("verify migration %s: %w", name, err)
	}
	if len(dangling) > 0 {
		return fmt.Errorf("migration %s left %d dangling foreign key reference(s), first in table %q: "+
			"the rebuild lost rows it should have carried over",
			name, len(dangling), dangling[0])
	}
	return nil
}

// foreignKeyViolations returns the tables holding rows that reference something absent.
func foreignKeyViolations(ctx context.Context, conn *sql.Conn) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return nil, fmt.Errorf("foreign_key_check: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		// The pragma returns (table, rowid, parent, fkid). Only the table is needed to report
		// which relationship the rebuild broke.
		var table, parent string
		var rowid sql.NullInt64
		var fkid int
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			return nil, fmt.Errorf("scan foreign_key_check row: %w", err)
		}
		out = append(out, table)
	}
	return out, rows.Err()
}

// migrationID derives (component, version) from a migration path such as
// "krow/0002_provenance.sql" or "archive/shard_0001_init.sql".
//
// Derived from the path rather than declared in a table alongside it, because the two
// would then have to agree: a mismatch between a file's declared component and the
// directory it lives in is a class of bug that cannot exist if there is only one
// source for the answer. The apply order still comes from the caller's list — see
// schema.MetaMigrations — since order across components is a decision, not a sort.
func migrationID(name string) (string, int, error) {
	component, base, ok := strings.Cut(name, "/")
	if !ok {
		return "", 0, fmt.Errorf("migration %s: expected a <component>/<version>_<name>.sql path", name)
	}
	base = strings.TrimPrefix(base, "shard_")
	digits, _, ok := strings.Cut(base, "_")
	if !ok {
		return "", 0, fmt.Errorf("migration %s: expected a <version>_<name>.sql file name", name)
	}
	version, err := strconv.Atoi(digits)
	if err != nil || version < 1 {
		return "", 0, fmt.Errorf("migration %s: %q is not a version number", name, digits)
	}
	return component, version, nil
}

// appliedVersions reads the ledger, treating a missing table as an empty one.
//
// The missing case is not an error: on a fresh database the first migration is the one
// that creates schema_migration, so "the table is not there" and "nothing is applied"
// are the same fact.
func appliedVersions(ctx context.Context, db *sql.DB) (map[string]int, error) {
	var exists int
	err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migration'`).
		Scan(&exists)
	if err != nil {
		return nil, fmt.Errorf("look for schema_migration: %w", err)
	}
	if exists == 0 {
		return map[string]int{}, nil
	}
	return AppliedComponents(ctx, db)
}

// AppliedComponents reports the highest applied version per migration component.
// Used by the readiness probe so "the schema is present" is something the product
// asserts from the database rather than from the fact that Migrate did not error.
func AppliedComponents(ctx context.Context, db *sql.DB) (map[string]int, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT component, max(version) FROM schema_migration GROUP BY component`)
	if err != nil {
		return nil, fmt.Errorf("read schema_migration: %w", err)
	}
	defer rows.Close()

	out := make(map[string]int)
	for rows.Next() {
		var component string
		var version int
		if err := rows.Scan(&component, &version); err != nil {
			return nil, fmt.Errorf("scan schema_migration row: %w", err)
		}
		out[component] = version
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate schema_migration: %w", err)
	}
	return out, nil
}

// ShardPath returns the file name for a UTC day, "2006-01-02".
//
// UTC and not local time: a timezone change or a DST boundary must not be able to
// make two shards claim the same hour.
func ShardPath(dir, day string) string {
	return strings.TrimRight(dir, `/\`) + "/krow-logs-" + day + ".db"
}
