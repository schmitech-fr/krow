package model_test

import (
	"testing"

	"krow/internal/krow/model"
)

// TestTheZeroScopeAdmitsNothing is the half of Scope that makes it worth having.
//
// A caller who has not thought about scope must get an empty result, not everything. An empty screen
// is a bug somebody reports on the first day; every organisation's rows leaking is a bug nobody sees
// until it matters. The zero value is what an incompletely-updated call site produces, so this is the
// behaviour that governs mistakes.
func TestTheZeroScopeAdmitsNothing(t *testing.T) {
	var zero model.Scope
	for _, org := range []string{"", "org-a", "anything"} {
		if zero.Admits(org) {
			t.Errorf("the zero Scope admitted %q", org)
		}
	}
	if zero.Unrestricted() {
		t.Error("the zero Scope claims to be unrestricted")
	}
	if len(zero.IDs()) != 0 {
		t.Errorf("the zero Scope yielded ids %v, which would build an IN clause that matches rows",
			zero.IDs())
	}
}

// TestAScopeAdmitsOnlyItsOwnOrganisations, and unowned is not one of them.
//
// This reverses what the test here asserted before, and the reversal is the point of migration 0007.
// Unowned used to be admitted because organisations arrived after definitions did, so every pre-existing
// row carried "" and hiding those would have emptied the library of the first install to upgrade. 0007
// assigns every one of them to the default organisation, so "" no longer describes real data.
//
// What catches a row that escapes the migration is not this filter: an administrator reads unrestricted,
// so a stray row is never hidden from the person who can fix it, and the library screens count unassigned
// entries out loud.
func TestAScopeAdmitsOnlyItsOwnOrganisations(t *testing.T) {
	s := model.ScopeOf("org-a")
	if !s.Admits("org-a") {
		t.Error("a scoped read hid its own organisation")
	}
	if s.Admits("org-b") {
		t.Error("a scoped read admitted an organisation it is not a member of")
	}
	if s.Admits("") {
		t.Error("a scoped read admitted an unowned row; every row has an organisation since 0007, so " +
			"admitting \"\" widens the filter for nothing")
	}
	// Passing "" explicitly must not widen anything, and must not make the scope admit everything.
	empty := model.ScopeOf("")
	if empty.Admits("org-a") || empty.Admits("") || empty.Unrestricted() {
		t.Error("ScopeOf(\"\") is not the empty scope it should be")
	}
}

// TestAllOrganisationsIsSaidOutLoud: "unrestricted" must be a named value and not an empty set, so
// that "I may see everything" and "I have thought about nothing" cannot be the same state.
func TestAllOrganisationsIsSaidOutLoud(t *testing.T) {
	all := model.AllOrganisations()
	if !all.Unrestricted() || !all.Admits("anything") {
		t.Error("AllOrganisations does not admit everything")
	}
	if len(all.IDs()) != 0 {
		t.Error("an unrestricted Scope must yield no ids: a filter built from them would restrict")
	}
}

// TestAnAdminReadsEverythingAndAViewerReadsTheirOwn is the mapping from identity to visibility, in
// the one place it is written. An admin who could not see an organisation could not fix it.
func TestAnAdminReadsEverythingAndAViewerReadsTheirOwn(t *testing.T) {
	admin := &model.Principal{Account: model.Account{ObjectMeta: model.ObjectMeta{UID: "1"}, Role: model.RoleAdmin}}
	if !model.ScopeFor(admin).Unrestricted() {
		t.Error("an admin must read every organisation")
	}

	member := &model.Principal{
		Account:  model.Account{ObjectMeta: model.ObjectMeta{UID: "2"}, Role: model.RoleAuthor},
		OrgRoles: map[string]model.Role{"org-a": model.RoleAuthor},
	}
	s := model.ScopeFor(member)
	if s.Unrestricted() {
		t.Error("a non-admin must not read every organisation")
	}
	if !s.Admits("org-a") || s.Admits("org-b") {
		t.Errorf("member scope admitted the wrong set: %v", s.IDs())
	}

	// Anonymous gets nothing, even though Guard refuses anonymous reads long before this. "Guard
	// already checked" is the sentence that precedes every missing second check.
	if model.ScopeFor(nil).Admits("") {
		t.Error("an anonymous principal was given a scope that admits anything")
	}
}
