package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
	"krow/internal/ulid"
)

// The library store: Projects and Credentials.
//
// Both are ordinary CRUD, and the only thing worth reading carefully is what the
// credential half does NOT do. There is no column for a secret value, no parameter
// that could carry one, and no method that returns one. The values go to the API
// server through internal/krow/secretwrite and are never seen again — this store
// keeps the metadata that lets a form offer the credential, and nothing else.

// CreateProject inserts a project.
func (s *Store) CreateProject(ctx context.Context, p model.Project) (model.Project, error) {
	if p.Name == "" || p.Namespace == "" {
		return model.Project{}, fmt.Errorf("create project: name and namespace are required")
	}
	p.UID = ulid.New(s.now())
	p.CreationTimestamp = s.now()
	now := s.now().UnixMilli()

	_, err := s.db.ExecContext(ctx,
		`INSERT INTO project (id, name, namespace, display_name, description, url,
		 default_ref_kind, default_revision, default_path, default_entrypoint, credential_ref,
		 known_hosts, host_keys_scanned_at, organisation_id, managed_by, created_at, updated_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.UID, p.Name, p.Namespace, p.Spec.DisplayName, p.Spec.Description, p.Spec.URL,
		string(p.Spec.DefaultRefKind), p.Spec.DefaultRevision, p.Spec.DefaultPath,
		p.Spec.DefaultEntrypoint, p.Spec.CredentialRef, p.Spec.KnownHosts,
		millisOrNil(p.HostKeysScannedAt), p.Organisation, p.ManagedBy, now, now)
	if err != nil {
		return model.Project{}, fmt.Errorf("insert project %s/%s: %w", p.Namespace, p.Name, err)
	}
	// Unrestricted: this reads back the row the caller has just written, so there is nothing to
	// authorise — the same reasoning as the definition store's getUnscoped.
	return s.GetProject(ctx, p.UID, model.AllOrganisations())
}

// UpdateProject rewrites where a repository points and what it says about itself. Never its name,
// its namespace, its organisation or the custom resource that declares it.
//
// Excluded by construction rather than by a check the caller could forget, and each for its own
// reason. The **name** is what a definition records as its provenance — `git_project_ref`, which
// DefinitionsUsingProject reads and the repository page lists — so renaming would silently empty
// that list and leave every job authored from this repository pointing at a row that no longer
// exists under that name; it is also the name of the mirrored ConfigMap. The **organisation** is who
// may see it, which is a transfer and not an edit. **managed_by** joined them in 0026 and is the
// one an omission would break rather than a submission: the reconciler compares that marker to
// decide whether a CR may rewrite this row, so a body that simply did not carry it would hand a
// git-declared repository to whoever posted the form. See SetProjectManagedBy. Same shape as
// UpdateCredential above, for the same reasons.
//
// What this does *not* do is reach any definition already authored from the repository. A definition
// copies the URL, the revision and the resolved credential into its own spec when it is saved —
// that is what makes an emitted manifest reproducible — so editing a repository changes what the
// *next* job authored from it starts with, and nothing that is already in the cluster. The screen
// says so, and the repository page lists the jobs that would have to be saved again.
func (s *Store) UpdateProject(ctx context.Context, p model.Project) error {
	if p.UID == "" {
		return fmt.Errorf("update project: id is required")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE project SET display_name = ?, description = ?, url = ?, default_ref_kind = ?,
		 default_revision = ?, default_path = ?, default_entrypoint = ?, credential_ref = ?,
		 known_hosts = ?, host_keys_scanned_at = ?, updated_at = ?
		 WHERE id = ?`,
		p.Spec.DisplayName, p.Spec.Description, p.Spec.URL, string(p.Spec.DefaultRefKind),
		p.Spec.DefaultRevision, p.Spec.DefaultPath, p.Spec.DefaultEntrypoint,
		p.Spec.CredentialRef, p.Spec.KnownHosts, millisOrNil(p.HostKeysScannedAt),
		s.now().UnixMilli(), p.UID)
	if err != nil {
		return fmt.Errorf("update project %s: %w", p.UID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("count updated rows for project %s: %w", p.UID, err)
	}
	if n == 0 {
		return fmt.Errorf("project %s: %w", p.UID, port.ErrNotFound)
	}
	return nil
}

// organisation_id is in both column lists now. It was declared by migration 0004 and written by
// nothing, so every credential and every repository was unowned for ever — the same defect the
// definition table had. Scoping the reads without this would filter on a column that is always
// empty, which looks like an access control and is not one.
// scopeClause returns the SQL that restricts rows to a Scope, and the arguments for it.
//
// One helper for both tables, because two hand-written IN clauses is two places for the empty-set case
// to be got wrong — and getting it wrong inverts the control: `IN ()` is a syntax error in SQLite, so
// the tempting shortcut is to emit no clause, which returns everything. `ok` false means "match
// nothing", which the callers turn into an empty result rather than an unfiltered query.
func scopeClause(scope model.Scope) (clause string, args []any, ok bool) {
	if scope.Unrestricted() {
		return "", nil, true
	}
	ids := scope.IDs()
	if len(ids) == 0 {
		return "", nil, false
	}
	for _, id := range ids {
		args = append(args, id)
	}
	return `organisation_id IN (?` + strings.Repeat(`,?`, len(ids)-1) + `)`, args, true
}

const projectColumns = `id, name, namespace, display_name, description, url,
	default_ref_kind, default_revision, default_path, default_entrypoint, credential_ref,
	known_hosts, host_keys_scanned_at, organisation_id, managed_by, created_at`

func (s *Store) GetProject(ctx context.Context, id string, scope model.Scope) (model.Project, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+projectColumns+` FROM project WHERE id = ?`, id)
	p, err := scanProject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Project{}, fmt.Errorf("project %s: %w", id, port.ErrNotFound)
	}
	if err == nil && !scope.Admits(p.Organisation) {
		// The same error a missing row produces, deliberately: "forbidden" would confirm that
		// something exists to the one person the scope is keeping out.
		return model.Project{}, fmt.Errorf("project %s: %w", id, port.ErrNotFound)
	}
	if err != nil {
		return model.Project{}, fmt.Errorf("get project %s: %w", id, err)
	}
	return p, nil
}

// ListProjects returns every project, ordered for display.
//
// No paging, same reasoning as definitions: these are authored by humans and number
// in the tens. When that stops being true the fix is a filter on the screen.
func (s *Store) ListProjects(ctx context.Context, namespace string, scope model.Scope) ([]model.Project, error) {
	q := `SELECT ` + projectColumns + ` FROM project`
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
		return nil, fmt.Errorf("list projects: %w", err)
	}
	defer rows.Close()

	var out []model.Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, fmt.Errorf("scan project: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate projects: %w", err)
	}
	return out, nil
}

// DeleteProject removes the project only.
//
// Definitions that were created from it are untouched: choosing a project copies its
// values into the spec, so a definition does not depend on the project continuing to
// exist. That is the same property that makes editing a project safe.
func (s *Store) DeleteProject(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM project WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete project %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("count deleted rows for project %s: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("project %s: %w", id, port.ErrNotFound)
	}
	return nil
}

// GetProjectByName resolves the (namespace, name) key, which is what the job form
// submits when someone picks a repository from the list.
func (s *Store) GetProjectByName(ctx context.Context, namespace, name string, scope model.Scope) (model.Project, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+projectColumns+` FROM project WHERE namespace = ? AND name = ?`, namespace, name)
	p, err := scanProject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Project{}, fmt.Errorf("project %s/%s: %w", namespace, name, port.ErrNotFound)
	}
	if err == nil && !scope.Admits(p.Organisation) {
		return model.Project{}, fmt.Errorf("project %s/%s: %w", namespace, name, port.ErrNotFound)
	}
	if err != nil {
		return model.Project{}, fmt.Errorf("get project %s/%s: %w", namespace, name, err)
	}
	return p, nil
}

// SetProjectManagedBy records which custom resource declares a repository, or clears it.
//
// Kept out of UpdateProject deliberately, and this is the exclusion that differs in kind from the
// other three. A name, a namespace and an organisation are absent from that UPDATE so a *submission*
// cannot move them; this one is absent so an *omission* cannot. The marker is what the reconciler
// compares to decide whether a CR may rewrite the row, so a form body that simply did not carry it
// would silently transfer a git-declared repository to whoever posted the form — and every screen
// would go on describing it as declared in git.
//
// No product path calls it since --crd-authoring was removed: the reconciler writes the marker with
// the row it creates. It stays because it is the only way to move the marker without touching the
// spec, which is what a test needs to build a git-declared row.
func (s *Store) SetProjectManagedBy(ctx context.Context, id, managedBy string) error {
	return s.setManagedBy(ctx, "project", id, managedBy)
}

// setManagedBy is the one statement behind the two methods above.
//
// The table name is interpolated, which is worth one sentence rather than a shrug: it is never a
// value from a request. Both callers pass a constant literal, this function is unexported, and the
// package holds no other caller — so there is no path from a body to this string. The alternative,
// two identical five-line methods, is how the definition table's version and the library's would
// drift on the first change to either.
func (s *Store) setManagedBy(ctx context.Context, table, id, managedBy string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE `+table+` SET managed_by = ?, updated_at = ? WHERE id = ?`,
		managedBy, s.now().UnixMilli(), id)
	if err != nil {
		return fmt.Errorf("set the managing resource of %s %s: %w", table, id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set the managing resource of %s %s: %w", table, id, err)
	}
	if n == 0 {
		return fmt.Errorf("%s %s: %w", table, id, port.ErrNotFound)
	}
	return nil
}

func scanProject(row rowScanner) (model.Project, error) {
	var p model.Project
	var createdAt int64
	var scannedAt sql.NullInt64
	var refKind string
	if err := row.Scan(&p.UID, &p.Name, &p.Namespace, &p.Spec.DisplayName,
		&p.Spec.Description, &p.Spec.URL, &refKind, &p.Spec.DefaultRevision, &p.Spec.DefaultPath,
		&p.Spec.DefaultEntrypoint, &p.Spec.CredentialRef, &p.Spec.KnownHosts, &scannedAt,
		&p.Organisation, &p.ManagedBy, &createdAt); err != nil {
		return model.Project{}, err
	}
	p.Spec.DefaultRefKind = model.GitRefKind(refKind)
	p.CreationTimestamp = timeFromMillis(createdAt)
	if scannedAt.Valid {
		t := timeFromMillis(scannedAt.Int64)
		p.HostKeysScannedAt = &t
	}
	return p, nil
}

// ---------------------------------------------------------------------------

// CreateCredential records the metadata of a credential.
//
// It takes a model.Credential, which has no field capable of holding a value. The
// values, if any, went to the API server before this was called — see
// ui.createCredential for the ordering and why it is that way round.
func (s *Store) CreateCredential(ctx context.Context, c model.Credential) (model.Credential, error) {
	if c.Name == "" || c.Namespace == "" {
		return model.Credential{}, fmt.Errorf("create credential: name and namespace are required")
	}
	c.UID = ulid.New(s.now())
	c.CreationTimestamp = s.now()
	now := s.now().UnixMilli()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Credential{}, fmt.Errorf("begin create credential %s: %w", c.Name, err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO credential (id, name, namespace, display_name, description, type,
		 secret_name, managed, organisation_id, created_at, updated_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		c.UID, c.Name, c.Namespace, c.Spec.DisplayName, c.Spec.Description,
		string(c.Spec.Type), c.Spec.SecretName, boolInt(c.Spec.Managed), c.Organisation,
		now, now); err != nil {
		return model.Credential{}, fmt.Errorf("insert credential %s/%s: %w", c.Namespace, c.Name, err)
	}
	// Key NAMES only. There is no column here that could hold a value.
	for i, key := range c.Spec.Keys {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO credential_key (credential_id, ordinal, key_name) VALUES (?,?,?)`,
			c.UID, i, key); err != nil {
			return model.Credential{}, fmt.Errorf("insert credential key %q of %s: %w", key, c.Name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return model.Credential{}, fmt.Errorf("commit create credential %s: %w", c.Name, err)
	}
	return s.GetCredential(ctx, c.UID, model.AllOrganisations())
}

// UpdateCredential rewrites what a credential *says*, and its key names. Never its name, its
// type, its Secret name or its organisation.
//
// Those four are excluded by construction rather than by a check the caller could forget. The
// name is what CredentialSecretName derives the Secret's name from, so renaming would point the
// row at an object that does not exist while every definition referencing it kept the old name.
// The type decides the key set and what the credential may be bound to — a git-token silently
// becoming a git-ssh is a clone that fails at 3am with a valid-looking library. And the
// organisation is who may see it, which is a transfer and not an edit.
//
// The key names are rewritten because a rotation may legitimately change them: a machine
// credential gaining a passphrase or a become-password has a different key set and the same
// identity.
func (s *Store) UpdateCredential(ctx context.Context, c model.Credential) error {
	if c.UID == "" {
		return fmt.Errorf("update credential: id is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin update credential %s: %w", c.UID, err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx,
		`UPDATE credential SET display_name = ?, description = ?, updated_at = ? WHERE id = ?`,
		c.Spec.DisplayName, c.Spec.Description, s.now().UnixMilli(), c.UID)
	if err != nil {
		return fmt.Errorf("update credential %s: %w", c.UID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("count updated rows for credential %s: %w", c.UID, err)
	}
	if n == 0 {
		return fmt.Errorf("credential %s: %w", c.UID, port.ErrNotFound)
	}

	// Replaced wholesale rather than merged: a key that is no longer in the Secret must not
	// survive in the list, or the library would advertise a key a job then fails to mount.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM credential_key WHERE credential_id = ?`, c.UID); err != nil {
		return fmt.Errorf("clear credential keys of %s: %w", c.UID, err)
	}
	for i, key := range c.Spec.Keys {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO credential_key (credential_id, ordinal, key_name) VALUES (?,?,?)`,
			c.UID, i, key); err != nil {
			return fmt.Errorf("insert credential key %q of %s: %w", key, c.UID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit update credential %s: %w", c.UID, err)
	}
	return nil
}

const credentialColumns = `id, name, namespace, display_name, description, type,
	secret_name, managed, organisation_id, created_at`

func (s *Store) GetCredential(ctx context.Context, id string, scope model.Scope) (model.Credential, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+credentialColumns+` FROM credential WHERE id = ?`, id)
	c, err := scanCredential(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Credential{}, fmt.Errorf("credential %s: %w", id, port.ErrNotFound)
	}
	if err == nil && !scope.Admits(c.Organisation) {
		return model.Credential{}, fmt.Errorf("credential %s: %w", id, port.ErrNotFound)
	}
	if err != nil {
		return model.Credential{}, fmt.Errorf("get credential %s: %w", id, err)
	}
	if err := s.loadCredentialKeys(ctx, &c); err != nil {
		return model.Credential{}, err
	}
	return c, nil
}

// GetCredentialByName resolves the (namespace, name) key, which is what a project's
// CredentialRef and a definition's form submission carry.
func (s *Store) GetCredentialByName(ctx context.Context, namespace, name string, scope model.Scope) (model.Credential, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+credentialColumns+` FROM credential WHERE namespace = ? AND name = ?`,
		namespace, name)
	c, err := scanCredential(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Credential{}, fmt.Errorf("credential %s/%s: %w", namespace, name, port.ErrNotFound)
	}
	if err == nil && !scope.Admits(c.Organisation) {
		return model.Credential{}, fmt.Errorf("credential %s/%s: %w", namespace, name, port.ErrNotFound)
	}
	if err != nil {
		return model.Credential{}, fmt.Errorf("get credential %s/%s: %w", namespace, name, err)
	}
	if err := s.loadCredentialKeys(ctx, &c); err != nil {
		return model.Credential{}, err
	}
	return c, nil
}

func (s *Store) ListCredentials(ctx context.Context, namespace string, scope model.Scope) ([]model.Credential, error) {
	q := `SELECT ` + credentialColumns + ` FROM credential`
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
		return nil, fmt.Errorf("list credentials: %w", err)
	}
	defer rows.Close()

	var out []model.Credential
	for rows.Next() {
		c, err := scanCredential(rows)
		if err != nil {
			return nil, fmt.Errorf("scan credential: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate credentials: %w", err)
	}
	for i := range out {
		if err := s.loadCredentialKeys(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// DeleteCredential removes the record. It does NOT delete the Kubernetes Secret.
//
// krow has no `delete` verb on secrets, deliberately — see deploy/helm/krow/rbac.yaml.
// So this is the honest shape: forgetting the credential is krow's business, and
// removing the material is the operator's. The UI says so, and says the Secret's name
// so the operator can act on it.
func (s *Store) DeleteCredential(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM credential WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete credential %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("count deleted rows for credential %s: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("credential %s: %w", id, port.ErrNotFound)
	}
	return nil
}

// DefinitionsUsingCredential names the definitions that reference this credential,
// through either a secret reference or a git source.
//
// It exists so "Forget" can say what it would orphan before it does it. Deleting a
// credential is safe for anything already emitted — a definition copied the Secret name
// into its own spec, and the CronJob in the cluster does not consult the library — but
// it is not safe for the *next* edit of those definitions, which would find their
// credential gone. Naming them is the difference between a warning and a surprise.
//
// Two queries rather than a UNION, because the two references are different columns in
// different tables and a UNION would need matching shapes for no gain at this size.
// DefinitionsUsingProject names the definitions authored from a library repository.
//
// One column and one query, unlike the credential version: a definition references a repository in
// exactly one place. The `git_project_ref` index has existed since migration 0002 — provenance was
// recorded from the start with this reading in mind.
//
// It answers a question the library could not: which jobs clone this. That matters more than it
// sounds, because `ProjectRef` is *provenance and not indirection* — picking a repository copies its
// URL into the definition at save time, so changing the repository does not change what an existing
// job clones. Listing the definitions is therefore not a warning about breakage, it is the list of
// what has to be re-saved for a change here to reach a cluster.
func (s *Store) DefinitionsUsingProject(ctx context.Context, namespace, name string) ([]string, error) {
	if name == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT name FROM definition
		 WHERE namespace = ? AND git_project_ref = ?
		 ORDER BY name`, namespace, name)
	if err != nil {
		return nil, fmt.Errorf("find definitions using repository %s: %w", name, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var def string
		if err := rows.Scan(&def); err != nil {
			return nil, fmt.Errorf("scan definition using repository %s: %w", name, err)
		}
		out = append(out, def)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate definitions using repository %s: %w", name, err)
	}
	return out, nil
}

func (s *Store) DefinitionsUsingCredential(ctx context.Context, namespace, name string) ([]string, error) {
	if name == "" {
		return nil, nil
	}
	seen := map[string]bool{}
	var out []string
	collect := func(rows *sql.Rows) error {
		var def string
		if err := rows.Scan(&def); err != nil {
			return err
		}
		if !seen[def] {
			seen[def] = true
			out = append(out, def)
		}
		return nil
	}

	// Three places reference a credential, and this used to read two of them.
	//
	// definition_credential — the runtime credential bindings, added by migration 0011 — was missing,
	// so a job bound to a machine credential through a contribution did not count as using it. That is
	// exactly the Ansible case: the credential an entire playbook authenticates with was the one this
	// function could not see. The old caller used the answer to *refuse* a delete, so the effect was
	// that forgetting the machine credential of a working job was permitted silently, while forgetting
	// a credential merely mounted as a file was refused. Precisely the wrong way round.
	//
	// UNION rather than a third query and a third loop: the three sources ask one question and the
	// DISTINCT belongs to the whole answer, not to each part.
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT name FROM (
		   SELECT d.name AS name FROM definition d
		   JOIN definition_secret_ref r ON r.definition_id = d.id
		   WHERE d.namespace = ? AND r.credential_ref = ?
		   UNION
		   SELECT d.name AS name FROM definition d
		   JOIN definition_credential c ON c.definition_id = d.id
		   WHERE d.namespace = ? AND c.credential_ref = ?
		 ) ORDER BY name`, namespace, name, namespace, name)
	if err != nil {
		return nil, fmt.Errorf("find definitions using credential %s: %w", name, err)
	}
	for rows.Next() {
		if err := collect(rows); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan definition using credential %s: %w", name, err)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate definitions using credential %s: %w", name, err)
	}

	// The git half, from the definition's own column. It records the credential name as
	// well as the Secret name the credential resolved to, which is why this is a point
	// lookup rather than a join through secret_name — two credentials may legitimately
	// point at the same Secret, and answering "who uses this credential" by matching
	// Secret names would name definitions that use the other one.
	rows, err = s.db.QueryContext(ctx,
		`SELECT name FROM definition
		 WHERE namespace = ? AND git_credential_ref = ? ORDER BY name`, namespace, name)
	if err != nil {
		return nil, fmt.Errorf("find definitions cloning with credential %s: %w", name, err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := collect(rows); err != nil {
			return nil, fmt.Errorf("scan definition cloning with credential %s: %w", name, err)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate definitions cloning with credential %s: %w", name, err)
	}
	slices.Sort(out)
	return out, nil
}

func (s *Store) loadCredentialKeys(ctx context.Context, c *model.Credential) error {
	if _, err := s.queryRows(ctx,
		`SELECT key_name FROM credential_key WHERE credential_id = ? ORDER BY ordinal`, c.UID,
		func(rows *sql.Rows) error {
			var key string
			if err := rows.Scan(&key); err != nil {
				return err
			}
			c.Spec.Keys = append(c.Spec.Keys, key)
			return nil
		}); err != nil {
		return fmt.Errorf("load keys of credential %s: %w", c.UID, err)
	}
	// The host patterns used to be loaded here, beside the key names, because they answered the
	// same kind of question: what krow knows about material it cannot read. Host keys are not that
	// material any more — they are an inventory's, in a ConfigMap — so the question is answered by
	// reading the file rather than by a record kept alongside it. See model.InventorySpec.Coverage.
	return nil
}

func scanCredential(row rowScanner) (model.Credential, error) {
	var c model.Credential
	var kind string
	var managed int
	var createdAt int64
	if err := row.Scan(&c.UID, &c.Name, &c.Namespace, &c.Spec.DisplayName,
		&c.Spec.Description, &kind, &c.Spec.SecretName, &managed, &c.Organisation, &createdAt); err != nil {
		return model.Credential{}, err
	}
	c.Spec.Type = model.CredentialType(kind)
	c.Spec.Managed = managed == 1
	c.CreationTimestamp = timeFromMillis(createdAt)
	return c, nil
}
