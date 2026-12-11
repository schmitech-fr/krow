package ui

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// Tests for who may set a definition's owner, now that the picker is a field on the edit form rather than an
// administrator-only control on the definition page.
//
// What changed and why it is not a widening: a member of two organisations could already delete a job in one
// and create it in the other, so moving it between them grants nothing new — it only stops being three steps
// and a lost history. What must stay refused is the two directions that *are* new: putting a job into an
// organisation the mover is not in, and taking one out of an organisation they are not in.

// listOrgs is an identity store that can only list organisations, which is all the ownership checks need.
type listOrgs struct {
	IdentityStore
	orgs []model.Organisation
}

func (l listOrgs) ListOrganisations(context.Context) ([]model.Organisation, error) {
	return l.orgs, nil
}

func namedOrg(id, name string) model.Organisation {
	return model.Organisation{ObjectMeta: model.ObjectMeta{UID: id, Name: name}, DisplayName: name}
}

func twoOrgs() listOrgs {
	return listOrgs{orgs: []model.Organisation{namedOrg("org-a", "alpha"), namedOrg("org-b", "beta")}}
}

// brokenOrgs is an identity store whose list fails, which is what a database hiccup looks like from here.
type brokenOrgs struct{ IdentityStore }

func (brokenOrgs) ListOrganisations(context.Context) ([]model.Organisation, error) {
	return nil, errors.New("database is locked")
}

// TestOwnershipAcceptsAnOrganisationTheCallerIsIn, and refuses one they are not.
func TestOwnershipAcceptsAnOrganisationTheCallerIsIn(t *testing.T) {
	s, r := requestAs(t, member("org-a"))
	s.Identity = twoOrgs()

	owner, verr := s.checkOwnership(r, "org-a")
	if verr != nil {
		t.Errorf("a member's own organisation was refused: %v", verr)
	}
	if owner != "org-a" {
		t.Errorf("owner = %q, want the organisation that was named", owner)
	}
	_, verr = s.checkOwnership(r, "org-b")
	if verr == nil {
		t.Fatal("a member assigned a job to an organisation they are not in")
	}
	if verr.Errors[0].Field != "organisation" {
		t.Errorf("the refusal is not attached to the field: %+v", verr.Errors[0])
	}
}

// TestOwnershipRefusesAnOrganisationThatDoesNotExist.
//
// mayAssign answers yes to any string for an administrator, because an administrator may assign every
// organisation — so nothing else in the chain notices a typo. The result would be a definition whose owner
// nobody is a member of: present in the database, absent from every screen including its author's, and
// reported as "my job disappeared".
func TestOwnershipRefusesAnOrganisationThatDoesNotExist(t *testing.T) {
	s, r := requestAs(t, administrator())
	s.Identity = twoOrgs()

	_, verr := s.checkOwnership(r, "org-typo")
	if verr == nil {
		t.Fatal("an administrator assigned a job to an organisation that does not exist")
	}
	if !strings.Contains(verr.Errors[0].Message, "does not exist") {
		t.Errorf("the message does not say what is wrong: %q", verr.Errors[0].Message)
	}
	if _, verr := s.checkOwnership(r, "org-b"); verr != nil {
		t.Errorf("an administrator was refused a real organisation: %v", verr)
	}
}

// TestASignedInCallerMustNameAnOrganisationEvenWithNothingToChooseFrom.
//
// **This reverses TestOwnershipRefusesNothingWhenThereIsNowhereToPutThings, which asserted the opposite.**
// The old rule was "an empty owner is fine when organisationChoices comes back empty", and it was wrong in
// two ways that both produced a row belonging to nobody:
//
//   - organisationChoices returns nil for a *failed* ListOrganisations as much as for an install with
//     nothing to choose between, so one database hiccup during one POST wrote a permanently unowned row on
//     an install that had organisations and required them;
//   - a signed-in account that is a member of no organisation got the same leniency, and the row it
//     created was invisible to that account — the exact outcome the requirement exists to prevent.
//
// The new rule is decided by configuration and not by a query: wherever there is an identity model at all,
// an owner must be named. The only fallback is the one nobody could have chosen — see the auth-off test
// below. What a caller with no memberships gets now is a refusal that names the fix, which is strictly
// better than a saved job on nobody's screen.
func TestASignedInCallerMustNameAnOrganisationEvenWithNothingToChooseFrom(t *testing.T) {
	s, r := requestAs(t, member("org-a"))
	s.Identity = listOrgs{} // no organisations exist

	owner, verr := s.checkOwnership(r, "")
	if verr == nil {
		t.Fatal("an empty owner was accepted while an identity model exists; the row would belong to " +
			"nobody and no scope admits that")
	}
	if owner != "" {
		t.Errorf("owner = %q on a refusal, want nothing written", owner)
	}
	if !strings.Contains(verr.Errors[0].Message, "administrator") {
		t.Errorf("the refusal does not name who can fix it: %q", verr.Errors[0].Message)
	}
}

// TestATransientOrganisationListFailureDoesNotDowngradeOwnership.
//
// The defect, from outside: the Definitions screen showed a job saved a minute ago to its author and to
// nobody else, for ever, with nothing in the log to connect it to the database error that caused it.
// checkOwnership asked organisationChoices whether an empty owner was acceptable; organisationChoices
// swallows a failed read and returns nil; nil meant "there is nowhere to put things"; and the save wrote
// "". One failed SELECT during one POST was enough, and the row could not be fixed from any screen because
// no scope admits "" — including its author's.
//
// Asserted with a store that fails the *list* and nothing else, because that is the whole failure: the
// principal is intact, the organisation exists, and the only thing missing is the ability to enumerate.
func TestATransientOrganisationListFailureDoesNotDowngradeOwnership(t *testing.T) {
	s, r := requestAs(t, member("org-a"))
	s.Identity = brokenOrgs{}

	if _, verr := s.checkOwnership(r, ""); verr == nil {
		t.Error("an empty owner was accepted while the organisation list could not be read, which is " +
			"how a transient error becomes a permanently unowned row")
	}
	// And a named one is refused too, rather than written unverified: an owner that cannot be checked is
	// an owner not worth writing. Same answer, different reason — organisationExists refuses on error.
	if _, verr := s.checkOwnership(r, "org-a"); verr == nil {
		t.Error("an organisation was assigned without being verified, so a typo would be indistinguishable")
	}
}

// TestWithNoIdentityModelTheDefaultOrganisationOwnsWhatIsCreated.
//
// The auth-off case, and the one place a fallback is right: there is no picker on the form, the body
// carries no `organisation` field at all, and nobody could have chosen anything — so an empty owner is not
// a gap somebody left.
//
// Writing "" there was a real defect rather than a harmless zero value. It is invisible until the day
// somebody turns authentication on, at which point every definition, repository and credential on the
// install disappears from every screen but an administrator's — and the fix is SQL, because no form can
// edit a row it cannot see. The composition root ensures this organisation exists on every start,
// authentication or not, precisely so this value is always writable.
func TestWithNoIdentityModelTheDefaultOrganisationOwnsWhatIsCreated(t *testing.T) {
	s, r := requestAs(t, member("org-a"))
	s.Identity = nil // authentication disabled
	s.DefaultOrganisation = "org-default-id"

	owner, verr := s.checkOwnership(r, "")
	if verr != nil {
		t.Fatalf("a save was refused on an install with no identity model: %v", verr)
	}
	if owner != "org-default-id" {
		t.Errorf("owner = %q, want the default organisation. \"\" is what made an auth-off database "+
			"become invisible the day authentication was switched on", owner)
	}

	// Unwired — a Server built without a store to seed the row — degrades to the old behaviour rather
	// than refusing every save. A missing field must not be able to make the product unusable.
	s.DefaultOrganisation = ""
	if owner, verr := s.checkOwnership(r, ""); verr != nil || owner != "" {
		t.Errorf("owner = %q, err = %v; with nothing configured the old behaviour is the safe one",
			owner, verr)
	}
}

// TestAnEmptyOwnerIsRefusedWhenOrganisationsExist.
//
// This is the one migration 0007 turned from a reasonable answer into a trap. Before it, unowned meant
// "governed by the global role" and was every pre-existing row; after it, no scope admits "" — so saving a
// job with no owner creates one its own author cannot see.
func TestAnEmptyOwnerIsRefusedWhenOrganisationsExist(t *testing.T) {
	s, r := requestAs(t, member("org-a"))
	s.Identity = twoOrgs()

	_, verr := s.checkOwnership(r, "")
	if verr == nil {
		t.Fatal("a job with no organisation was accepted while organisations exist; nobody would see it")
	}
	if !strings.Contains(verr.Errors[0].Message, "including to you") {
		t.Errorf("the message does not tell the author what happens to them: %q", verr.Errors[0].Message)
	}
}

// TestTheFormOffersThePickerOnAnEditAndNotOnlyOnCreation, which is the whole change.
//
// CanAssign is the gate, and it means "may I assign this job's *current* owner" — so a member of the owning
// organisation gets a live picker, and somebody outside it gets the read-only line and a hidden field that
// carries the value through untouched.
func TestTheFormOffersThePickerOnAnEditAndNotOnlyOnCreation(t *testing.T) {
	s, r := requestAs(t, member("org-a"))
	s.Identity = twoOrgs()

	f := s.withOwnership(r, Form{IsNew: false, Organisation: "org-a"})
	if !f.CanAssign {
		t.Error("a member editing their own organisation's job cannot change its owner, so the field is " +
			"read-only on every edit — which is the bug this replaces")
	}
	// The list is what the caller may assign, not every organisation there is: a member of one sees one, so
	// the picker cannot offer a team they would be handing work to blindly.
	if len(f.Organisations) != 1 || f.Organisations[0].ID != "org-a" {
		t.Errorf("choices = %+v, want only the member's own organisation", f.Organisations)
	}

	// A job owned by an organisation this member is not in: shown, not editable.
	outside := s.withOwnership(r, Form{IsNew: false, Organisation: "org-b"})
	if outside.CanAssign {
		t.Error("a member may take a job out of an organisation they are not in")
	}
}

// TestTheEditFormRendersAWorkingPickerAndTheReadOnlyCaseCarriesTheValue.
//
// The rendered HTML rather than the flag, because the two ways this can be wrong are both invisible to a
// CanAssign assertion: a select that renders no <option selected> shows the wrong owner as if it were the
// current one, and a read-only branch that renders neither a select nor a hidden input silently *clears* the
// owner on save — the trap that once destroyed a choice parameter's description.
func TestTheEditFormRendersAWorkingPickerAndTheReadOnlyCaseCarriesTheValue(t *testing.T) {
	choices := []OrganisationChoice{{ID: "org-a", Label: "alpha"}, {ID: "org-b", Label: "beta"}}

	var editable strings.Builder
	f := Form{IsNew: false, Organisation: "org-b", Organisations: choices, CanAssign: true}
	if err := NextFormPage(Nav{}, f).Render(t.Context(), &editable); err != nil {
		t.Fatalf("render: %v", err)
	}
	html := editable.String()
	if !strings.Contains(html, `name="organisation"`) {
		t.Fatal("the edit form renders no organisation control at all")
	}
	if !regexp.MustCompile(`<select [^>]*name="organisation" required>`).MatchString(html) {
		t.Error("the edit form does not render a picker, so the owner cannot be changed on an edit")
	}
	if !strings.Contains(html, `<option value="org-b" selected>beta</option>`) {
		t.Error("the current owner is not the selected option; the picker would show a different " +
			"organisation as if it were the one the job is in")
	}
	if !strings.Contains(html, `<option value="org-a">alpha</option>`) {
		t.Error("the other organisation is not offered, so there is nowhere to move the job")
	}

	var locked strings.Builder
	f.CanAssign = false
	if err := NextFormPage(Nav{}, f).Render(t.Context(), &locked); err != nil {
		t.Fatalf("render: %v", err)
	}
	held := locked.String()
	if strings.Contains(held, `<select class="finput" name="organisation"`) {
		t.Error("a reader who may not assign this owner was given a picker anyway")
	}
	if !strings.Contains(held, `<input type="hidden" name="organisation" value="org-b"`) {
		t.Error("the read-only branch carries no value, so saving the form would clear the job's owner " +
			"and hide it from everyone")
	}
}
