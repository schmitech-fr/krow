package ui

import (
	"testing"
	"time"

	"krow/internal/krow/model"
)

// TestEveryOfferedTimeZoneActuallyLoads: the picker is a curated list typed by hand, and a typo in
// it would be worse than the free-text field it replaced — the form would offer, as a click, a zone
// the validator then refuses, or worse, one an old cluster silently ignores. Loading each one is
// the whole check; the IANA database is the authority on spelling.
func TestEveryOfferedTimeZoneActuallyLoads(t *testing.T) {
	seen := map[string]bool{}
	for _, g := range timeZoneGroups() {
		if len(g.Zones) == 0 {
			t.Errorf("group %q offers nothing", g.Label)
		}
		for _, z := range g.Zones {
			if seen[z] {
				t.Errorf("%s appears twice; a browser would submit whichever the DOM finds first", z)
			}
			seen[z] = true
			if _, err := time.LoadLocation(z); err != nil {
				t.Errorf("the picker offers %q, which does not load: %v", z, err)
			}
			if !knownTimeZone(z) {
				t.Errorf("knownTimeZone(%q) = false for a zone the picker offers", z)
			}
		}
	}
	// The escape valve: a saved zone outside the list must be reported unknown, so the select pins
	// it instead of letting the browser silently fall back to the first option.
	if knownTimeZone("Antarctica/Troll") {
		t.Error("Antarctica/Troll is not in the curated list and must read as unknown")
	}
}

// TestTheAdvancedSectionOpensExactlyWhenItHidesARefusal.
//
// The section is a <details> and starts closed; the one state where closed is wrong is a save
// refused over a field inside it — the summary at the top says "there were errors", every visible
// field looks fine, and the form reads as broken. Anything else stays closed, which is the point
// of folding it.
func TestTheAdvancedSectionOpensExactlyWhenItHidesARefusal(t *testing.T) {
	if (Form{}).AdvancedOpen() {
		t.Error("a fresh form opened the advanced section")
	}
	visible := Form{Errors: &model.ValidationError{Errors: []model.FieldError{
		{Field: "code.snippet.content", Message: "empty"},
	}}}
	if visible.AdvancedOpen() {
		t.Error("an error on a visible field opened the advanced section it is not in")
	}
	hidden := Form{Errors: &model.ValidationError{Errors: []model.FieldError{
		{Field: "resources.cpuLimit", Message: "not a quantity"},
	}}}
	if !hidden.AdvancedOpen() {
		t.Error("a save refused over a field inside the closed section left it closed — the red " +
			"border is behind a fold the author has no reason to open")
	}
}
