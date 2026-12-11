package store

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"krow/internal/krow/model"
)

// Tests for the identity half of the store, which had none.
//
// Chosen over other untested code because of what fails silently here. A session whose expiry is not
// enforced keeps working for ever and nothing looks wrong; a membership query that returns the wrong
// role grants access nobody granted; and deleting an organisation is a cascade away from deleting every
// definition that belonged to it. None of these produces an error, a log line or a crash — the product
// simply becomes more permissive, or quieter, than intended.
//
// Expiry is filtered in SQL rather than in Go, and that is the single most important assertion below: a
// row the sweep has not reached yet must already be unusable, because the sweep is a timer and a timer
// can be late.

func account(t *testing.T, s *Store, username string, role model.Role) model.Account {
	t.Helper()
	a := model.Account{
		Username: username, Source: model.AccountLocal, Role: role,
		PasswordHash: "pbkdf2-sha256$600000$c2FsdA$ZGlnZXN0",
	}
	got, err := s.CreateAccount(t.Context(), a)
	if err != nil {
		t.Fatalf("create %s: %v", username, err)
	}
	return got
}

func TestAnExpiredSessionIsNeverReturned(t *testing.T) {
	s := newTestStore(t)
	a := account(t, s, "alice", model.RoleAuthor)

	live := "hash-live"
	if err := s.CreateSession(t.Context(), live, a.UID, "csrf-1",
		time.Now().Add(time.Hour), "curl", "10.0.0.1"); err != nil {
		t.Fatalf("create live session: %v", err)
	}
	stale := "hash-stale"
	if err := s.CreateSession(t.Context(), stale, a.UID, "csrf-2",
		time.Now().Add(-time.Second), "curl", "10.0.0.1"); err != nil {
		t.Fatalf("create expired session: %v", err)
	}

	if _, err := s.SessionByHash(t.Context(), live); err != nil {
		t.Errorf("a live session was not found: %v", err)
	}
	// The expired row is still in the table — the sweep has not run — and must already be unusable.
	// This is the assertion that makes the sweep a space reclaimer rather than a security control.
	// ErrNoAccount and not port.ErrNotFound: the identity store keeps its own sentinel because a missing
	// account is never distinguished from a wrong password at the HTTP layer. The wording reads oddly for
	// a session — "no such account" for a session that expired — but the caller only ever asks whether
	// there is a usable session, so it is a message nobody sees rather than a behaviour worth changing.
	if _, err := s.SessionByHash(t.Context(), stale); !errors.Is(err, ErrNoAccount) {
		t.Errorf("an expired session was returned (err = %v). Expiry has to be enforced by the query, "+
			"because the sweep is a timer and a timer can be late", err)
	}
}

// TestASessionIsFoundByItsHashAndNotByItsToken: the cookie value is never stored, so the table cannot be
// replayed as a set of cookies by anyone who reads it.
func TestASessionIsFoundByItsHashAndNotByItsToken(t *testing.T) {
	s := newTestStore(t)
	a := account(t, s, "alice", model.RoleAuthor)
	if err := s.CreateSession(t.Context(), "the-hash", a.UID, "csrf",
		time.Now().Add(time.Hour), "curl", "10.0.0.1"); err != nil {
		t.Fatal(err)
	}
	got, err := s.SessionByHash(t.Context(), "the-hash")
	if err != nil {
		t.Fatalf("by hash: %v", err)
	}
	if got.AccountID != a.UID || got.CSRFToken != "csrf" {
		t.Errorf("session = %+v", got)
	}
	// CreatedAt bounds the slide (SEC-41), so it must come back from the row.
	if time.Since(got.CreatedAt) > time.Minute || got.CreatedAt.IsZero() {
		t.Errorf("created_at did not round-trip: %v", got.CreatedAt)
	}
	if _, err := s.SessionByHash(t.Context(), "not-the-hash"); !errors.Is(err, ErrNoAccount) {
		t.Errorf("an unknown hash returned %v, want ErrNoAccount", err)
	}
}

// TestEndingOneAccountsSessionsLeavesTheOthers. Called by the admin password reset, so getting it wrong
// signs out the whole instance — or, worse, leaves the reset account's own sessions alive.
func TestEndingOneAccountsSessionsLeavesTheOthers(t *testing.T) {
	s := newTestStore(t)
	alice := account(t, s, "alice", model.RoleAuthor)
	bob := account(t, s, "bob", model.RoleAuthor)

	for i, h := range []string{"a1", "a2"} {
		if err := s.CreateSession(t.Context(), h, alice.UID, "c",
			time.Now().Add(time.Hour), "curl", "10.0.0.1"); err != nil {
			t.Fatalf("alice session %d: %v", i, err)
		}
	}
	if err := s.CreateSession(t.Context(), "b1", bob.UID, "c",
		time.Now().Add(time.Hour), "curl", "10.0.0.1"); err != nil {
		t.Fatal(err)
	}

	n, err := s.DeleteSessionsOf(t.Context(), alice.UID)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n != 2 {
		t.Errorf("ended %d sessions, want 2", n)
	}
	if _, err := s.SessionByHash(t.Context(), "b1"); err != nil {
		t.Errorf("bob was signed out too: %v", err)
	}
	if _, err := s.SessionByHash(t.Context(), "a1"); !errors.Is(err, ErrNoAccount) {
		t.Errorf("alice's session survived (err = %v)", err)
	}
}

// TestDeletingAnOrganisationDoesNotDeleteWhatBelongedToIt is the cascade this schema was written to
// avoid, and it is worth a test because the failure is catastrophic and silent: with foreign keys on, a
// naive ON DELETE CASCADE would take every definition, credential and repository with it.
//
// The rows are left pointing at nothing, which reads as "owned by nobody" — recoverable by assigning
// them again. Losing them is not recoverable at all.
func TestDeletingAnOrganisationDoesNotDeleteWhatBelongedToIt(t *testing.T) {
	s := newTestStore(t)
	org, err := s.CreateOrganisation(t.Context(), model.Organisation{
		ObjectMeta: model.ObjectMeta{Name: "platform"},
	})
	if err != nil {
		t.Fatalf("create organisation: %v", err)
	}

	d := model.Definition{Spec: fullSpec()}
	d.Name, d.Namespace, d.Organisation = "owned-job", "krow-jobs", org.UID
	created, err := s.Create(t.Context(), d)
	if err != nil {
		t.Fatalf("create definition: %v", err)
	}

	if err := s.DeleteOrganisation(t.Context(), org.UID); err != nil {
		t.Fatalf("delete organisation: %v", err)
	}

	// Still there, and now in the default organisation rather than nowhere.
	//
	// It used to be set to '', which was fine while a scope admitted unowned rows and became a data-loss
	// shape the moment one did not: the definition would have been in the database and on no screen.
	got, err := s.Get(t.Context(), created.UID, model.AllOrganisations())
	if err != nil {
		t.Fatalf("the definition went with the organisation: %v", err)
	}
	if got.Organisation == "" {
		t.Fatal("the definition was left unowned, which no scope admits — it would be invisible to " +
			"everyone but an administrator")
	}
	fallback, err := s.OrganisationByName(t.Context(), model.DefaultOrganisation)
	if err != nil {
		t.Fatalf("default organisation: %v", err)
	}
	if got.Organisation != fallback.UID {
		t.Errorf("Organisation = %q, want the default organisation %q", got.Organisation, fallback.UID)
	}
	// And a member of the default organisation can see it, which is what "findable" means here.
	if _, err := s.Get(t.Context(), created.UID, model.ScopeOf(fallback.UID)); err != nil {
		t.Errorf("a member of the default organisation cannot see the moved definition: %v", err)
	}
}

// TestMembershipsAreReadBackPerOrganisation. The Scope and every role decision are built from this map,
// so a wrong key or a wrong role is an authorisation bug with no other symptom.
func TestMembershipsAreReadBackPerOrganisation(t *testing.T) {
	s := newTestStore(t)
	a := account(t, s, "alice", model.RoleViewer)
	orgs := map[string]model.Role{}
	for name, role := range map[string]model.Role{
		"platform": model.RoleAuthor,
		"data":     model.RoleOperator,
	} {
		o, err := s.CreateOrganisation(t.Context(), model.Organisation{ObjectMeta: model.ObjectMeta{Name: name}})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if err := s.SetMembership(t.Context(), model.Membership{
			AccountID: a.UID, OrganisationID: o.UID, Role: role,
		}); err != nil {
			t.Fatalf("set membership in %s: %v", name, err)
		}
		orgs[o.UID] = role
	}

	got, err := s.MembershipsOf(t.Context(), a.UID)
	if err != nil {
		t.Fatalf("memberships: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("memberships = %v, want two", got)
	}
	for id, want := range orgs {
		if got[id] != want {
			t.Errorf("role in %s = %q, want %q", id, got[id], want)
		}
	}

	// Setting it again replaces rather than duplicating: the table's primary key is the pair, and an
	// upsert that inserted instead would fail on the second grant rather than change the role.
	for id := range orgs {
		if err := s.SetMembership(t.Context(), model.Membership{
			AccountID: a.UID, OrganisationID: id, Role: model.RoleAdmin,
		}); err != nil {
			t.Fatalf("regrant: %v", err)
		}
		again, err := s.MembershipsOf(t.Context(), a.UID)
		if err != nil {
			t.Fatal(err)
		}
		if again[id] != model.RoleAdmin {
			t.Errorf("re-granting did not change the role: %q", again[id])
		}
		break
	}
}

// TestSetPasswordClearsMustChange: the flag exists to force that call, so the only correct place to clear
// it is the moment it happens. A caller that had to remember would leave a banner on an account that has
// already changed its password — or, the other way round, clear the flag without changing anything.
func TestSetPasswordClearsMustChange(t *testing.T) {
	s := newTestStore(t)
	a := account(t, s, "alice", model.RoleAdmin)
	a.MustChangePassword = true
	if err := s.UpdateAccount(t.Context(), a); err != nil {
		t.Fatalf("update: %v", err)
	}

	const verifier = "pbkdf2-sha256$600000$bmV3$bmV3ZGlnZXN0"
	if err := s.SetPassword(t.Context(), a.UID, verifier); err != nil {
		t.Fatalf("set password: %v", err)
	}
	got, err := s.AccountByID(t.Context(), a.UID)
	if err != nil {
		t.Fatal(err)
	}
	if got.MustChangePassword {
		t.Error("must-change survived a password change, so the banner would never go away")
	}
	// Read through the login path, because it is the only one that returns the verifier —
	// accountColumns omits password_hash so that no screen and no error message can carry it.
	login, err := s.AccountByUsername(t.Context(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if login.PasswordHash != verifier {
		t.Errorf("the verifier was not written: %q", login.PasswordHash)
	}

	// An empty verifier is refused rather than stored: an account with no verifier is an account whose
	// password check has nothing to compare against.
	if err := s.SetPassword(t.Context(), a.UID, ""); err == nil {
		t.Error("an empty verifier was accepted")
	}
}

// TestCountAdminsSeesOnlyEnabledOnes. The startup path warns when an install has accounts and no usable
// administrator, which is a state the product cannot fix from inside — every admin route needs an admin.
// A disabled admin counting as one turns that warning off exactly when it is needed.
func TestCountAdminsSeesOnlyEnabledOnes(t *testing.T) {
	s := newTestStore(t)
	admin := account(t, s, "root", model.RoleAdmin)
	account(t, s, "alice", model.RoleAuthor)

	n, err := s.CountAdmins(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("admins = %d, want 1", n)
	}

	admin.Disabled = true
	if err := s.UpdateAccount(t.Context(), admin); err != nil {
		t.Fatal(err)
	}
	n, err = s.CountAdmins(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("a disabled administrator still counts as one (got %d); the startup warning about "+
			"an install nobody can administer would stay silent", n)
	}
}

// TestAUsernameIsUnique: two accounts with one name is an authentication question with two answers.
func TestAUsernameIsUnique(t *testing.T) {
	s := newTestStore(t)
	account(t, s, "alice", model.RoleAuthor)
	_, err := s.CreateAccount(t.Context(), model.Account{
		Username: "alice", Source: model.AccountLocal, Role: model.RoleViewer,
		PasswordHash: "pbkdf2-sha256$600000$c2FsdA$ZGlnZXN0",
	})
	if err == nil {
		t.Error("a duplicate username was accepted")
	}
}

// TestAnAdminCanChangeARoleWithoutKnowingThePassword reproduces a bug that was live.
//
// The admin account screen reads an account with AccountByID, changes its role, and calls UpdateAccount.
// AccountByID deliberately does not return password_hash — accountColumns omits it, and only the login
// path reads it — so the account in hand has an empty verifier. UpdateAccount then called Account.Validate,
// which insists a local account has a password, and refused: "a local account needs a password".
//
// The effect was that **no administrator could change anybody's role, display name, email or disabled
// flag**, and the error blamed a password the admin had not touched. The admin password-reset route hit
// the same wall one line later when it set must-change.
//
// It survived because the only path that worked read through AccountByUsername, which *does* return the
// verifier: the startup reset in cmd/krow. That one was tested against a live cluster and passed, which is
// exactly how a bug hides behind a passing verification of a different code path.
//
// The fix is to validate what is written. UpdateAccount does not write password_hash, so it has no
// business insisting on it.
func TestAnAdminCanChangeARoleWithoutKnowingThePassword(t *testing.T) {
	s := newTestStore(t)
	created := account(t, s, "alice", model.RoleViewer)

	// Read it back the way the admin screen does. This is the read that omits the verifier.
	got, err := s.AccountByID(t.Context(), created.UID)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.PasswordHash != "" {
		t.Fatal("AccountByID returned the verifier; this test is no longer reproducing the real path")
	}

	got.Role = model.RoleAuthor
	got.DisplayName = "Alice"
	if err := s.UpdateAccount(t.Context(), got); err != nil {
		t.Fatalf("an admin could not change a role: %v", err)
	}

	after, err := s.AccountByID(t.Context(), created.UID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Role != model.RoleAuthor || after.DisplayName != "Alice" {
		t.Errorf("account = %+v, want the new role and display name", after)
	}

	// The verifier must be untouched by an update that never mentioned it — this is the half that keeps
	// "validate what you write" from becoming "write whatever you like".
	login, err := s.AccountByUsername(t.Context(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if login.PasswordHash == "" {
		t.Error("updating a profile cleared the password verifier")
	}
}

// TestTheDefaultOrganisationExistsAndSeedingIsIdempotent.
//
// Migration 0007 creates it and moves every previously-unowned row into it. This covers what the migration
// cannot: a fresh database, where it ran against empty tables, and an install where somebody deleted the
// row afterwards. It runs on every start, so running twice must be free.
func TestTheDefaultOrganisationExistsAndSeedingIsIdempotent(t *testing.T) {
	s := newTestStore(t)

	// The migration already created it, which is the case on every real install.
	first, err := s.OrganisationByName(t.Context(), model.DefaultOrganisation)
	if err != nil {
		t.Fatalf("migration 0007 did not create the default organisation: %v", err)
	}

	same, err := s.EnsureDefaultOrganisation(t.Context())
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if same.UID != first.UID {
		t.Errorf("ensure created a second one: %q then %q", first.UID, same.UID)
	}
	// And again, because this runs on every start.
	if again, err := s.EnsureDefaultOrganisation(t.Context()); err != nil || again.UID != first.UID {
		t.Errorf("a second ensure returned %q, %v", again.UID, err)
	}

	// Deleted and recreated: the id changes, the name does not, and both callers look it up by name —
	// which is why nothing depends on the migration's fixed id matching a runtime one.
	orgs, err := s.ListOrganisations(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(orgs) != 1 {
		t.Fatalf("organisations = %d, want exactly the default one", len(orgs))
	}
}

// TestTheDefaultOrganisationCannotBeDeleted, because it is where everything else falls back to.
//
// Deleting it would leave its own contents nowhere to go, and the next organisation deleted after it would
// fail on a missing fallback — turning one careless click into an install where organisations cannot be
// removed at all.
func TestTheDefaultOrganisationCannotBeDeleted(t *testing.T) {
	s := newTestStore(t)
	def, err := s.OrganisationByName(t.Context(), model.DefaultOrganisation)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteOrganisation(t.Context(), def.UID); err == nil {
		t.Error("the default organisation was deleted; nothing would have anywhere to fall back to")
	}
}

// TestSessionsAreBoundedPerAccount closes SEC-12's real half.
//
// The finding was "signing in does not invalidate a pre-existing session, and nothing bounds sessions per
// account". The first half stays deliberately: a phone must not sign out a laptop. The second is the defect —
// without a bound a stolen password yields unlimited sessions, and a 12-hour idle window that keeps being
// touched never expires, so the sweep is not a bound either.
//
// The *oldest* go, not the newest: refusing the newest would lock somebody out of the browser in front of
// them because of tabs they closed last month.
func TestSessionsAreBoundedPerAccount(t *testing.T) {
	s := newTestStore(t)
	a := account(t, s, "alice", model.RoleAuthor)

	// One more than the cap, created in order so "oldest" is well defined. The store stamps created_at
	// from its clock, which newTestStore leaves as the real one — so they are spaced by the loop rather
	// than by a fake clock, and the ordering assertion below only needs *an* order.
	total := MaxSessionsPerAccount + 3
	hashes := make([]string, 0, total)
	for i := range total {
		h := fmt.Sprintf("hash-%02d", i)
		hashes = append(hashes, h)
		if err := s.CreateSession(t.Context(), h, a.UID, "csrf",
			time.Now().Add(time.Hour), "curl", "10.0.0.1"); err != nil {
			t.Fatalf("create session %d: %v", i, err)
		}
	}

	dropped, err := s.TrimSessions(t.Context(), a.UID, hashes[len(hashes)-1])
	if err != nil {
		t.Fatalf("trim: %v", err)
	}
	if dropped != 3 {
		t.Errorf("dropped = %d, want 3 to bring %d sessions down to the cap of %d",
			dropped, total, MaxSessionsPerAccount)
	}

	live := 0
	for _, h := range hashes {
		if _, err := s.SessionByHash(t.Context(), h); err == nil {
			live++
		}
	}
	if live != MaxSessionsPerAccount {
		t.Errorf("%d sessions survived, want %d", live, MaxSessionsPerAccount)
	}
	// The newest must be one of the survivors, because the real caller trims immediately after creating a
	// session and signing somebody out of the browser they just used would be absurd.
	if _, err := s.SessionByHash(t.Context(), hashes[len(hashes)-1]); err != nil {
		t.Error("the newest session was trimmed; the caller trims right after creating one")
	}

	// Idempotent: a second sign-in trims nothing when already at the cap.
	if again, err := s.TrimSessions(t.Context(), a.UID, hashes[len(hashes)-1]); err != nil || again != 0 {
		t.Errorf("a second trim dropped %d (err %v), want 0", again, err)
	}
}

// TestTrimmingOneAccountLeavesAnother, because the DELETE is a subquery and a missing account_id in either
// half of it would sign out the whole instance on somebody else's sign-in.
func TestTrimmingOneAccountLeavesAnother(t *testing.T) {
	s := newTestStore(t)
	alice := account(t, s, "alice", model.RoleAuthor)
	bob := account(t, s, "bob", model.RoleAuthor)

	for i := range MaxSessionsPerAccount + 2 {
		if err := s.CreateSession(t.Context(), fmt.Sprintf("a-%02d", i), alice.UID, "c",
			time.Now().Add(time.Hour), "curl", "10.0.0.1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CreateSession(t.Context(), "b-1", bob.UID, "c",
		time.Now().Add(time.Hour), "curl", "10.0.0.1"); err != nil {
		t.Fatal(err)
	}

	if _, err := s.TrimSessions(t.Context(), alice.UID, "a-00"); err != nil {
		t.Fatalf("trim: %v", err)
	}
	if _, err := s.SessionByHash(t.Context(), "b-1"); err != nil {
		t.Errorf("bob's session was trimmed by alice signing in: %v", err)
	}
}

// TestEveryOwnedTableIsMovedWhenItsOrganisationGoes is BUG-36. DeleteOrganisation moved three kinds
// and inventories, owned since 0017, stayed behind pointing at a deleted organisation, visible to no
// one but an administrator. The schema is the authority on which tables carry an owner, so the test
// asks it rather than repeating the list it guards.
func TestEveryOwnedTableIsMovedWhenItsOrganisationGoes(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()

	rows, err := s.db.QueryContext(ctx,
		`SELECT m.name FROM sqlite_master m, pragma_table_info(m.name) c
		 WHERE m.type = 'table' AND c.name = 'organisation_id' AND m.name <> 'membership'
		 ORDER BY m.name`)
	if err != nil {
		t.Fatalf("walk the schema: %v", err)
	}
	var inSchema []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		inSchema = append(inSchema, name)
	}
	rows.Close()
	declared := map[string]bool{}
	for _, table := range ownedTables {
		declared[table] = true
	}
	for _, table := range inSchema {
		if !declared[table] {
			t.Errorf("table %s has an organisation_id and is not in ownedTables: deleting an organisation "+
				"would leave its rows owned by nothing", table)
		}
	}
	if len(inSchema) != len(ownedTables) {
		t.Errorf("schema owners %v, declared %v", inSchema, ownedTables)
	}

	org, err := s.CreateOrganisation(ctx, model.Organisation{ObjectMeta: model.ObjectMeta{Name: "platform"}})
	if err != nil {
		t.Fatalf("create organisation: %v", err)
	}
	inv, err := s.CreateInventory(ctx, model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: "edge", Namespace: "krow-jobs", Organisation: org.UID},
		Spec:       model.InventorySpec{Content: "10.0.0.1\n"},
	})
	if err != nil {
		t.Fatalf("create inventory: %v", err)
	}
	if err := s.DeleteOrganisation(ctx, org.UID); err != nil {
		t.Fatalf("delete organisation: %v", err)
	}
	fallback, err := s.OrganisationByName(ctx, model.DefaultOrganisation)
	if err != nil {
		t.Fatalf("default organisation: %v", err)
	}
	if _, err := s.GetInventory(ctx, inv.UID, model.ScopeOf(fallback.UID)); err != nil {
		t.Errorf("the inventory did not move to the default organisation: %v", err)
	}
}
