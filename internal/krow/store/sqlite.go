// Package store is the SQLite implementation of the krow definition store.
//
// It is a projection of internal/krow/model onto the tables in schema/krow: scalars
// are columns, repeated fields are child tables keyed by name. Nothing here derives
// or caches state — DefinitionStatus is computed at read time by the caller from the
// informer caches and the archive, and is never written down.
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

// Store implements the whole krow-side persistence boundary.
//
// Asserted rather than commented: the interfaces in port are what the UI depends on,
// and a method renamed here should break the build at this line rather than at a call
// site three packages away.
var _ port.Store = (*Store)(nil)

// Store implements port.DefinitionReader, port.DefinitionWriter and the library halves.
type Store struct {
	db *sql.DB
	// now is injectable so tests do not depend on the wall clock. Definitions carry
	// timestamps in metadata, never in spec, so this never affects the spec hash.
	now func() time.Time
}

// New returns a Store over an already-migrated meta.db.
func New(db *sql.DB) *Store {
	return &Store{db: db, now: func() time.Time { return time.Now().UTC() }}
}

const definitionColumns = `id, name, namespace, display_name, description, generation,
	spec_hash, suspend, code_kind, snippet_filename, snippet_content, git_url,
	git_revision, git_path, git_entrypoint, git_credentials_secret, git_known_hosts, git_depth,
	git_project_ref, git_credential_ref, git_ref_kind,
	runtime_kind, runtime_ref, custom_image, schedule_cron, schedule_timezone,
	concurrency_policy, starting_deadline_s, successful_history_limit,
	failed_history_limit, backoff_limit, active_deadline_s, ttl_after_finished_s,
	service_account, cpu_request, cpu_limit, memory_request, memory_limit,
	deps_manager, deps_cache_claim, egress_mode, notify_when, notify_target,
	organisation_id, inventory_ref, managed_by, trigger_follow_ref,
	created_at, updated_at, tags, git_pinned`

// Create inserts a definition and returns it with ID, generation and timestamps set.
//
// The caller never supplies ID, Generation or SpecHash: all three are derived here,
// which is what keeps two definitions with the same spec from disagreeing about
// their hash and thereby producing spurious drift.
func (s *Store) Create(ctx context.Context, d model.Definition) (model.Definition, error) {
	if d.Name == "" || d.Namespace == "" {
		return model.Definition{}, fmt.Errorf("create definition: name and namespace are required")
	}
	d.UID = ulid.New(s.now())
	d.Generation = 1
	d.CreationTimestamp = s.now()
	// Normalise before hashing. The read path materialises several fields from
	// their column defaults whether or not the caller set them, so hashing the raw
	// spec would produce a hash the stored definition no longer matches — and
	// SpecHash is what drift detection compares against.
	d.Spec.Defaults()
	hash, err := model.SpecHash(d.Spec)
	if err != nil {
		return model.Definition{}, fmt.Errorf("hash spec of definition %s/%s: %w", d.Namespace, d.Name, err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Definition{}, fmt.Errorf("begin create definition %s/%s: %w", d.Namespace, d.Name, err)
	}
	defer tx.Rollback()

	if err := insertDefinition(ctx, tx, d, hash, s.now()); err != nil {
		return model.Definition{}, err
	}
	if err := insertChildren(ctx, tx, d); err != nil {
		return model.Definition{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Definition{}, fmt.Errorf("commit create definition %s/%s: %w", d.Namespace, d.Name, err)
	}
	return s.getUnscoped(ctx, d.UID)
}

// Update replaces the spec, guarded by expectedGeneration.
func (s *Store) Update(ctx context.Context, id string, spec model.DefinitionSpec, expectedGeneration int64) (model.Definition, error) {
	current, err := s.getUnscoped(ctx, id)
	if err != nil {
		return model.Definition{}, err
	}
	if current.Generation != expectedGeneration {
		return model.Definition{}, fmt.Errorf(
			"definition %s is at generation %d, caller expected %d: %w",
			id, current.Generation, expectedGeneration, port.ErrConflict)
	}
	spec.Defaults() // same normalisation as Create; see the comment there
	hash, err := model.SpecHash(spec)
	if err != nil {
		return model.Definition{}, fmt.Errorf("hash spec of definition %s: %w", id, err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Definition{}, fmt.Errorf("begin update definition %s: %w", id, err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM definition WHERE id = ?`, id); err != nil {
		return model.Definition{}, fmt.Errorf("replace definition %s: %w", id, err)
	}
	next := current
	next.Spec = spec
	next.Generation = current.Generation + 1
	if err := insertDefinition(ctx, tx, next, hash, s.now()); err != nil {
		return model.Definition{}, err
	}
	if err := insertChildren(ctx, tx, next); err != nil {
		return model.Definition{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Definition{}, fmt.Errorf("commit update definition %s: %w", id, err)
	}
	return s.getUnscoped(ctx, id)
}

// Delete removes the definition row and, by cascade, its children.
//
// It does not touch the cluster: the caller removes the CronJob first (port.Applier.Remove), so a
// store that cannot reach Kubernetes stays one.
func (s *Store) Delete(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM definition WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete definition %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("count deleted rows for definition %s: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("definition %s: %w", id, port.ErrNotFound)
	}
	return nil
}

// Scoped reads.
//
// Every read that can return somebody else's rows takes a model.Scope, and it is a *parameter* rather
// than something derived inside — which is the same technique ui.Guard uses for routes and for the
// same reason. `if !p.CanIn(...)` at the top of every query has one failure mode no amount of care
// removes: the query added later without it. Nothing fails, nothing greps, and the rows are simply
// visible. A parameter cannot be omitted; it does not compile.
//
// **The zero Scope admits nothing**, so a call site updated carelessly returns an empty screen — a bug
// somebody reports on the first day — rather than every organisation's rows, which is a bug nobody
// sees until it matters.
//
// An object outside the scope reads as **not found and never as forbidden**. A 403 confirms that
// something exists, which hands an enumeration oracle to exactly the person the scope is keeping out;
// and for the caller the two are the same fact — there is nothing there for them.
//
// getUnscoped exists for Create and Update, which read back a row they have just written and have no
// principal to be scoped against.

// Get returns one definition with all its children, if the scope admits it.
func (s *Store) Get(ctx context.Context, id string, scope model.Scope) (model.Definition, error) {
	d, err := s.getUnscoped(ctx, id)
	if err != nil {
		return model.Definition{}, err
	}
	if !scope.Admits(d.Organisation) {
		// Deliberately the same error a missing row produces, down to the wording.
		return model.Definition{}, fmt.Errorf("definition %s: %w", id, port.ErrNotFound)
	}
	return d, nil
}

// getUnscoped is the read behind Get, without the organisation filter.
//
// Two callers only, both of which have just written the row they are reading back: Create and Update.
// Anything else must go through Get and pass a scope.
func (s *Store) getUnscoped(ctx context.Context, id string) (model.Definition, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+definitionColumns+` FROM definition WHERE id = ?`, id)
	d, err := scanDefinition(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Definition{}, fmt.Errorf("definition %s: %w", id, port.ErrNotFound)
	}
	if err != nil {
		return model.Definition{}, fmt.Errorf("get definition %s: %w", id, err)
	}
	if err := s.loadChildren(ctx, &d); err != nil {
		return model.Definition{}, err
	}
	return d, nil
}

// GetByName resolves the (namespace, name) unique key, if the scope admits the row.
func (s *Store) GetByName(ctx context.Context, namespace, name string, scope model.Scope) (model.Definition, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+definitionColumns+` FROM definition WHERE namespace = ? AND name = ?`, namespace, name)
	d, err := scanDefinition(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Definition{}, fmt.Errorf("definition %s/%s: %w", namespace, name, port.ErrNotFound)
	}
	if err != nil {
		return model.Definition{}, fmt.Errorf("get definition %s/%s: %w", namespace, name, err)
	}
	if !scope.Admits(d.Organisation) {
		return model.Definition{}, fmt.Errorf("definition %s/%s: %w", namespace, name, port.ErrNotFound)
	}
	if err := s.loadChildren(ctx, &d); err != nil {
		return model.Definition{}, err
	}
	return d, nil
}

// List returns every definition the scope admits, optionally filtered by namespace.
//
// No paging: definitions are authored by humans and number in the tens. When that
// stops being true the fix is a filter on the screen, not a cursor.
// List returns the scope's definitions with **main-row fields only** — no parameters, env,
// secret refs, argv, requirements or egress lists. See the comment at its return for why; use
// Get for a spec that will be emitted, edited or compared.
func (s *Store) List(ctx context.Context, namespace string, scope model.Scope) ([]model.Definition, error) {
	q := `SELECT ` + definitionColumns + ` FROM definition`
	var args []any
	var where []string
	if namespace != "" {
		where = append(where, `namespace = ?`)
		args = append(args, namespace)
	}
	// Filtered in SQL rather than after the scan. Not for speed — there are tens of rows — but so
	// that a row outside the scope is never in memory in this process, which is one fewer place for
	// it to leak from into a log line or an error message.
	if !scope.Unrestricted() {
		ids := scope.IDs()
		if len(ids) == 0 {
			// The zero Scope. `IN ()` is a syntax error in SQLite, and building no clause at all
			// would return everything — the exact inversion this must never make. Return nothing.
			return nil, nil
		}
		where = append(where, `organisation_id IN (?`+strings.Repeat(`,?`, len(ids)-1)+`)`)
		for _, id := range ids {
			args = append(args, id)
		}
	}
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, ` AND `)
	}
	q += ` ORDER BY namespace, name`

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list definitions: %w", err)
	}
	defer rows.Close()

	var out []model.Definition
	for rows.Next() {
		d, err := scanDefinition(rows)
		if err != nil {
			return nil, fmt.Errorf("scan definition row: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate definitions: %w", err)
	}
	// Shallow, deliberately: no child tables are loaded. Every caller of List is a listing —
	// the definitions page, the dashboard, the activity filter, the archive scope — and each
	// reads only main-row fields; loading children made the most-visited screen cost 1 + 8N
	// queries to fetch parameters and argv it never rendered (audit PERF-1). A caller that
	// needs the whole spec — anything that emits, edits or applies — uses Get, which loads
	// everything and says so.
	return out, nil
}

// SpecHashOf returns the stored hash, which is what drift detection compares the
// live object's annotation against.
func (s *Store) SpecHashOf(ctx context.Context, id string) (string, error) {
	var hash string
	err := s.db.QueryRowContext(ctx, `SELECT spec_hash FROM definition WHERE id = ?`, id).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("definition %s: %w", id, port.ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("read spec hash of definition %s: %w", id, err)
	}
	return hash, nil
}

// ---------------------------------------------------------------------------

func insertDefinition(ctx context.Context, tx *sql.Tx, d model.Definition, hash string, now time.Time) error {
	sp := d.Spec
	var snippetFilename, snippetContent, gitURL, gitRev, gitPath, gitEntry, gitSecret any
	// A string and not a nullable `any` like its neighbours, because the column is NOT NULL with a
	// '' default — '' being exactly what its absence means. Declared here so a definition with no
	// git source writes '' rather than NULL, which the constraint refuses.
	gitKnownHosts := ""
	gitDepth := int64(1)
	// Provenance: which library Project and Credential this git source was picked from.
	// Stored because both are part of the spec and therefore of the spec hash — see
	// schema/krow/0002_provenance.sql for what dropping them used to cost.
	gitProjectRef, gitCredentialRef, gitRefKind := "", "", ""
	gitPinned := false
	switch sp.Code.Kind {
	case model.CodeSourceSnippet:
		if sp.Code.Snippet == nil {
			return fmt.Errorf("definition %s/%s: code kind snippet with no snippet", d.Namespace, d.Name)
		}
		snippetFilename, snippetContent = sp.Code.Snippet.Filename, sp.Code.Snippet.Content
	case model.CodeSourceGit:
		if sp.Code.Git == nil {
			return fmt.Errorf("definition %s/%s: code kind git with no git source", d.Namespace, d.Name)
		}
		g := sp.Code.Git
		gitURL, gitRev = g.URL, g.Revision
		gitPath, gitEntry, gitSecret = nullString(g.Path), nullString(g.Entrypoint), nullString(g.CredentialsSecret)
		// The forge's host key travels with the URL it verifies, so it is stored beside it. A spec
		// field with no column is dropped on the way here and read back empty — which is what this
		// one was until migration 0019, and which nothing failed on because the round-trip test's
		// fixture did not set it.
		gitKnownHosts = g.KnownHosts
		gitProjectRef, gitCredentialRef, gitRefKind = g.ProjectRef, g.CredentialRef, string(g.RefKind)
		gitPinned = g.Pinned
		if g.Depth > 0 {
			gitDepth = int64(g.Depth)
		}
	}

	var cron, tz, startingDeadline any
	successHistory, failHistory := int64(3), int64(3)
	concurrency := string(model.ForbidConcurrent)
	if sp.Schedule != nil {
		cron = sp.Schedule.Cron
		tz = nullString(sp.Schedule.TimeZone)
		if sp.Schedule.ConcurrencyPolicy != "" {
			concurrency = string(sp.Schedule.ConcurrencyPolicy)
		}
		if sp.Schedule.StartingDeadlineSeconds != nil {
			startingDeadline = *sp.Schedule.StartingDeadlineSeconds
		}
		if sp.Schedule.SuccessfulJobsHistoryLimit != nil {
			successHistory = int64(*sp.Schedule.SuccessfulJobsHistoryLimit)
		}
		if sp.Schedule.FailedJobsHistoryLimit != nil {
			failHistory = int64(*sp.Schedule.FailedJobsHistoryLimit)
		}
	}

	backoff := int64(0)
	if sp.Execution.BackoffLimit != nil {
		backoff = int64(*sp.Execution.BackoffLimit)
	}
	ttl := int64(86400)
	if sp.Execution.TTLSecondsAfterFinished != nil {
		ttl = int64(*sp.Execution.TTLSecondsAfterFinished)
	}
	var activeDeadline any
	if sp.Execution.ActiveDeadlineSeconds != nil {
		activeDeadline = *sp.Execution.ActiveDeadlineSeconds
	}

	egress := string(model.EgressDenyAll)
	if sp.Network.EgressMode != "" {
		egress = string(sp.Network.EgressMode)
	}

	_, err := tx.ExecContext(ctx,
		`INSERT INTO definition (`+definitionColumns+`)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		d.UID, d.Name, d.Namespace, sp.DisplayName, sp.Description, d.Generation,
		hash, boolInt(sp.Suspend), string(sp.Code.Kind), snippetFilename, snippetContent,
		gitURL, gitRev, gitPath, gitEntry, gitSecret, gitKnownHosts, gitDepth, gitProjectRef, gitCredentialRef, gitRefKind,
		string(sp.Runtime.Kind), nullString(sp.Runtime.Ref), nullString(sp.Runtime.Image),
		cron, tz, concurrency, startingDeadline, successHistory, failHistory,
		backoff, activeDeadline, ttl,
		sp.ServiceAccountName, sp.Resources.CPURequest, sp.Resources.CPULimit,
		sp.Resources.MemoryRequest, sp.Resources.MemoryLimit,
		string(sp.Dependencies.Manager), nullString(sp.Dependencies.CacheClaim), egress,
		// The notification policy is part of the spec and therefore of its hash. It has to
		// round-trip through storage or hash(spec as saved) never equals hash(spec as read back)
		// — which is the phantom-drift bug schema/krow/0002_provenance.sql exists to have fixed
		// once. TestSpecHashSurvivesStorage is what keeps this honest.
		string(sp.Notify.When), sp.Notify.Target,
		// Ownership, and it is on the envelope rather than in the spec on purpose — moving a
		// definition between organisations must not change its spec hash and re-emit its manifests.
		// It was declared by migration 0004 and written by nothing at all until now: the column
		// existed, defaulted to '', and every definition was therefore unowned for ever. Update
		// carries it through because it rebuilds from `current`, which is the DELETE+INSERT path
		// that would otherwise have dropped it.
		d.Organisation,
		// The name of the library inventory, or '' for a job that runs against no host list. In
		// the spec hash like the rest of the spec: which fleet a play targets is the definition's
		// intent. What the inventory *contains* is not, and is not stored here — see
		// model.DefinitionSpec.InventoryRef for why that reference is not copied.
		sp.InventoryRef,
		// managed_by: always '' since the Definition CRD was removed (2026-11-17). The column stays,
		// a plain TEXT with no CHECK, because dropping it buys nothing and migration 0033 cleared it.
		"",
		// The trigger's one scalar; its two lists go to definition_trigger above. In the spec hash
		// like the rest of the spec, because turning it on changes what the definition does.
		boolInt(sp.Trigger.FollowRef),
		d.CreationTimestamp.UnixMilli(), now.UnixMilli(),
		// The labels, on the envelope beside managed_by: see 0034_definition_tags.sql.
		strings.Join(d.Tags, "\n"),
		// Part of the spec and of its hash: pinning or unpinning changes what the template clones.
		boolInt(gitPinned))
	if err != nil {
		return fmt.Errorf("insert definition %s/%s: %w", d.Namespace, d.Name, err)
	}
	return nil
}

func insertChildren(ctx context.Context, tx *sql.Tx, d model.Definition) error {
	for i, p := range d.Spec.Parameters {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_parameter
			 (definition_id, name, ordinal, type, description, required, default_value, hidden)
			 VALUES (?,?,?,?,?,?,?,?)`,
			d.UID, p.Name, i, string(p.Type), p.Description, boolInt(p.Required), p.Default, boolInt(p.Hidden)); err != nil {
			return fmt.Errorf("insert parameter %s of %s/%s: %w", p.Name, d.Namespace, d.Name, err)
		}
		for j, opt := range p.Options {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO definition_parameter_option
				 (definition_id, parameter_name, ordinal, value) VALUES (?,?,?,?)`,
				d.UID, p.Name, j, opt); err != nil {
				return fmt.Errorf("insert option %q of parameter %s: %w", opt, p.Name, err)
			}
		}
	}
	for i, e := range d.Spec.Env {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_env (definition_id, name, ordinal, value) VALUES (?,?,?,?)`,
			d.UID, e.Name, i, e.Value); err != nil {
			return fmt.Errorf("insert env %s of %s/%s: %w", e.Name, d.Namespace, d.Name, err)
		}
	}
	if err := insertPlacement(ctx, tx, d); err != nil {
		return err
	}
	for i, r := range d.Spec.SecretRefs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_secret_ref
			 (definition_id, name, ordinal, credential_ref, secret_name, secret_key, target,
			  env_name, mount_path)
			 VALUES (?,?,?,?,?,?,?,?,?)`,
			d.UID, r.Name, i, r.CredentialRef, r.SecretName, r.Key, string(r.Target),
			nullString(r.EnvName), nullString(r.MountPath)); err != nil {
			return fmt.Errorf("insert secret ref %s of %s/%s: %w", r.Name, d.Namespace, d.Name, err)
		}
	}
	// A set keyed by name rather than an ordered list: the emitter iterates the descriptor's
	// contributions and looks values up here, so nothing reads an order.
	for _, o := range d.Spec.Options {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_option (definition_id, name, value) VALUES (?,?,?)`,
			d.UID, o.Name, o.Value); err != nil {
			return fmt.Errorf("insert option %s of %s/%s: %w", o.Name, d.Namespace, d.Name, err)
		}
	}
	for _, b := range d.Spec.Credentials {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_credential
			 (definition_id, contribution, credential_ref, secret_name) VALUES (?,?,?,?)`,
			d.UID, b.Contribution, b.CredentialRef, b.SecretName); err != nil {
			return fmt.Errorf("insert credential binding %s of %s/%s: %w",
				b.Contribution, d.Namespace, d.Name, err)
		}
		// The key NAMES, ordered, because this half does round-trip into the spec and the spec hash
		// would disagree with itself if the order came back different.
		for j, key := range b.Keys {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO definition_credential_key
				 (definition_id, contribution, ordinal, key_name) VALUES (?,?,?,?)`,
				d.UID, b.Contribution, j, key); err != nil {
				return fmt.Errorf("insert credential key %q of %s: %w", key, b.Contribution, err)
			}
		}
	}
	for i, req := range d.Spec.Dependencies.Requirements {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_dependency (definition_id, ordinal, requirement) VALUES (?,?,?)`,
			d.UID, i, req); err != nil {
			return fmt.Errorf("insert dependency %q of %s/%s: %w", req, d.Namespace, d.Name, err)
		}
	}
	for i, tok := range d.Spec.Command {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_argv (definition_id, kind, ordinal, token) VALUES (?,'command',?,?)`,
			d.UID, i, tok); err != nil {
			return fmt.Errorf("insert command token of %s/%s: %w", d.Namespace, d.Name, err)
		}
	}
	for i, tok := range d.Spec.Args {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_argv (definition_id, kind, ordinal, token) VALUES (?,'args',?,?)`,
			d.UID, i, tok); err != nil {
			return fmt.Errorf("insert arg token of %s/%s: %w", d.Namespace, d.Name, err)
		}
	}
	// The trigger's two lists, one table with a kind — unlike the egress pair below, these are
	// independent filters rather than a cross product, so sharing a table changes nothing.
	for i, e := range d.Spec.Trigger.Events {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_trigger (definition_id, kind, ordinal, value) VALUES (?,'event',?,?)`,
			d.UID, i, e); err != nil {
			return fmt.Errorf("insert trigger event %q of %s/%s: %w", e, d.Namespace, d.Name, err)
		}
	}
	for i, ref := range d.Spec.Trigger.Refs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_trigger (definition_id, kind, ordinal, value) VALUES (?,'ref',?,?)`,
			d.UID, i, ref); err != nil {
			return fmt.Errorf("insert trigger ref %q of %s/%s: %w", ref, d.Namespace, d.Name, err)
		}
	}
	for i, a := range d.Spec.Trigger.Actions {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_trigger (definition_id, kind, ordinal, value) VALUES (?,'action',?,?)`,
			d.UID, i, a); err != nil {
			return fmt.Errorf("insert trigger action %q of %s/%s: %w", a, d.Namespace, d.Name, err)
		}
	}
	// Two lists, two tables: NetworkPolicy's `to` and `ports` combine as a cross
	// product, so storing them on shared rows would change the emitted policy.
	for i, cidr := range d.Spec.Network.AllowCIDRs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_egress_cidr (definition_id, ordinal, cidr) VALUES (?,?,?)`,
			d.UID, i, cidr); err != nil {
			return fmt.Errorf("insert egress cidr %q of %s/%s: %w", cidr, d.Namespace, d.Name, err)
		}
	}
	for i, p := range d.Spec.Network.AllowPorts {
		var endPort any
		if p.EndPort != nil {
			endPort = int64(*p.EndPort)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_egress_port (definition_id, ordinal, protocol, port, end_port)
			 VALUES (?,?,?,?,?)`,
			d.UID, i, p.Protocol, int64(p.Port), endPort); err != nil {
			return fmt.Errorf("insert egress port %d of %s/%s: %w", p.Port, d.Namespace, d.Name, err)
		}
	}
	return nil
}

func (s *Store) loadChildren(ctx context.Context, d *model.Definition) error {
	if _, err := s.queryRows(ctx,
		`SELECT name, type, description, required, default_value, hidden
		 FROM definition_parameter WHERE definition_id = ? ORDER BY ordinal`, d.UID,
		func(rows *sql.Rows) error {
			var p model.ParameterSpec
			var typ string
			var required, hidden int
			if err := rows.Scan(&p.Name, &typ, &p.Description, &required, &p.Default, &hidden); err != nil {
				return err
			}
			p.Type = model.ParameterType(typ)
			p.Required = required == 1
			p.Hidden = hidden == 1
			d.Spec.Parameters = append(d.Spec.Parameters, p)
			return nil
		}); err != nil {
		return fmt.Errorf("load parameters of definition %s: %w", d.UID, err)
	}

	if _, err := s.queryRows(ctx,
		`SELECT parameter_name, value FROM definition_parameter_option
		 WHERE definition_id = ? ORDER BY parameter_name, ordinal`, d.UID,
		func(rows *sql.Rows) error {
			var name, value string
			if err := rows.Scan(&name, &value); err != nil {
				return err
			}
			for i := range d.Spec.Parameters {
				if d.Spec.Parameters[i].Name == name {
					d.Spec.Parameters[i].Options = append(d.Spec.Parameters[i].Options, value)
				}
			}
			return nil
		}); err != nil {
		return fmt.Errorf("load parameter options of definition %s: %w", d.UID, err)
	}

	if _, err := s.queryRows(ctx,
		`SELECT name, value FROM definition_env WHERE definition_id = ? ORDER BY ordinal`, d.UID,
		func(rows *sql.Rows) error {
			var e model.EnvVar
			if err := rows.Scan(&e.Name, &e.Value); err != nil {
				return err
			}
			d.Spec.Env = append(d.Spec.Env, e)
			return nil
		}); err != nil {
		return fmt.Errorf("load env of definition %s: %w", d.UID, err)
	}
	if err := s.loadPlacement(ctx, d); err != nil {
		return err
	}

	if _, err := s.queryRows(ctx,
		`SELECT name, credential_ref, secret_name, secret_key, target, env_name, mount_path
		 FROM definition_secret_ref WHERE definition_id = ? ORDER BY ordinal`, d.UID,
		func(rows *sql.Rows) error {
			var r model.SecretRef
			var target string
			var envName, mountPath sql.NullString
			if err := rows.Scan(&r.Name, &r.CredentialRef, &r.SecretName, &r.Key,
				&target, &envName, &mountPath); err != nil {
				return err
			}
			r.Target = model.SecretTargetKind(target)
			r.EnvName, r.MountPath = envName.String, mountPath.String
			d.Spec.SecretRefs = append(d.Spec.SecretRefs, r)
			return nil
		}); err != nil {
		return fmt.Errorf("load secret refs of definition %s: %w", d.UID, err)
	}

	if _, err := s.queryRows(ctx,
		`SELECT requirement FROM definition_dependency WHERE definition_id = ? ORDER BY ordinal`, d.UID,
		func(rows *sql.Rows) error {
			var req string
			if err := rows.Scan(&req); err != nil {
				return err
			}
			d.Spec.Dependencies.Requirements = append(d.Spec.Dependencies.Requirements, req)
			return nil
		}); err != nil {
		return fmt.Errorf("load dependencies of definition %s: %w", d.UID, err)
	}

	if _, err := s.queryRows(ctx,
		`SELECT kind, token FROM definition_argv WHERE definition_id = ? ORDER BY kind, ordinal`, d.UID,
		func(rows *sql.Rows) error {
			var kind, token string
			if err := rows.Scan(&kind, &token); err != nil {
				return err
			}
			if kind == "command" {
				d.Spec.Command = append(d.Spec.Command, token)
			} else {
				d.Spec.Args = append(d.Spec.Args, token)
			}
			return nil
		}); err != nil {
		return fmt.Errorf("load argv of definition %s: %w", d.UID, err)
	}

	// `ORDER BY kind, ordinal` and not `ORDER BY ordinal`: the two lists share a table, so ordering
	// by ordinal alone would interleave them and the order within each list is what the author wrote.
	// Same shape as the argv loader above, and the same reason.
	if _, err := s.queryRows(ctx,
		`SELECT kind, value FROM definition_trigger WHERE definition_id = ? ORDER BY kind, ordinal`, d.UID,
		func(rows *sql.Rows) error {
			var kind, value string
			if err := rows.Scan(&kind, &value); err != nil {
				return err
			}
			// A switch and not an if/else: with four kinds, "everything that is not an event is a
			// ref" would file a new kind silently into the ref list, and a ref list holding
			// `queued` refuses every delivery while looking configured.
			switch kind {
			case "event":
				d.Spec.Trigger.Events = append(d.Spec.Trigger.Events, value)
			case "ref":
				d.Spec.Trigger.Refs = append(d.Spec.Trigger.Refs, value)
			case "action":
				d.Spec.Trigger.Actions = append(d.Spec.Trigger.Actions, value)
			default:
				return fmt.Errorf("definition %s has a trigger row of unknown kind %q; the CHECK "+
					"on definition_trigger and this switch have drifted apart", d.UID, kind)
			}
			return nil
		}); err != nil {
		return fmt.Errorf("load trigger of definition %s: %w", d.UID, err)
	}

	if _, err := s.queryRows(ctx,
		`SELECT cidr FROM definition_egress_cidr WHERE definition_id = ? ORDER BY ordinal`, d.UID,
		func(rows *sql.Rows) error {
			var cidr string
			if err := rows.Scan(&cidr); err != nil {
				return err
			}
			d.Spec.Network.AllowCIDRs = append(d.Spec.Network.AllowCIDRs, cidr)
			return nil
		}); err != nil {
		return fmt.Errorf("load egress cidrs of definition %s: %w", d.UID, err)
	}

	if _, err := s.queryRows(ctx,
		`SELECT protocol, port, end_port FROM definition_egress_port
		 WHERE definition_id = ? ORDER BY ordinal`, d.UID,
		func(rows *sql.Rows) error {
			var p model.PortRange
			var port int64
			var endPort sql.NullInt64
			if err := rows.Scan(&p.Protocol, &port, &endPort); err != nil {
				return err
			}
			p.Port = int32(port)
			if endPort.Valid {
				e := int32(endPort.Int64)
				p.EndPort = &e
			}
			d.Spec.Network.AllowPorts = append(d.Spec.Network.AllowPorts, p)
			return nil
		}); err != nil {
		return fmt.Errorf("load egress ports of definition %s: %w", d.UID, err)
	}

	// ORDER BY name, not by an ordinal there is none of: the write path sorts by name too
	// (ui.Form.Spec), so the list read back is the list that was hashed.
	if _, err := s.queryRows(ctx,
		`SELECT name, value FROM definition_option WHERE definition_id = ? ORDER BY name`, d.UID,
		func(rows *sql.Rows) error {
			var o model.OptionValue
			if err := rows.Scan(&o.Name, &o.Value); err != nil {
				return err
			}
			d.Spec.Options = append(d.Spec.Options, o)
			return nil
		}); err != nil {
		return fmt.Errorf("load options of definition %s: %w", d.UID, err)
	}

	if _, err := s.queryRows(ctx,
		`SELECT contribution, credential_ref, secret_name FROM definition_credential
		 WHERE definition_id = ? ORDER BY contribution`, d.UID,
		func(rows *sql.Rows) error {
			var b model.CredentialBinding
			if err := rows.Scan(&b.Contribution, &b.CredentialRef, &b.SecretName); err != nil {
				return err
			}
			d.Spec.Credentials = append(d.Spec.Credentials, b)
			return nil
		}); err != nil {
		return fmt.Errorf("load credential bindings of definition %s: %w", d.UID, err)
	}
	if _, err := s.queryRows(ctx,
		`SELECT contribution, key_name FROM definition_credential_key
		 WHERE definition_id = ? ORDER BY contribution, ordinal`, d.UID,
		func(rows *sql.Rows) error {
			var contribution, key string
			if err := rows.Scan(&contribution, &key); err != nil {
				return err
			}
			for i := range d.Spec.Credentials {
				if d.Spec.Credentials[i].Contribution == contribution {
					d.Spec.Credentials[i].Keys = append(d.Spec.Credentials[i].Keys, key)
				}
			}
			return nil
		}); err != nil {
		return fmt.Errorf("load credential keys of definition %s: %w", d.UID, err)
	}
	return nil
}

func (s *Store) queryRows(ctx context.Context, q string, arg string, fn func(*sql.Rows) error) (int, error) {
	rows, err := s.db.QueryContext(ctx, q, arg)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		if err := fn(rows); err != nil {
			return n, err
		}
		n++
	}
	return n, rows.Err()
}

type rowScanner interface{ Scan(dest ...any) error }

func scanDefinition(row rowScanner) (model.Definition, error) {
	var d model.Definition
	var sp model.DefinitionSpec

	var suspend int
	var codeKind, runtimeKind, concurrency, egress, depsManager string
	var snippetFilename, snippetContent sql.NullString
	var gitURL, gitRev, gitPath, gitEntry, gitSecret, gitKnownHosts sql.NullString
	var gitDepth int64
	var gitProjectRef, gitCredentialRef, gitRefKind string
	var runtimeRef, customImage, cron, tz, cacheClaim sql.NullString
	var startingDeadline, activeDeadline sql.NullInt64
	var successHistory, failHistory, backoff, ttl int64
	var createdAt, updatedAt int64
	var notifyWhen, notifyTarget string
	var inventoryRef string
	var followRef int64
	var tags string
	var gitPinned int64

	if err := row.Scan(
		&d.UID, &d.Name, &d.Namespace, &sp.DisplayName, &sp.Description, &d.Generation,
		new(string), &suspend, &codeKind, &snippetFilename, &snippetContent,
		&gitURL, &gitRev, &gitPath, &gitEntry, &gitSecret, &gitKnownHosts, &gitDepth,
		&gitProjectRef, &gitCredentialRef, &gitRefKind,
		&runtimeKind, &runtimeRef, &customImage, &cron, &tz, &concurrency,
		&startingDeadline, &successHistory, &failHistory, &backoff, &activeDeadline, &ttl,
		&sp.ServiceAccountName, &sp.Resources.CPURequest, &sp.Resources.CPULimit,
		&sp.Resources.MemoryRequest, &sp.Resources.MemoryLimit,
		&depsManager, &cacheClaim, &egress, &notifyWhen, &notifyTarget,
		&d.Organisation, &inventoryRef, new(string), &followRef,
		&createdAt, &updatedAt, &tags, &gitPinned,
	); err != nil {
		return model.Definition{}, err
	}

	if tags != "" {
		d.Tags = strings.Split(tags, "\n")
	}
	d.CreationTimestamp = time.UnixMilli(createdAt).UTC()
	sp.Suspend = suspend == 1
	// The trigger's lists are loaded separately, like the argv and the dependencies; this is its one
	// scalar.
	sp.Trigger.FollowRef = followRef == 1
	sp.InventoryRef = inventoryRef
	sp.Code.Kind = model.CodeSourceKind(codeKind)
	switch sp.Code.Kind {
	case model.CodeSourceSnippet:
		sp.Code.Snippet = &model.SnippetSource{
			Filename: snippetFilename.String, Content: snippetContent.String,
		}
	case model.CodeSourceGit:
		sp.Code.Git = &model.GitSource{
			ProjectRef: gitProjectRef,
			RefKind:    model.GitRefKind(gitRefKind),
			Pinned:     gitPinned == 1,
			URL:        gitURL.String, Revision: gitRev.String, Path: gitPath.String,
			KnownHosts:    gitKnownHosts.String,
			Entrypoint:    gitEntry.String,
			CredentialRef: gitCredentialRef, CredentialsSecret: gitSecret.String,
			Depth: int32(gitDepth),
		}
	}
	sp.Runtime = model.RuntimeSelector{
		Kind: model.RuntimeSelectorKind(runtimeKind), Ref: runtimeRef.String, Image: customImage.String,
	}
	if cron.Valid {
		sched := &model.ScheduleSpec{
			Cron:              cron.String,
			TimeZone:          tz.String,
			ConcurrencyPolicy: model.ConcurrencyPolicy(concurrency),
		}
		if startingDeadline.Valid {
			sched.StartingDeadlineSeconds = &startingDeadline.Int64
		}
		sh, fh := int32(successHistory), int32(failHistory)
		sched.SuccessfulJobsHistoryLimit, sched.FailedJobsHistoryLimit = &sh, &fh
		sp.Schedule = sched
	}
	b, t := int32(backoff), int32(ttl)
	sp.Execution.BackoffLimit, sp.Execution.TTLSecondsAfterFinished = &b, &t
	if activeDeadline.Valid {
		sp.Execution.ActiveDeadlineSeconds = &activeDeadline.Int64
	}
	sp.Dependencies.Manager = model.DependencyManager(depsManager)
	sp.Dependencies.CacheClaim = cacheClaim.String
	sp.Network.EgressMode = model.EgressMode(egress)
	sp.Notify = model.NotifySpec{When: model.NotifyWhen(notifyWhen), Target: notifyTarget}

	d.Spec = sp
	return d, nil
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// timeFromMillis is the inverse of the UnixMilli() every timestamp column stores.
// UTC, always: a local-zone timestamp read back on a machine in another zone is a
// different instant, and these end up in a UI next to cron previews.
func timeFromMillis(ms int64) time.Time {
	return time.UnixMilli(ms).UTC()
}

// SetOrganisation moves a definition to another organisation, or to none.
//
// Its own method rather than a field on Update, and that separation is the design: Update replaces the
// spec and bumps the generation, which re-emits manifests, whereas ownership is on the envelope and
// changes nothing about what the job does. Folding them together would mean every move produced a new
// generation and a fresh apply — a permissions change rewriting what reaches the cluster.
//
// No scope parameter. The caller is an administrator by the time it gets here — moving a definition
// between organisations is precisely the act a scope would prevent — so the authorisation is the route's
// and the check is in ui.Guard's table, where it can be reviewed alongside every other admin capability.
func (s *Store) SetOrganisation(ctx context.Context, id, organisation string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE definition SET organisation_id = ?, updated_at = ? WHERE id = ?`,
		organisation, s.now().UnixMilli(), id)
	if err != nil {
		return fmt.Errorf("set organisation of definition %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set organisation of definition %s: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("definition %s: %w", id, port.ErrNotFound)
	}
	return nil
}

// SetTags replaces a definition's labels. Not an update: no new generation, nothing re-applied — a label
// is not part of what the definition does.
func (s *Store) SetTags(ctx context.Context, id string, tags []string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE definition SET tags = ?, updated_at = ? WHERE id = ?`,
		strings.Join(tags, "\n"), s.now().UnixMilli(), id)
	if err != nil {
		return fmt.Errorf("set labels of definition %s: %w", id, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("definition %s: %w", id, port.ErrNotFound)
	}
	return nil
}
