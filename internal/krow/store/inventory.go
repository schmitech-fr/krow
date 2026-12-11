package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
	"krow/internal/ulid"
)

// The third library table, and the only one whose whole content is safe to read back.
//
// A Project is configuration and a Credential is a pointer to material krow never sees. An
// Inventory is neither: it is a list of machines and the public keys those machines present, both
// of which krow can read, show and check. That is the entire reason it exists as an object rather
// than as a block of text on a definition — see model.Inventory.
//
// The consequence for this file is a pleasant one. There is no "record the public facts at the
// boundary because you will never see the value again" apparatus here, which is what
// credential_host_pattern was; a caller that wants to know which host is not covered reads the two
// columns and compares them.

const inventoryColumns = `id, name, namespace, display_name, description, content, known_hosts,
	scanned_at, organisation_id, managed_by, created_at, source_project, source_path`

// sourceColumns are the two source columns of spec, and the Content to store: none for an inventory
// whose hosts are its repository's (model.InventorySpec.Source), so no stale list outlives the switch.
func sourceColumns(spec model.InventorySpec) (content, project, path string) {
	if spec.Source == nil {
		return spec.Content, "", ""
	}
	return "", spec.Source.Project, spec.Source.Path
}

// CreateInventory inserts an inventory.
func (s *Store) CreateInventory(ctx context.Context, inv model.Inventory) (model.Inventory, error) {
	if inv.Name == "" || inv.Namespace == "" {
		return model.Inventory{}, fmt.Errorf("create inventory: name and namespace are required")
	}
	inv.UID = ulid.New(s.now())
	inv.CreationTimestamp = s.now()
	now := s.now().UnixMilli()
	content, srcProject, srcPath := sourceColumns(inv.Spec)

	_, err := s.db.ExecContext(ctx,
		`INSERT INTO inventory (id, name, namespace, display_name, description, content,
		 known_hosts, scanned_at, organisation_id, managed_by, created_at, updated_at,
		 source_project, source_path)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		inv.UID, inv.Name, inv.Namespace, inv.Spec.DisplayName, inv.Spec.Description,
		content, inv.Spec.KnownHosts, millisOrNil(inv.ScannedAt), inv.Organisation,
		inv.ManagedBy, now, now, srcProject, srcPath)
	if err != nil {
		return model.Inventory{}, fmt.Errorf("insert inventory %s/%s: %w", inv.Namespace, inv.Name, err)
	}
	// Unrestricted: this reads back the row the caller has just written, so there is nothing to
	// authorise — the same reasoning as CreateProject.
	return s.GetInventory(ctx, inv.UID, model.AllOrganisations())
}

// UpdateInventory rewrites the host list and the host keys. Never the name, the namespace, the
// organisation or the managing resource.
//
// The same three exclusions as a repository and a credential, plus managed_by for the reason
// SetInventoryManagedBy gives: which CR owns a row is not a thing a save can decide, or a POST that
// merely omitted a field would hand a git-declared fleet to whoever submitted it. Here the name
// carries the same
// weight it does there: a definition records `inventory_ref` by name, so renaming would leave every
// job pointing at a row that no longer answers to it.
//
// Unlike a repository, this **does** reach jobs that are already scheduled. A definition references
// an inventory rather than copying it, which is the deliberate trade written out at
// model.DefinitionSpec.InventoryRef: one fleet list serves fifty definitions, and adding a host is
// one edit instead of fifty saves. The screen says so above the form, because an edit here is an
// edit to what is already in the cluster and a repository edit is not.
func (s *Store) UpdateInventory(ctx context.Context, inv model.Inventory) error {
	if inv.UID == "" {
		return fmt.Errorf("update inventory: id is required")
	}
	content, srcProject, srcPath := sourceColumns(inv.Spec)
	res, err := s.db.ExecContext(ctx,
		`UPDATE inventory SET display_name = ?, description = ?, content = ?, known_hosts = ?,
		 scanned_at = ?, updated_at = ?, source_project = ?, source_path = ? WHERE id = ?`,
		inv.Spec.DisplayName, inv.Spec.Description, content, inv.Spec.KnownHosts,
		millisOrNil(inv.ScannedAt), s.now().UnixMilli(), srcProject, srcPath, inv.UID)
	if err != nil {
		return fmt.Errorf("update inventory %s: %w", inv.UID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("count updated rows for inventory %s: %w", inv.UID, err)
	}
	if n == 0 {
		return fmt.Errorf("inventory %s: %w", inv.UID, port.ErrNotFound)
	}
	return nil
}

// SetInventoryManagedBy records which custom resource declares an inventory, or clears it.
//
// Its own statement rather than a column of UpdateInventory, and the reason is the one every other
// identity column here has: the UPDATE above is reachable from a form, and a form must not be able
// to say who owns the row it is editing. An empty field in a crafted POST would otherwise hand a
// git-declared fleet to whoever submitted it — the reconciler compares this marker to decide whether
// a CR may rewrite a row, so clearing it is not a cosmetic change but a change of owner.
//
// No product path calls it since --crd-authoring was removed: the reconciler writes the marker with
// the row it creates. It stays because it is the only way to move the marker without touching the
// spec, which is what a test needs to build a git-declared row.
func (s *Store) SetInventoryManagedBy(ctx context.Context, id, managedBy string) error {
	return s.setManagedBy(ctx, "inventory", id, managedBy)
}

// GetInventory reads one by id, within a scope.
func (s *Store) GetInventory(ctx context.Context, id string, scope model.Scope) (model.Inventory, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+inventoryColumns+` FROM inventory WHERE id = ?`, id)
	inv, err := scanInventory(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Inventory{}, fmt.Errorf("inventory %s: %w", id, port.ErrNotFound)
	}
	if err == nil && !scope.Admits(inv.Organisation) {
		// The same error a missing row produces, deliberately: "forbidden" would confirm that
		// something exists to the one person the scope is keeping out.
		return model.Inventory{}, fmt.Errorf("inventory %s: %w", id, port.ErrNotFound)
	}
	if err != nil {
		return model.Inventory{}, fmt.Errorf("get inventory %s: %w", id, err)
	}
	return inv, nil
}

// GetInventoryByName resolves the (namespace, name) key, which is what a definition stores and what
// the authoring form submits when somebody picks one from the list.
func (s *Store) GetInventoryByName(ctx context.Context, namespace, name string, scope model.Scope) (model.Inventory, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+inventoryColumns+` FROM inventory WHERE namespace = ? AND name = ?`, namespace, name)
	inv, err := scanInventory(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Inventory{}, fmt.Errorf("inventory %s/%s: %w", namespace, name, port.ErrNotFound)
	}
	if err == nil && !scope.Admits(inv.Organisation) {
		return model.Inventory{}, fmt.Errorf("inventory %s/%s: %w", namespace, name, port.ErrNotFound)
	}
	if err != nil {
		return model.Inventory{}, fmt.Errorf("get inventory %s/%s: %w", namespace, name, err)
	}
	return inv, nil
}

// ListInventories returns every inventory, ordered for display. No paging, same reasoning as
// projects: these are authored by humans and number in the tens.
func (s *Store) ListInventories(ctx context.Context, namespace string, scope model.Scope) ([]model.Inventory, error) {
	q := `SELECT ` + inventoryColumns + ` FROM inventory`
	var args []any
	var where []string
	if namespace != "" {
		where = append(where, `namespace = ?`)
		args = append(args, namespace)
	}
	clause, scopeArgs, ok := scopeClause(scope)
	if !ok {
		return nil, nil
	}
	if clause != "" {
		where = append(where, clause)
		args = append(args, scopeArgs...)
	}
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, ` AND `)
	}
	q += ` ORDER BY name`

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list inventories: %w", err)
	}
	defer rows.Close()

	var out []model.Inventory
	for rows.Next() {
		inv, err := scanInventory(rows)
		if err != nil {
			return nil, fmt.Errorf("scan inventory: %w", err)
		}
		out = append(out, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate inventories: %w", err)
	}
	return out, nil
}

// DeleteInventory removes the inventory only.
//
// Definitions referencing it are left alone, and that is a real difference from deleting a
// repository: a definition copies a repository's values and merely *names* an inventory, so a job
// whose inventory is gone is a job that will not run. It is not this function's business to refuse
// — the screen asks DefinitionsUsingInventory first and says which jobs would break, the same way
// the credential screen does, because the person deleting is the one who knows whether they mean it.
func (s *Store) DeleteInventory(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM inventory WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete inventory %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("count deleted rows for inventory %s: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("inventory %s: %w", id, port.ErrNotFound)
	}
	return nil
}

// DefinitionsUsingInventory names the jobs that would stop working if this inventory went away.
//
// One place to read, unlike a credential's three: an inventory is referenced from exactly one
// column. Worth stating, because "which jobs use this credential" read two of its three places for
// a month and the missing one was the machine identity — see docs/DESIGN.md. There is no second door
// here, and if one is ever added this query is what has to grow with it.
func (s *Store) DefinitionsUsingInventory(ctx context.Context, namespace, name string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name FROM definition WHERE namespace = ? AND inventory_ref = ? ORDER BY name`,
		namespace, name)
	if err != nil {
		return nil, fmt.Errorf("find definitions using inventory %s: %w", name, err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, fmt.Errorf("scan definition using inventory %s: %w", name, err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate definitions using inventory %s: %w", name, err)
	}
	return out, nil
}

func scanInventory(row rowScanner) (model.Inventory, error) {
	var inv model.Inventory
	var createdAt int64
	var scannedAt sql.NullInt64
	var srcProject, srcPath string
	if err := row.Scan(&inv.UID, &inv.Name, &inv.Namespace, &inv.Spec.DisplayName,
		&inv.Spec.Description, &inv.Spec.Content, &inv.Spec.KnownHosts, &scannedAt,
		&inv.Organisation, &inv.ManagedBy, &createdAt, &srcProject, &srcPath); err != nil {
		return model.Inventory{}, err
	}
	if srcProject != "" {
		inv.Spec.Source = &model.InventorySource{Project: srcProject, Path: srcPath}
	}
	inv.CreationTimestamp = timeFromMillis(createdAt)
	if scannedAt.Valid {
		t := timeFromMillis(scannedAt.Int64)
		inv.ScannedAt = &t
	}
	return inv, nil
}

// millisOrNil keeps "never scanned" distinct from "scanned at the epoch".
//
// A zero timestamp would render as 1970 on a screen whose entire job is to say how old the host
// keys are, which is the sort of number people stop believing and then stop reading.
func millisOrNil(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixMilli()
}

// InventoryPathsFromProject is every file a repository's inventories are read from: what its sync Job
// must read beside host_vars and group_vars.
func (s *Store) InventoryPathsFromProject(ctx context.Context, namespace, project string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT source_path FROM inventory WHERE namespace = ? AND source_project = ?
		 ORDER BY source_path`, namespace, project)
	if err != nil {
		return nil, fmt.Errorf("list the inventories read from repository %s: %w", project, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("scan an inventory path of repository %s: %w", project, err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// InventoriesFromProject names the inventories whose hosts come from project.
func (s *Store) InventoriesFromProject(ctx context.Context, namespace, project string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name FROM inventory WHERE namespace = ? AND source_project = ? ORDER BY name`,
		namespace, project)
	if err != nil {
		return nil, fmt.Errorf("list the inventories read from repository %s: %w", project, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, fmt.Errorf("scan an inventory of repository %s: %w", project, err)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
