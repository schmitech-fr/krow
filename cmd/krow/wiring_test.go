package main

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"krow/internal/krow/auth"
	"krow/internal/krow/model"
	"krow/internal/krow/store"
	"krow/internal/sqlitex"
	"krow/schema"
)

// Tests for the composition root, which was the least-covered package in the repository at 4%.
//
// Coverage was not the reason to write them. This is where the *recovery* paths live — the admin password
// reset and the default-organisation seed — and both are code that runs once, on a start nobody is watching,
// on an install somebody is locked out of. A bug here is discovered by the person least able to work around
// it, and the reset in particular was verified against a live cluster rather than by a test, which is exactly
// how the UpdateAccount defect hid behind a passing check of a different code path.

func testStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	db, err := sqlitex.Open(ctx, filepath.Join(t.TempDir(), "meta.db"), sqlitex.RoleMeta)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return store.New(db)
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

func admin(t *testing.T, s *store.Store, username, password string) model.Account {
	t.Helper()
	verifier, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.CreateAccount(t.Context(), model.Account{
		Username: username, Source: model.AccountLocal, Role: model.RoleAdmin,
		PasswordHash: verifier, DisplayName: "Administrator",
	})
	if err != nil {
		t.Fatalf("create %s: %v", username, err)
	}
	return a
}

// TestTheResetIsANoOpWithoutTheKey is the property that makes it safe to leave wired in.
//
// It runs on every start. If an empty key did anything at all, every restart would rewrite the administrator's
// password — which is precisely why this is a *separate* key from the bootstrap password rather than making
// that one authoritative: a node drain would otherwise revert a password somebody had just chosen.
func TestTheResetIsANoOpWithoutTheKey(t *testing.T) {
	s := testStore(t)
	admin(t, s, "root", "original-password")

	cfg := config{bootstrapUser: "root"} // resetAdminPassword empty
	if err := resetAdminPassword(t.Context(), cfg, s, quiet()); err != nil {
		t.Fatalf("no-op reset returned an error: %v", err)
	}

	got, err := s.AccountByUsername(t.Context(), "root")
	if err != nil {
		t.Fatal(err)
	}
	if !auth.VerifyPassword(got.PasswordHash, "original-password") {
		t.Error("a start with no reset key changed the password")
	}
	if got.MustChangePassword {
		t.Error("a start with no reset key flagged must-change")
	}
}

// TestAResetReplacesThePasswordAndForcesAChange, and ends every session.
//
// The value came from a Secret and from Helm's release history, so it is a way back in and not a password. All
// three effects matter together: without must-change it becomes a lasting credential, and without ending
// sessions whoever was already signed in stays signed in — which is wrong when the reason for the reset was
// that you do not know who that is.
func TestAResetReplacesThePasswordAndForcesAChange(t *testing.T) {
	s := testStore(t)
	a := admin(t, s, "root", "original-password")
	// A live session, so the third effect can be asserted rather than assumed.
	if err := s.CreateSession(t.Context(), "old-session", a.UID, "csrf",
		time.Now().Add(time.Hour), "curl", "10.0.0.1"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	cfg := config{bootstrapUser: "root", resetAdminPassword: "a-temporary-value"}
	if err := resetAdminPassword(t.Context(), cfg, s, quiet()); err != nil {
		t.Fatalf("reset: %v", err)
	}

	got, err := s.AccountByUsername(t.Context(), "root")
	if err != nil {
		t.Fatal(err)
	}
	if !auth.VerifyPassword(got.PasswordHash, "a-temporary-value") {
		t.Error("the new password does not verify")
	}
	if auth.VerifyPassword(got.PasswordHash, "original-password") {
		t.Error("the old password still verifies")
	}
	if !got.MustChangePassword {
		t.Error("must-change was not set; the value is in a Secret and in Helm's history, so it is a way " +
			"back in rather than a password")
	}
	if _, err := s.SessionByHash(t.Context(), "old-session"); err == nil {
		t.Error("a session survived the reset; whoever was already signed in stays signed in, which is " +
			"wrong when the reason for the reset is that you do not know who that is")
	}
}

// TestAResetRefusesAnAccountThatIsNotAnAdministrator.
//
// This path exists to restore administrative access, not to change anybody's password from outside the
// product. Without the check, a misspelled --bootstrap-admin pointing at an ordinary account would hand
// somebody a password they did not choose, silently, at startup.
func TestAResetRefusesAnAccountThatIsNotAnAdministrator(t *testing.T) {
	s := testStore(t)
	verifier, err := auth.HashPassword("theirs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateAccount(t.Context(), model.Account{
		Username: "alice", Source: model.AccountLocal, Role: model.RoleAuthor, PasswordHash: verifier,
	}); err != nil {
		t.Fatal(err)
	}

	cfg := config{bootstrapUser: "alice", resetAdminPassword: "not-yours"}
	err = resetAdminPassword(t.Context(), cfg, s, quiet())
	if err == nil {
		t.Fatal("a reset of a non-administrator was allowed")
	}
	if !strings.Contains(err.Error(), "administrator") {
		t.Errorf("the refusal does not say why: %v", err)
	}

	// And it changed nothing.
	got, err := s.AccountByUsername(t.Context(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if !auth.VerifyPassword(got.PasswordHash, "theirs") {
		t.Error("a refused reset changed the password anyway")
	}
}

// TestAResetOfAMissingAccountIsFatalRatherThanSilent.
//
// An operator who set the key is locked out and waiting for the pod to come back. Carrying on quietly would
// leave them re-reading a log for a line that never arrives, so this fails the start and names the flag to
// check.
func TestAResetOfAMissingAccountIsFatalRatherThanSilent(t *testing.T) {
	s := testStore(t)
	cfg := config{bootstrapUser: "nobody", resetAdminPassword: "x"}
	err := resetAdminPassword(t.Context(), cfg, s, quiet())
	if err == nil {
		t.Fatal("a reset for an account that does not exist succeeded")
	}
	if !strings.Contains(err.Error(), "bootstrap-admin") {
		t.Errorf("the error does not name the flag to check: %v", err)
	}
}

// TestSeedingTheDefaultOrganisationIsIdempotentAndAddsAdministrators.
//
// It runs on every start, so twice must be free. Administrators are added and nobody else is: an author who
// belongs to one organisation must not silently gain sight of another, and that asymmetry is the whole content
// of the segregation. For an admin it changes nothing about what they can *read* — their scope is unrestricted
// — it is about the ownership picker, which offers what you are a member of.
func TestSeedingTheDefaultOrganisationIsIdempotentAndAddsAdministrators(t *testing.T) {
	s := testStore(t)
	root := admin(t, s, "root", "password-1234")
	verifier, err := auth.HashPassword("password-1234")
	if err != nil {
		t.Fatal(err)
	}
	author, err := s.CreateAccount(t.Context(), model.Account{
		Username: "alice", Source: model.AccountLocal, Role: model.RoleAuthor, PasswordHash: verifier,
	})
	if err != nil {
		t.Fatal(err)
	}

	for i := range 2 {
		if err := seedDefaultOrganisation(t.Context(), s, quiet()); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}

	org, err := s.OrganisationByName(t.Context(), model.DefaultOrganisation)
	if err != nil {
		t.Fatalf("default organisation: %v", err)
	}
	orgs, err := s.ListOrganisations(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(orgs) != 1 {
		t.Errorf("organisations = %d after seeding twice, want 1", len(orgs))
	}

	rootMemberships, err := s.MembershipsOf(t.Context(), root.UID)
	if err != nil {
		t.Fatal(err)
	}
	if rootMemberships[org.UID] != model.RoleAdmin {
		t.Errorf("the administrator's role in the default organisation = %q, want admin",
			rootMemberships[org.UID])
	}

	// Migration 0007 makes every *pre-existing* account a member, and these accounts were created after it
	// ran — so the author is the case that proves the seed itself is selective rather than the migration.
	authorMemberships, err := s.MembershipsOf(t.Context(), author.UID)
	if err != nil {
		t.Fatal(err)
	}
	if _, joined := authorMemberships[org.UID]; joined {
		t.Error("the seed added a non-administrator to the default organisation; only admins are added, " +
			"because membership is what grants sight of an organisation's work")
	}
}

// TestSplitCommaListDropsBlanks: a values file with a trailing comma or a blank list item would otherwise
// produce a reference to a Secret called "" or a registry host that is one space.
func TestSplitCommaListDropsBlanks(t *testing.T) {
	got := splitCommaList(" a , ,b,, c ")
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %v, want %v", got, want)
			break
		}
	}
	if n := len(splitCommaList("   ")); n != 0 {
		t.Errorf("a blank list produced %d entries", n)
	}
}

// TestEveryConfigFieldIsActuallyRead — every field of `config` is written by something in this
// package, so none is a knob that exists only in the struct.
//
// Written for a real one. `oidcClientSecret` was declared, documented as "environment only" and
// passed to oidc.Discover, and nothing ever assigned it: there is deliberately no flag, and the
// environment read next to KROW_GITHUB_TOKEN was simply missing. Every instance with SSO
// configured died at startup on "client secret ... required" while the operator had set it — the
// binary was not reading it. Nothing else could catch this: the field compiled, the chart injected
// the variable, and the failure only appears with --oidc-issuer set, which no test start uses.
//
// The check is by inspection of the source rather than by starting the binary, because flag
// registration happens inline in run() and this is exactly the class of bug where a mock
// configuration would have been written with the same gap.
func TestEveryConfigFieldIsActuallyRead(t *testing.T) {
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	declared := map[string]token.Pos{}
	written := map[string]bool{}
	for _, name := range sources {
		if strings.HasSuffix(name, "_test.go") {
			continue // a test may build a config by literal; that is not the binary reading it
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.TypeSpec:
				st, ok := node.Type.(*ast.StructType)
				if !ok || node.Name.Name != "config" {
					return true
				}
				for _, f := range st.Fields.List {
					for _, id := range f.Names {
						declared[id.Name] = id.Pos()
					}
				}
			case *ast.AssignStmt:
				// cfg.field = ..., and c.field = ... in applyDevDefaults.
				for _, lhs := range node.Lhs {
					if sel, ok := lhs.(*ast.SelectorExpr); ok {
						written[sel.Sel.Name] = true
					}
				}
			case *ast.UnaryExpr:
				// &cfg.field, which is how every flag.XVar writes one.
				if node.Op != token.AND {
					return true
				}
				if sel, ok := node.X.(*ast.SelectorExpr); ok {
					written[sel.Sel.Name] = true
				}
			}
			return true
		})
	}

	if len(declared) == 0 {
		t.Fatal("found no fields on config; the test no longer inspects what it thinks it does")
	}
	for field, pos := range declared {
		if !written[field] {
			t.Errorf("config.%s (%s) is never assigned: no flag, no environment read. It is either "+
				"dead, or — as oidcClientSecret was — wired through to a component that fails "+
				"because the value never arrives", field, fset.Position(pos))
		}
	}
}

// TestTheCRDOrganisationResolvesToAnIdOrRefusesTheStart.
//
// --crd-organisation takes a *name*, because that is what an operator has in front of them in a values
// file, and the column holds an id. So the resolution is where this can go wrong, in two ways that both
// end with definitions from git belonging to nobody:
//
//   - the default resolving to something other than the row the rest of the product uses, which would
//     put CR-managed jobs in a second organisation nobody is a member of;
//   - a name that does not exist being accepted, which is the shape the old code had by omission — the
//     reconciler stamped "" and every CR-managed definition was invisible to every non-administrator.
//
// The second is refused at startup rather than logged, because that is the only moment somebody is
// looking: an instance that carried on would compile ten definitions a day into a hole, and the
// Definitions screen showing nothing looks identical to an instance compiling nothing at all.
func TestTheCRDOrganisationResolvesToAnIdOrRefusesTheStart(t *testing.T) {
	s := testStore(t)
	def, err := s.EnsureDefaultOrganisation(t.Context())
	if err != nil {
		t.Fatalf("ensure the default organisation: %v", err)
	}

	// The flag's own default, and the empty string an older values file renders, both mean "the default
	// organisation" — and mean it without a query, so the common case cannot fail.
	for _, name := range []string{model.DefaultOrganisation, ""} {
		got, err := crdOwner(t.Context(), config{crdOrganisation: name}, s, def)
		if err != nil {
			t.Fatalf("crdOwner(%q): %v", name, err)
		}
		if got != def.UID {
			t.Errorf("crdOwner(%q) = %q, want the default organisation's id %q", name, got, def.UID)
		}
	}

	// A real one is resolved to its id, never left as the name: a name in organisation_id is a row no
	// scope admits, which is the same invisibility by a different route.
	other, err := s.CreateOrganisation(t.Context(), model.Organisation{
		ObjectMeta: model.ObjectMeta{Name: "platform"}, DisplayName: "Platform",
	})
	if err != nil {
		t.Fatalf("create organisation: %v", err)
	}
	got, err := crdOwner(t.Context(), config{crdOrganisation: "platform"}, s, def)
	if err != nil {
		t.Fatalf("crdOwner(platform): %v", err)
	}
	if got != other.UID {
		t.Errorf("crdOwner(platform) = %q, want %q", got, other.UID)
	}

	// And a typo fails the start, naming the flag and the fix.
	_, err = crdOwner(t.Context(), config{crdOrganisation: "platfrom"}, s, def)
	if err == nil {
		t.Fatal("an unknown organisation was accepted; every definition from git would belong to nobody")
	}
	for _, want := range []string{"--crd-organisation", "platfrom", "Organisations screen"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not mention %q: %v", want, err)
		}
	}
}
