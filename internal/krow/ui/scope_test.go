package ui

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"krow/internal/archive"
	"krow/internal/krow/model"
	"krow/internal/krow/store"
	"krow/internal/sqlitex"
	"krow/schema"
)

// Tests for the request-to-visibility mapping, which is the least-covered security-relevant code in the
// package.
//
// Every function here answers "what may this request see", and every one of them fails *open* if it is wrong:
// the screen renders, nothing errors, and somebody reads another organisation's work. That is the failure mode
// worth spending tests on — the alternative, an empty screen, gets reported on the first day.
//
// The archive filter is the sharpest of them. A job can print its own mounted credential and krow archives
// what a job prints, so an unrestricted archive read is a way to obtain a secret from an organisation whose
// library you cannot even list.

// A real store, because Server.Defs is a concrete *store.Store rather than an interface — so the restricted
// path cannot be exercised with a fake. Building one is a few lines and makes the test better than a stub
// would have: the SQL filter is what is actually under test.
func scopedStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := sqlitex.Open(context.Background(), filepath.Join(t.TempDir(), "meta.db"), sqlitex.RoleMeta)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := sqlitex.Migrate(context.Background(), db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return store.New(db)
}

// requestAs builds a request carrying a principal, and a Server whose identity store is non-nil so that
// s.scope does not take the authentication-disabled shortcut.
func requestAs(t *testing.T, p *model.Principal) (*Server, *http.Request) {
	t.Helper()
	s := &Server{Logger: slog.New(slog.DiscardHandler), Identity: stubIdentity{}}
	r := httptest.NewRequest(http.MethodGet, "/executions", nil)
	return s, r.WithContext(withPrincipal(r.Context(), p))
}

func member(org string) *model.Principal {
	return &model.Principal{
		Account:  model.Account{ObjectMeta: model.ObjectMeta{UID: "1"}, Role: model.RoleViewer},
		OrgRoles: map[string]model.Role{org: model.RoleViewer},
	}
}

func administrator() *model.Principal {
	return &model.Principal{Account: model.Account{ObjectMeta: model.ObjectMeta{UID: "2"}, Role: model.RoleAdmin}}
}

// TestWithAuthenticationDisabledEverythingIsVisible, and this is the case that would fail *closed* and be
// noticed instantly — which is exactly why it needs pinning rather than trusting.
//
// Guard passes every request through when there is no identity store, so there is no principal to derive a
// scope from. Deriving one anyway gives model.ScopeFor(nil), which admits nothing, and the whole product goes
// blank in its default configuration.
func TestWithAuthenticationDisabledEverythingIsVisible(t *testing.T) {
	s := &Server{Logger: slog.New(slog.DiscardHandler)} // Identity nil
	r := httptest.NewRequest(http.MethodGet, "/executions", nil)

	if !s.scope(r).Unrestricted() {
		t.Fatal("with authentication disabled the scope must filter nothing; otherwise the default " +
			"configuration shows an empty product")
	}
	q, err := s.visibleSources(r, archive.ExecutionQuery{})
	if err != nil {
		t.Fatalf("visibleSources: %v", err)
	}
	if q.RestrictToSourceKeys {
		t.Error("an unrestricted scope still restricted the archive query")
	}
}

// TestAnAdministratorReadsTheWholeArchive.
//
// Not a convenience: the archive outlives its definitions, so restricting an admin to the definitions that
// still exist would hide every run of a deleted job from the only person who can investigate one.
func TestAnAdministratorReadsTheWholeArchive(t *testing.T) {
	s, r := requestAs(t, administrator())
	s.Defs = nil // never consulted for an admin, which is the point

	q, err := s.visibleSources(r, archive.ExecutionQuery{Limit: 50})
	if err != nil {
		t.Fatalf("visibleSources: %v", err)
	}
	if q.RestrictToSourceKeys {
		t.Error("an administrator's archive query was restricted")
	}
	if q.Limit != 50 {
		t.Errorf("the query was otherwise altered: %+v", q)
	}
}

// TestAMemberSeesOnlyTheirOwnRuns, and the restriction is set even when the list is empty.
//
// That last part is the one that matters. A reader entitled to no definitions must see no runs, and leaving the
// restriction off in that case returns the entire archive to precisely the person entitled to none of it —
// which is the inversion RestrictToSourceKeys exists as a separate field to prevent.
func TestAMemberSeesOnlyTheirOwnRuns(t *testing.T) {
	st := scopedStore(t)
	mine := model.Definition{Spec: minimalSpec()}
	mine.Name, mine.Namespace, mine.Organisation = "mine", "krow-jobs", "org-a"
	created, err := st.Create(t.Context(), mine)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	theirs := model.Definition{Spec: minimalSpec()}
	theirs.Name, theirs.Namespace, theirs.Organisation = "theirs", "krow-jobs", "org-b"
	if _, err := st.Create(t.Context(), theirs); err != nil {
		t.Fatalf("create: %v", err)
	}

	s, r := requestAs(t, member("org-a"))
	s.Defs = st

	q, err := s.visibleSources(r, archive.ExecutionQuery{Limit: 50})
	if err != nil {
		t.Fatalf("visibleSources: %v", err)
	}
	if !q.RestrictToSourceKeys {
		t.Fatal("a member's archive query was not restricted")
	}
	if len(q.SourceKeys) != 1 || q.SourceKeys[0] != created.UID {
		t.Errorf("source keys = %v, want only the member's own definition", q.SourceKeys)
	}

	// A member of an organisation that owns nothing: restricted to an empty set, which must mean "no runs"
	// and not "every run".
	none, nr := requestAs(t, member("org-z"))
	none.Defs = st
	q, err = none.visibleSources(nr, archive.ExecutionQuery{Limit: 50})
	if err != nil {
		t.Fatalf("visibleSources: %v", err)
	}
	if !q.RestrictToSourceKeys {
		t.Error("a member entitled to nothing got an unrestricted archive query, which returns everything")
	}
	if len(q.SourceKeys) != 0 {
		t.Errorf("source keys = %v, want none", q.SourceKeys)
	}
}

// TestMayReadExecutionResolvesThroughTheScopedRead, so that "may I see this run" and "may I see its
// definition" cannot answer differently.
func TestMayReadExecutionResolvesThroughTheScopedRead(t *testing.T) {
	st := scopedStore(t)
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace, d.Organisation = "theirs", "krow-jobs", "org-b"
	created, err := st.Create(t.Context(), d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	run := archive.Execution{
		ID: "e1", SourceKind: archive.SourceKindDefinition, SourceKey: created.UID,
	}

	outsider, or := requestAs(t, member("org-a"))
	outsider.Defs = st
	if outsider.mayReadExecution(or, run) {
		t.Error("a member read a run belonging to another organisation — and logs can contain a credential " +
			"that job mounted")
	}

	owner, wr := requestAs(t, member("org-b"))
	owner.Defs = st
	if !owner.mayReadExecution(wr, run) {
		t.Error("a member could not read a run of their own definition")
	}
	if !owner.mayReadDefinition(wr, created.UID) {
		t.Error("a member could not read their own definition")
	}
	if outsider.mayReadDefinition(or, created.UID) {
		t.Error("a member read another organisation's definition")
	}
}

// TestScopeForAMemberAdmitsOnlyTheirOrganisations exercises the mapping without a store, which is where the
// decision actually lives.
func TestScopeForAMemberAdmitsOnlyTheirOrganisations(t *testing.T) {
	s, r := requestAs(t, member("org-a"))
	scope := s.scope(r)

	if scope.Unrestricted() {
		t.Fatal("a member's scope is unrestricted")
	}
	if !scope.Admits("org-a") {
		t.Error("a member cannot see their own organisation")
	}
	if scope.Admits("org-b") {
		t.Error("a member can see an organisation they are not in")
	}
	if scope.Admits("") {
		t.Error("a member can see unowned rows; since migration 0007 every row has an organisation")
	}
}

// TestAnAnonymousRequestSeesNothing. Guard refuses anonymous reads long before this, and "Guard already
// checked" is the sentence that precedes every missing second check.
func TestAnAnonymousRequestSeesNothing(t *testing.T) {
	s := &Server{Logger: slog.New(slog.DiscardHandler), Identity: stubIdentity{}}
	r := httptest.NewRequest(http.MethodGet, "/executions", nil) // no principal in the context

	scope := s.scope(r)
	if scope.Unrestricted() || scope.Admits("org-a") || scope.Admits("") {
		t.Error("an anonymous request was given a scope that admits something")
	}
}

// TestMayReadExecutionRefusesAnObservedRunForANonAdministrator.
//
// A pod carrying no krow definition belongs to no organisation, so nobody but an administrator can claim it.
// Guessing which organisation it "should" belong to would be inventing an owner — and its logs are as
// readable as any other.
func TestMayReadExecutionRefusesAnObservedRunForANonAdministrator(t *testing.T) {
	s, r := requestAs(t, member("org-a"))

	observed := archive.Execution{ID: "e1", SourceKind: archive.SourceKindObserved}
	if s.mayReadExecution(r, observed) {
		t.Error("a member could read a run belonging to no organisation")
	}
	// A definition-backed run with no source key is the same case: there is nothing to resolve ownership
	// through, so it cannot be shown to somebody scoped.
	orphan := archive.Execution{ID: "e2", SourceKind: archive.SourceKindDefinition, SourceKey: ""}
	if s.mayReadExecution(r, orphan) {
		t.Error("a member could read a run with no source key")
	}

	// An administrator reads both, which is what keeps a stray row investigable.
	as, ar := requestAs(t, administrator())
	if !as.mayReadExecution(ar, observed) {
		t.Error("an administrator could not read an observed run")
	}
}

// TestOwnerOfSubstitutesTheDefaultOnlyWhereNothingCouldHaveBeenChosen.
//
// This replaces TestRequireOrganisationIsSatisfiedWhenThereIsNowhereToPutThings, which asked the same
// question and answered it with a bool. The reason it needs a value is the middle case below: on an install
// with no identity model the form posts no organisation at all, so "did you name one" and "what gets
// written" are one decision — and a caller that answered the first and then stored the submitted value
// wrote "", which no scope admits.
//
// Note what it does *not* consult: the organisation list. That was the defect — see
// TestATransientOrganisationListFailureDoesNotDowngradeOwnership in ownership_test.go.
func TestOwnerOfSubstitutesTheDefaultOnlyWhereNothingCouldHaveBeenChosen(t *testing.T) {
	// Identity nil: authentication off, nothing to pick, so the default organisation owns it.
	s := &Server{Logger: slog.New(slog.DiscardHandler), DefaultOrganisation: "org-default-id"}
	if owner, ok := s.ownerOf(""); !ok || owner != "org-default-id" {
		t.Errorf("ownerOf(\"\") = %q, %v; with no identity model the default organisation is the owner",
			owner, ok)
	}
	// A named one is used as given, and whitespace is not a name.
	if owner, ok := s.ownerOf("  org-a  "); !ok || owner != "org-a" {
		t.Errorf("ownerOf = %q, %v, want the trimmed value", owner, ok)
	}
	if owner, ok := s.ownerOf("   "); !ok || owner != "org-default-id" {
		t.Errorf("ownerOf(spaces) = %q, %v; blank is not an organisation name", owner, ok)
	}

	// With an identity model there is no substitution at all: an owner must be named, whether or not any
	// could have been offered.
	s.Identity = stubIdentity{}
	if owner, ok := s.ownerOf(""); ok {
		t.Errorf("ownerOf(\"\") = %q, accepted; a signed-in save must name an organisation", owner)
	}
}

// TestLabelOfNamesWhatItCanAndShowsTheIdOtherwise.
//
// An empty field would read as "unowned", which since migration 0007 is a state that should not exist — so a
// definition owned by a group the reader is not in shows the id. "Owned by something you cannot see" is the
// fact; a blank is a different and wrong claim.
func TestLabelOfNamesWhatItCanAndShowsTheIdOtherwise(t *testing.T) {
	choices := []OrganisationChoice{{ID: "o1", Label: "Platform"}}

	if got := labelOf(choices, "o1"); got != "Platform" {
		t.Errorf("labelOf known = %q", got)
	}
	if got := labelOf(choices, "o2"); got != "o2" {
		t.Errorf("labelOf unknown = %q, want the raw id", got)
	}
	if got := labelOf(choices, ""); got != "not assigned" {
		t.Errorf("labelOf empty = %q", got)
	}
}

// TestOrganisationChoicesAreEmptyWithoutAnIdentityStore, so the forms render no picker rather than an empty
// required select nobody can satisfy.
func TestOrganisationChoicesAreEmptyWithoutAnIdentityStore(t *testing.T) {
	s := &Server{Logger: slog.New(slog.DiscardHandler)}
	r := httptest.NewRequest(http.MethodGet, "/jobs/new", nil)
	if got := s.organisationChoices(r); len(got) != 0 {
		t.Errorf("choices = %v, want none", got)
	}
}

// TestMayAssignRefusesAnOrganisationTheCallerIsNotIn — the write-side check, since the picker only offers
// what is permitted and a hand-made POST ignores a picker entirely.
func TestMayAssignRefusesAnOrganisationTheCallerIsNotIn(t *testing.T) {
	s, r := requestAs(t, member("org-a"))
	if !s.mayAssign(r, "org-a") {
		t.Error("a member could not assign to their own organisation")
	}
	if s.mayAssign(r, "org-b") {
		t.Error("a member assigned to an organisation they are not in")
	}
	if !s.mayAssign(r, "") {
		t.Error("leaving something unassigned was refused at this layer; that is every pre-0007 row")
	}

	as, ar := requestAs(t, administrator())
	if !as.mayAssign(ar, "org-b") {
		t.Error("an administrator could not assign anywhere")
	}
}

// minimalSpec is the smallest definition the store will accept, since these tests are about who may see a row
// rather than about what is in it.
func minimalSpec() model.DefinitionSpec {
	sp := model.DefinitionSpec{}
	sp.Code = model.CodeSource{
		Kind:    model.CodeSourceSnippet,
		Snippet: &model.SnippetSource{Filename: "main.py", Content: "print('hi')\n"},
	}
	sp.Runtime = model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"}
	sp.Defaults()
	return sp
}
