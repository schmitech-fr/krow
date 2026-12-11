package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"krow/internal/krow/model"
	"krow/internal/ulid"
)

// The identity store: accounts, organisations, memberships and sessions.
//
// Two things here are security-relevant rather than merely CRUD, and both are worth reading
// before changing anything:
//
//  1. **A password verifier is written by exactly two methods** — CreateAccount and
//     SetPassword — and is read by exactly one, AccountByUsername, which is the login path.
//     Every other read (ListAccounts, AccountByID) leaves PasswordHash empty. That is not
//     tidiness: it is what makes "no handler can accidentally render a hash" checkable by
//     reading the SELECT lists in this file.
//  2. **Sessions are stored hashed**, and the validating query filters on expiry in SQL. A row
//     the sweep has not reached yet is therefore still not usable, so expiry does not depend on
//     the sweep having run.

// ErrNoAccount is returned when a username or id does not resolve.
//
// Never distinguished from a wrong password at the HTTP layer: the login handler collapses both
// into one message, and DummyVerify equalises the timing.
var ErrNoAccount = errors.New("store: no such account")

// accountColumns is the read list for everything except login. Note the absence of
// password_hash — see the file comment.
const accountColumns = `id, username, display_name, email, source, role, disabled,
	must_change_password, last_login_at, created_at, oidc_subject`

// CreateAccount inserts an account. The verifier must already be encoded by auth.HashPassword;
// this store never hashes, because a store that hashes is a store that can be asked to hash
// with the wrong cost.
func (s *Store) CreateAccount(ctx context.Context, a model.Account) (model.Account, error) {
	if err := a.Validate(); err != nil {
		return model.Account{}, err
	}
	a.UID = ulid.New(s.now())
	a.CreationTimestamp = s.now()
	now := s.now().UnixMilli()

	_, err := s.db.ExecContext(ctx,
		`INSERT INTO account (id, username, display_name, email, source, password_hash, role,
		 disabled, must_change_password, created_at, updated_at, oidc_subject)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		a.UID, a.Username, a.DisplayName, a.Email, string(a.Source), a.PasswordHash,
		string(a.Role), boolInt(a.Disabled), boolInt(a.MustChangePassword), now, now, a.Subject)
	if err != nil {
		if isUnique(err) {
			// Named, because the form has to say which field collided rather than reporting a
			// constraint name at someone.
			return model.Account{}, fmt.Errorf("an account named %q already exists", a.Username)
		}
		return model.Account{}, fmt.Errorf("create account %q: %w", a.Username, err)
	}
	a.PasswordHash = ""
	return a, nil
}

// AccountByUsername is the login path, and the only read that returns the verifier.
//
// Case-insensitive, matching the unique index on lower(username): if the lookup and the
// constraint disagreed, "Admin" and "admin" would be two accounts and the second would be a
// privilege escalation nobody planned.
func (s *Store) AccountByUsername(ctx context.Context, username string) (model.Account, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+accountColumns+`, password_hash FROM account WHERE lower(username) = lower(?)`,
		username)
	a, err := scanAccount(row, true)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Account{}, ErrNoAccount
	}
	if err != nil {
		return model.Account{}, fmt.Errorf("read account %q: %w", username, err)
	}
	return a, nil
}

// AccountByID reads one account without its verifier.
func (s *Store) AccountByID(ctx context.Context, id string) (model.Account, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM account WHERE id = ?`, id)
	a, err := scanAccount(row, false)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Account{}, ErrNoAccount
	}
	if err != nil {
		return model.Account{}, fmt.Errorf("read account %s: %w", id, err)
	}
	return a, nil
}

// ListAccounts returns every account, newest last, without verifiers.
func (s *Store) ListAccounts(ctx context.Context) ([]model.Account, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+accountColumns+` FROM account ORDER BY username`)
	if err != nil {
		return nil, fmt.Errorf("list accounts: %w", err)
	}
	defer rows.Close()
	var out []model.Account
	for rows.Next() {
		a, err := scanAccount(rows, false)
		if err != nil {
			return nil, fmt.Errorf("scan account: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CountAccounts is how the bootstrap decides whether an install has any identity yet.
func (s *Store) CountAccounts(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM account`).Scan(&n); err != nil {
		return 0, fmt.Errorf("count accounts: %w", err)
	}
	return n, nil
}

// CountAdmins counts enabled admins, and exists to stop the last one being removed.
//
// Enabled, not merely present: an install whose only admin is disabled is an install nobody can
// administer, which is the same lockout by a different route.
func (s *Store) CountAdmins(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM account WHERE role = ? AND disabled = 0`, string(model.RoleAdmin)).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count admins: %w", err)
	}
	return n, nil
}

// AccountBySubject finds the OIDC account a provider's subject signed in as. Exact match: a subject is
// opaque, and folding its case could make two of them one. Never returns the verifier — an OIDC
// account has none, and this is not the password login path.
func (s *Store) AccountBySubject(ctx context.Context, subject string) (model.Account, error) {
	if subject == "" {
		return model.Account{}, ErrNoAccount
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+accountColumns+` FROM account WHERE source = 'oidc' AND oidc_subject = ?`, subject)
	a, err := scanAccount(row, false)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Account{}, ErrNoAccount
	}
	if err != nil {
		return model.Account{}, fmt.Errorf("read account by subject: %w", err)
	}
	return a, nil
}

// BindSubject records the subject of an OIDC account that has none yet — one created before krow
// stored subjects. Conditional on the column still being empty, so it binds once: a second subject
// arriving with the same handle finds it taken, and the caller refuses rather than rebinding.
func (s *Store) BindSubject(ctx context.Context, id, subject string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE account SET oidc_subject = ?, updated_at = ? WHERE id = ? AND source = 'oidc' AND oidc_subject = ''`,
		subject, s.now().UnixMilli(), id)
	if err != nil {
		if isUnique(err) {
			return fmt.Errorf("subject %q already belongs to another account", subject)
		}
		return fmt.Errorf("bind subject of account %s: %w", id, err)
	}
	return mustAffect(res, "account", id)
}

// UpdateAccount writes the mutable metadata. Never the password: that is SetPassword, so the
// two appear separately in a diff.
func (s *Store) UpdateAccount(ctx context.Context, a model.Account) error {
	// ValidateProfile and not Validate: the statement below does not mention password_hash, so insisting
	// that the account carry a verifier was checking a field this operation cannot affect. It also made
	// the operation impossible, because every caller reads through accountColumns — which omits that
	// column on purpose — so the account in hand never has one. See model.Account.ValidateProfile.
	if err := a.ValidateProfile(); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE account SET display_name=?, email=?, role=?, disabled=?, must_change_password=?,
		 updated_at=? WHERE id=?`,
		a.DisplayName, a.Email, string(a.Role), boolInt(a.Disabled),
		boolInt(a.MustChangePassword), s.now().UnixMilli(), a.UID)
	if err != nil {
		return fmt.Errorf("update account %s: %w", a.UID, err)
	}
	return mustAffect(res, "account", a.UID)
}

// SetPassword replaces the verifier and clears the must-change flag.
//
// Clearing the flag here rather than in the caller is deliberate: the flag exists to force this
// call, so the only correct place to clear it is the moment it happens. A caller that had to
// remember would eventually forget, leaving a warning banner on an account that has already
// changed its password.
func (s *Store) SetPassword(ctx context.Context, id, verifier string) error {
	if verifier == "" {
		return errors.New("store: refusing to set an empty password verifier")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE account SET password_hash=?, must_change_password=0, updated_at=? WHERE id=?`,
		verifier, s.now().UnixMilli(), id)
	if err != nil {
		return fmt.Errorf("set password for %s: %w", id, err)
	}
	return mustAffect(res, "account", id)
}

// TouchLogin records a successful sign-in.
func (s *Store) TouchLogin(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE account SET last_login_at=? WHERE id=?`, s.now().UnixMilli(), id)
	if err != nil {
		return fmt.Errorf("record login for %s: %w", id, err)
	}
	return nil
}

// DeleteAccount removes an account and, by cascade, its memberships and sessions.
//
// Offered alongside disabling rather than instead of it. Disabling is the right answer when the
// account authored things — the history names an author and deleting the row makes that name
// unresolvable — and the UI says so at the point of choosing.
func (s *Store) DeleteAccount(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM account WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete account %s: %w", id, err)
	}
	return mustAffect(res, "account", id)
}

// ---------------------------------------------------------------------------
// Organisations and memberships
// ---------------------------------------------------------------------------

// CreateOrganisation inserts an organisation.
func (s *Store) CreateOrganisation(ctx context.Context, o model.Organisation) (model.Organisation, error) {
	if err := o.Validate(); err != nil {
		return model.Organisation{}, err
	}
	o.UID = ulid.New(s.now())
	o.CreationTimestamp = s.now()
	now := s.now().UnixMilli()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO organisation
		   (id, name, display_name, description, created_at, updated_at)
		 VALUES (?,?,?,?,?,?)`,
		o.UID, o.Name, o.DisplayName, o.Description, now, now)
	if err != nil {
		if isUnique(err) {
			return model.Organisation{}, fmt.Errorf("an organisation named %q already exists", o.Name)
		}
		return model.Organisation{}, fmt.Errorf("create organisation %q: %w", o.Name, err)
	}
	return o, nil
}

// ListOrganisations returns every organisation by name.
func (s *Store) ListOrganisations(ctx context.Context) ([]model.Organisation, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, display_name, description, created_at
		   FROM organisation ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list organisations: %w", err)
	}
	defer rows.Close()
	var out []model.Organisation
	for rows.Next() {
		var o model.Organisation
		var created int64
		if err := rows.Scan(&o.UID, &o.Name, &o.DisplayName, &o.Description, &created); err != nil {
			return nil, fmt.Errorf("scan organisation: %w", err)
		}
		o.CreationTimestamp = time.UnixMilli(created).UTC()
		out = append(out, o)
	}
	return out, rows.Err()
}

// DeleteOrganisation removes an organisation. Memberships cascade; owned objects do not — their
// organisation_id is left pointing at a row that no longer exists, which reads as "owned by
// nobody" and is the same state as before organisations existed.
//
// Deliberately not a cascade onto definitions: deleting an organisation must never delete the
// CronJobs its members authored. Those are in the cluster and would keep running with no record
// in the product, which is the worst of both outcomes.
func (s *Store) DeleteOrganisation(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete organisation %s: %w", id, err)
	}
	defer tx.Rollback()

	// Owned objects move to the default organisation. One statement per owned table rather than a
	// cascade for the reason above.
	//
	// They used to be set to '', and that stopped being safe the moment '' stopped being admitted by a
	// scope: an administrator deleting an organisation would have made every definition, credential and
	// repository its members authored invisible to them — present in the database, absent from every
	// screen, and reachable only by an administrator who thought to look. Landing them in the default
	// organisation keeps them findable and keeps the invariant total: after any operation, every row has
	// an organisation.
	//
	// Refused rather than guessed if the default is missing. Deleting an organisation with nowhere to put
	// its contents is the one case where doing nothing is better than doing half of it.
	var fallback string
	if err := tx.QueryRowContext(ctx,
		`SELECT id FROM organisation WHERE name = ?`, model.DefaultOrganisation).Scan(&fallback); err != nil {
		return fmt.Errorf("delete organisation %s: its contents would have nowhere to go, because there "+
			"is no organisation called %q to move them to. Create one and retry: %w",
			id, model.DefaultOrganisation, err)
	}
	if fallback == id {
		return fmt.Errorf("refusing to delete organisation %s: it is the default one, which is where "+
			"everything else falls back to. Move its contents elsewhere first", id)
	}
	for _, table := range ownedTables {
		if _, err := tx.ExecContext(ctx,
			`UPDATE `+table+` SET organisation_id = ? WHERE organisation_id = ?`,
			fallback, id); err != nil {
			return fmt.Errorf("move %s out of organisation %s: %w", table, id, err)
		}
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM organisation WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete organisation %s: %w", id, err)
	}
	if err := mustAffect(res, "organisation", id); err != nil {
		return err
	}
	return tx.Commit()
}

// ownedTables is every table whose rows an organisation owns, which DeleteOrganisation moves to the
// default one. Declared rather than read from the schema at run time, so a table that only *mentions*
// an organisation is never rewritten by accident; TestEveryOwnedTableIsMovedWhenItsOrganisationGoes
// walks sqlite_master, so a new owned table that is not listed here fails a test instead of leaving its
// rows pointing at a deleted organisation (BUG-36: inventories, since 0017, were missed).
//
// membership is absent on purpose: a role in a deleted organisation means nothing, and its foreign key
// cascades it away.
var ownedTables = []string{"definition", "credential", "project", "inventory"}

// SetMembership adds or changes an account's role in an organisation.
func (s *Store) SetMembership(ctx context.Context, m model.Membership) error {
	if err := m.Validate(); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO membership (account_id, organisation_id, role, created_at)
		 VALUES (?,?,?,?)
		 ON CONFLICT (account_id, organisation_id) DO UPDATE SET role = excluded.role`,
		m.AccountID, m.OrganisationID, string(m.Role), s.now().UnixMilli())
	if err != nil {
		return fmt.Errorf("set membership: %w", err)
	}
	return nil
}

// RemoveMembership revokes a role inside one organisation.
func (s *Store) RemoveMembership(ctx context.Context, accountID, orgID string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM membership WHERE account_id = ? AND organisation_id = ?`, accountID, orgID)
	if err != nil {
		return fmt.Errorf("remove membership: %w", err)
	}
	return nil
}

// MembershipsOf returns one account's organisation roles, keyed by organisation id.
//
// A map because that is what model.Principal holds: the request's authorisation state is
// resolved once and then answered from memory, so no handler issues a query to decide whether it
// may run.
func (s *Store) MembershipsOf(ctx context.Context, accountID string) (map[string]model.Role, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT organisation_id, role FROM membership WHERE account_id = ?`, accountID)
	if err != nil {
		return nil, fmt.Errorf("read memberships of %s: %w", accountID, err)
	}
	defer rows.Close()
	out := map[string]model.Role{}
	for rows.Next() {
		var org, role string
		if err := rows.Scan(&org, &role); err != nil {
			return nil, fmt.Errorf("scan membership: %w", err)
		}
		out[org] = model.Role(role)
	}
	return out, rows.Err()
}

// MembersOf lists an organisation's members, with usernames for display.
func (s *Store) MembersOf(ctx context.Context, orgID string) ([]model.Membership, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT m.account_id, m.organisation_id, m.role, a.username
		 FROM membership m JOIN account a ON a.id = m.account_id
		 WHERE m.organisation_id = ? ORDER BY a.username`, orgID)
	if err != nil {
		return nil, fmt.Errorf("read members of %s: %w", orgID, err)
	}
	defer rows.Close()
	var out []model.Membership
	for rows.Next() {
		var m model.Membership
		var role string
		if err := rows.Scan(&m.AccountID, &m.OrganisationID, &role, &m.Username); err != nil {
			return nil, fmt.Errorf("scan member: %w", err)
		}
		m.Role = model.Role(role)
		out = append(out, m)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Sessions
// ---------------------------------------------------------------------------

// Session is a live sign-in, as the middleware needs it.
type Session struct {
	TokenHash  string
	AccountID  string
	CSRFToken  string
	ExpiresAt  time.Time
	LastSeenAt time.Time
	// CreatedAt is the sign-in, which bounds how long the idle window may keep sliding.
	CreatedAt time.Time
}

// CreateSession stores a session keyed by the hash of its cookie value.
//
// The caller keeps the cookie value and hands this the hash; this store never sees a usable
// token, so nothing it logs or returns can be replayed.
func (s *Store) CreateSession(ctx context.Context, tokenHash, accountID, csrf string,
	expires time.Time, userAgent, ip string) error {

	if tokenHash == "" || csrf == "" {
		return errors.New("store: a session needs a token hash and a CSRF token")
	}
	now := s.now().UnixMilli()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO session (token_hash, account_id, created_at, expires_at, last_seen_at,
		 user_agent, ip, csrf_token) VALUES (?,?,?,?,?,?,?,?)`,
		tokenHash, accountID, now, expires.UnixMilli(), now,
		truncate(userAgent, 200), ip, csrf)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	return nil
}

// SessionByHash returns a live session, or ErrNoAccount if there is none.
//
// Expiry is filtered in SQL rather than compared in Go after the read. It is the same
// arithmetic, but doing it here means a row the sweep has not reached is already unusable —
// expiry does not depend on the sweep having run, which is the property that matters when the
// sweep is a goroutine that could have died.
func (s *Store) SessionByHash(ctx context.Context, tokenHash string) (Session, error) {
	var sess Session
	var expires, seen, created int64
	err := s.db.QueryRowContext(ctx,
		`SELECT token_hash, account_id, csrf_token, expires_at, last_seen_at, created_at
		 FROM session WHERE token_hash = ? AND expires_at > ?`,
		tokenHash, s.now().UnixMilli()).
		Scan(&sess.TokenHash, &sess.AccountID, &sess.CSRFToken, &expires, &seen, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNoAccount
	}
	if err != nil {
		return Session{}, fmt.Errorf("read session: %w", err)
	}
	sess.ExpiresAt = time.UnixMilli(expires).UTC()
	sess.LastSeenAt = time.UnixMilli(seen).UTC()
	sess.CreatedAt = time.UnixMilli(created).UTC()
	return sess, nil
}

// TouchSession records activity and slides the idle window.
func (s *Store) TouchSession(ctx context.Context, tokenHash string, expires time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE session SET last_seen_at=?, expires_at=? WHERE token_hash=?`,
		s.now().UnixMilli(), expires.UnixMilli(), tokenHash)
	if err != nil {
		return fmt.Errorf("touch session: %w", err)
	}
	return nil
}

// DeleteSession is sign-out.
func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM session WHERE token_hash = ?`, tokenHash)
	if err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

// DeleteSessionsOf ends every session for one account.
//
// Called when an account is disabled, when its role changes and when its password changes. All
// three are cases where a still-valid cookie would carry authority the database no longer
// grants — the reason sessions are server-side at all.
func (s *Store) DeleteSessionsOf(ctx context.Context, accountID string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM session WHERE account_id = ?`, accountID)
	if err != nil {
		return 0, fmt.Errorf("end sessions of %s: %w", accountID, err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// SweepSessions deletes expired rows and reports how many.
func (s *Store) SweepSessions(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM session WHERE expires_at <= ?`, s.now().UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("sweep sessions: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ---------------------------------------------------------------------------

// scanAccount reads one row. withHash must be true only for the login path.
func scanAccount(row rowScanner, withHash bool) (model.Account, error) {
	var a model.Account
	var source, role string
	var disabled, mustChange, created int64
	var lastLogin sql.NullInt64
	dest := []any{&a.UID, &a.Username, &a.DisplayName, &a.Email, &source, &role,
		&disabled, &mustChange, &lastLogin, &created, &a.Subject}
	if withHash {
		dest = append(dest, &a.PasswordHash)
	}
	if err := row.Scan(dest...); err != nil {
		return model.Account{}, err
	}
	a.Source = model.AccountSource(source)
	a.Role = model.Role(role)
	a.Disabled = disabled != 0
	a.MustChangePassword = mustChange != 0
	a.CreationTimestamp = time.UnixMilli(created).UTC()
	if lastLogin.Valid {
		t := time.UnixMilli(lastLogin.Int64).UTC()
		a.LastLoginAt = &t
	}
	return a, nil
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unique")
}

func mustAffect(res sql.Result, kind, id string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("count affected %s rows: %w", kind, err)
	}
	if n == 0 {
		return fmt.Errorf("no such %s: %s", kind, id)
	}
	return nil
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// OrganisationByName resolves an organisation by its DNS-label name.
//
// Exists for the one organisation whose name is known ahead of time — model.DefaultOrganisation, which
// migration 0007 creates and which the startup seed makes sure exists on a fresh install. Everything else
// is addressed by id, because a name is a thing a person can rename.
func (s *Store) OrganisationByName(ctx context.Context, name string) (model.Organisation, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, display_name, description, created_at
		   FROM organisation WHERE name = ?`, name)
	o, err := scanOrganisation(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Organisation{}, fmt.Errorf("organisation %q: %w", name, ErrNoAccount)
		}
		return model.Organisation{}, fmt.Errorf("get organisation %q: %w", name, err)
	}
	return o, nil
}

// OrganisationByID resolves one organisation by id.
//
// A missing row is
// ErrNoAccount, like every other identity read — and a definition may legitimately point at one,
// since deleting an organisation deliberately does not delete what it owned.
func (s *Store) OrganisationByID(ctx context.Context, id string) (model.Organisation, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, display_name, description, created_at
		   FROM organisation WHERE id = ?`, id)
	o, err := scanOrganisation(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Organisation{}, fmt.Errorf("organisation %s: %w", id, ErrNoAccount)
		}
		return model.Organisation{}, fmt.Errorf("get organisation %s: %w", id, err)
	}
	return o, nil
}

// scanOrganisation reads one organisation row. The column order is the one both queries above use.
func scanOrganisation(row rowScanner) (model.Organisation, error) {
	var o model.Organisation
	var createdAt int64
	if err := row.Scan(&o.UID, &o.Name, &o.DisplayName, &o.Description, &createdAt); err != nil {
		return model.Organisation{}, err
	}
	o.CreationTimestamp = timeFromMillis(createdAt)
	return o, nil
}

// EnsureDefaultOrganisation creates the default organisation if it is missing, and returns it.
//
// Migration 0007 creates it on an install that has data to migrate. This is for the other case: a fresh
// database, where the migration ran against empty tables and created a row nobody needed yet — and for
// the case where somebody deleted it. Idempotent, so it is safe on every start.
//
// The id is *not* the migration's fixed one when this creates the row: a ULID like every other runtime
// id. The fixed id exists so a SQL migration can name it, and nothing needs the two to agree — both
// paths look it up by name.
func (s *Store) EnsureDefaultOrganisation(ctx context.Context) (model.Organisation, error) {
	if o, err := s.OrganisationByName(ctx, model.DefaultOrganisation); err == nil {
		return o, nil
	} else if !errors.Is(err, ErrNoAccount) {
		return model.Organisation{}, err
	}
	return s.CreateOrganisation(ctx, model.Organisation{
		ObjectMeta:  model.ObjectMeta{Name: model.DefaultOrganisation},
		DisplayName: "Default",
		Description: "Where everything lands unless it is assigned elsewhere.",
	})
}

// MaxSessionsPerAccount bounds how many live sessions one account may hold.
//
// SEC-12 was "signing in does not invalidate a pre-existing session, and nothing bounds sessions per
// account". The first half is deliberate and stays: signing in on a phone must not sign you out of a laptop,
// and a product that did that would train people to keep one browser open for ever. The second half is the
// real finding — without a bound, a stolen password produces an unlimited number of sessions that survive the
// password being changed, and a session table nobody can reason about.
//
// Ten is generous for a person and small enough that the oldest falling off is a bound rather than a
// theoretical one. It is a *count* and not a per-device identity, because krow cannot tell one browser from
// another without fingerprinting, which it should not do.
const MaxSessionsPerAccount = 10

// TrimSessions keeps the newest MaxSessionsPerAccount sessions of an account and deletes the rest.
//
// Called after a successful sign-in. Deleting the
// oldest rather than refusing the newest is the choice that matters: refusing would lock somebody out of the
// browser in front of them because of tabs they closed last month, which is a product blaming the user for
// its own bookkeeping.
//
// Expiry is not enough on its own — a 12-hour idle window that keeps being touched never expires — which is
// why this counts rather than waiting for the sweep.
// keep is the session that must survive — the one the caller has just created.
//
// Passed in rather than inferred from the ordering, and that is not belt-and-braces: created_at has
// millisecond resolution, so several sessions can share a timestamp and `ORDER BY created_at DESC` then picks
// an arbitrary subset among the ties. A test caught exactly that, trimming the session the caller was about to
// hand to the browser. Naming it makes the guarantee structural instead of dependent on clock resolution.
func (s *Store) TrimSessions(ctx context.Context, accountID, keep string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		// The kept session is excluded from the subquery as well as from the delete, and the limit is one
		// less because of it. Excluding it from only the delete leaves the cap off by one whenever the kept
		// session is not among the newest by timestamp — which is the tie case this exists for, so it would
		// have been off by one exactly when it mattered.
		`DELETE FROM session
		 WHERE account_id = ? AND token_hash <> ? AND token_hash NOT IN (
		   SELECT token_hash FROM session WHERE account_id = ? AND token_hash <> ?
		   ORDER BY created_at DESC LIMIT ?
		 )`, accountID, keep, accountID, keep, MaxSessionsPerAccount-1)
	if err != nil {
		return 0, fmt.Errorf("trim sessions of %s: %w", accountID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("trim sessions of %s: %w", accountID, err)
	}
	return n, nil
}
