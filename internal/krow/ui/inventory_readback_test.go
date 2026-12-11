package ui

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestAnInventoryFormThatCannotBeReadBackRefusesToOfferSave.
//
// The fail-open this closes. `renderInventoryForm` restores the read-only banner from the *stored*
// row — never from the body, which is the rule the definition form's hook block records — and it
// used to ignore the read error. So a transient failure left `ReadOnly` false, and the template
// renders the Save button on exactly that condition: a fleet a custom resource declares came back
// editable, and saving it would be reverted by the next reconcile with nothing anywhere saying why.
//
// Same class as the scan control's `hx-params`, and the same lesson: a control that silently stops
// applying is one somebody believes is protecting them. Driven with an id the store does not hold,
// which is the read failure this path can actually be given — `Server.Defs` is a concrete
// `*store.Store`, so there is no seam at which to make a successful id fail on demand, and a test
// that reached the branch only by winning a race would pass by skipping.
func TestAnInventoryFormThatCannotBeReadBackRefusesToOfferSave(t *testing.T) {
	s, _ := contributionServer(t)
	s.Defs = scopedStore(t)
	s.Logger = slog.New(slog.DiscardHandler)

	w := httptest.NewRecorder()
	// An edit form — form.ID is non-empty — over a row that is not there.
	s.renderInventoryForm(w, httptest.NewRequest(http.MethodGet, "/inventories", nil),
		http.StatusUnprocessableEntity,
		InventoryForm{ID: "01JZZZZZZZZZZZZZZZZZZZZZZZ", Name: "edge"},
		map[string]string{"content": "something was refused"})

	body := w.Body.String()
	if strings.Contains(body, "Save inventory") {
		t.Error("the form offers Save over a row it could not read back, so it cannot know whether " +
			"a custom resource declares it. A save there is reverted by the next reconcile")
	}
	if !strings.Contains(body, "could not read this inventory back") {
		t.Errorf("the form hides the Save button and does not say why, which is the dead end the "+
			"reason exists to remove:\n%s", body)
	}
}
