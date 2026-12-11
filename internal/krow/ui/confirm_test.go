package ui

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// TestEveryMutatingRouteIsConfirmedOrExempt is to confirm.go what
// TestEveryRouteHasAnExplicitPolicy is to guard.go, and it exists for the same reason.
//
// The failure it prevents is not a bug anybody writes on purpose. It is a destructive route added
// six months from now by somebody who never read this file, shipped without a confirmation
// because nothing asked them for one. Enumerating the mux rather than the table means the check
// cannot be satisfied by forgetting: a new POST fails the build until it is either confirmed or
// written down as exempt, with a reason.
func TestEveryMutatingRouteIsConfirmedOrExempt(t *testing.T) {
	registered := registeredPatterns(t)
	if len(registered) < 20 {
		t.Fatalf("only found %d routes; the extraction is broken, not the tables", len(registered))
	}

	for _, pattern := range registered {
		method, _, ok := strings.Cut(pattern, " ")
		if !ok || isSafeMethod(method) {
			continue
		}
		_, confirmed := routeConfirmations[pattern]
		reason, exempt := confirmExempt[pattern]

		switch {
		case confirmed && exempt:
			t.Errorf("route %q is in both routeConfirmations and confirmExempt.\n"+
				"  One of the two is wrong, and which one is not something a reader can guess.", pattern)
		case !confirmed && !exempt:
			t.Errorf("route %q changes something and is in neither table.\n"+
				"  Add a confirmSpec to routeConfirmations naming what it does and what cannot be\n"+
				"  taken back afterwards — or, if it only ever creates, add it to confirmExempt\n"+
				"  with the sentence that justifies the exemption. The default when in doubt is\n"+
				"  to confirm: an unnecessary question costs a click, a missing one costs the object.",
				pattern)
		case exempt && strings.TrimSpace(reason) == "":
			t.Errorf("route %q is exempt with an empty reason.\n"+
				"  The reason is the entire value of the entry — without it the table records that\n"+
				"  somebody skipped the question, not why it did not apply.", pattern)
		}
	}

	// And the other direction, for both tables: an entry for a route that no longer exists reads
	// as a decision and decides nothing.
	for pattern := range routeConfirmations {
		if !contains(registered, pattern) {
			t.Errorf("routeConfirmations has an entry for %q, which is not registered on the mux.", pattern)
		}
	}
	for pattern := range confirmExempt {
		if !contains(registered, pattern) {
			t.Errorf("confirmExempt has an entry for %q, which is not registered on the mux.", pattern)
		}
	}
}

// TestTheProseIsWrittenForAPerson. A confirmation people click through is worse than none: it
// costs a step and buys nothing, and it teaches everyone that the interstitial is furniture.
// What stops that is the sentence naming the specific consequence, so the fields are checked for
// being present and for not being the placeholder phrasing that would defeat the whole thing.
func TestTheProseIsWrittenForAPerson(t *testing.T) {
	for pattern, spec := range routeConfirmations {
		switch {
		case strings.TrimSpace(spec.question) == "":
			t.Errorf("%s: no question", pattern)
		case strings.TrimSpace(spec.consequence) == "":
			t.Errorf("%s: no consequence", pattern)
		case strings.TrimSpace(spec.action) == "":
			t.Errorf("%s: no button label", pattern)
		}
		if !strings.HasSuffix(spec.question, "?") {
			t.Errorf("%s: the question does not ask anything: %q", pattern, spec.question)
		}
		// "Are you sure" is the phrasing this design exists to avoid; "irreversible" is the
		// abstract word that replaces saying what is actually lost.
		low := strings.ToLower(spec.question + " " + spec.consequence)
		for _, banned := range []string{"are you sure", "this action is irreversible", "cannot be undone."} {
			if strings.Contains(low, banned) {
				t.Errorf("%s: %q says %q instead of naming the consequence", pattern, spec.question, banned)
			}
		}
		// A tooltip, not a paragraph: one short sentence a reader takes in at a glance.
		if len(spec.consequence) > 100 {
			t.Errorf("%s: the consequence is %d characters, too long for a tooltip: %q",
				pattern, len(spec.consequence), spec.consequence)
		}
	}
}

// TestAConfirmedRouteAsksBeforeItActs is the behaviour, end to end through the guard.
//
// The first POST is a complete, authorised, CSRF-valid request. It must not reach the handler.
func TestAConfirmedRouteAsksBeforeItActs(t *testing.T) {
	id := newFakeIdentity()
	acct := id.add("ana", model.RoleAuthor)
	cookie, csrfToken := id.session(acct)
	s := guardServer(t, id)
	mux, reached := stubMux("POST /inventories/{id}")
	h := s.Guard(mux)

	post := func(form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/inventories/fleet",
			strings.NewReader(form.Encode()))
		req.Host = "krow.test"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://krow.test")
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	form := url.Values{}
	form.Set(csrfField, csrfToken)

	*reached = false
	rec := post(form)
	if *reached {
		t.Fatal("the first POST reached the handler; nothing asked before the inventory was replaced")
	}
	if rec.Code != http.StatusOK {
		t.Errorf("the interstitial answered %d, want 200 — a redirect would lose the body it exists to carry", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Save these changes to the inventory?") {
		t.Errorf("the page does not ask the question: %q", body)
	}
	if !strings.Contains(body, `name="confirm_token"`) {
		t.Error("the page carries no confirmation token, so confirming it cannot work")
	}
	// The way out has to be on the page, or the only path forward is the destructive one.
	if !strings.Contains(body, ">Cancel</a>") {
		t.Error("the page offers no way to decline")
	}

	// Second time, carrying what the page would have carried.
	form.Set(confirmField, confirmToken([]byte(csrfToken), http.MethodPost, "/inventories/fleet"))
	*reached = false
	rec = post(form)
	if !*reached {
		t.Errorf("the confirmed POST did not reach the handler: %d %q", rec.Code, rec.Body.String())
	}
}

// TestAConfirmationIsBoundToTheThingItConfirms.
//
// A token that confirmed any path would turn the page into a formality: one confirmation, kept in
// a tab, would authorise deleting everything of that kind. Binding it to the path is what makes
// the answer mean "yes, *this* one".
func TestAConfirmationIsBoundToTheThingItConfirms(t *testing.T) {
	id := newFakeIdentity()
	acct := id.add("ana", model.RoleAuthor)
	cookie, csrfToken := id.session(acct)
	s := guardServer(t, id)
	mux, reached := stubMux("POST /inventories/{id}")
	h := s.Guard(mux)

	// Minted for one inventory, submitted against another.
	form := url.Values{}
	form.Set(csrfField, csrfToken)
	form.Set(confirmField, confirmToken([]byte(csrfToken), http.MethodPost, "/inventories/fleet"))

	req := httptest.NewRequest(http.MethodPost, "/inventories/workers",
		strings.NewReader(form.Encode()))
	req.Host = "krow.test"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://krow.test")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})

	*reached = false
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if *reached {
		t.Error("a confirmation for one inventory changed a different one")
	}
	if !strings.Contains(rec.Body.String(), "Save these changes to the inventory?") {
		t.Errorf("the second inventory was not asked about: %q", rec.Body.String())
	}
}

// TestAnotherSessionsConfirmationIsNotAccepted. The token is keyed on the session, so a page
// rendered for one person is not a confirmation anybody else can submit.
func TestAnotherSessionsConfirmationIsNotAccepted(t *testing.T) {
	id := newFakeIdentity()
	ana := id.add("ana", model.RoleAuthor)
	bob := id.add("bob", model.RoleAuthor)
	anaCookie, anaCSRF := id.session(ana)
	_, bobCSRF := id.session(bob)
	s := guardServer(t, id)
	mux, reached := stubMux("POST /inventories/{id}")
	h := s.Guard(mux)

	form := url.Values{}
	form.Set(csrfField, anaCSRF)
	// Bob's confirmation, Ana's session.
	form.Set(confirmField, confirmToken([]byte(bobCSRF), http.MethodPost, "/inventories/fleet"))

	req := httptest.NewRequest(http.MethodPost, "/inventories/fleet",
		strings.NewReader(form.Encode()))
	req.Host = "krow.test"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://krow.test")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: anaCookie})

	*reached = false
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if *reached {
		t.Error("a confirmation minted against another session was accepted")
	}
	_ = rec
}

// TestTheInterstitialCarriesEverySubmittedValue.
//
// This is the failure that would make the feature worse than nothing. The schedule form posts the
// cron expression somebody typed; if the confirmation page dropped it, confirming would submit an
// empty schedule and the interstitial would have *changed* what it was asked to confirm. Multiple
// values under one name are the same hazard in the form checkboxes take.
func TestTheInterstitialCarriesEverySubmittedValue(t *testing.T) {
	id := newFakeIdentity()
	acct := id.add("ana", model.RoleAuthor)
	cookie, csrfToken := id.session(acct)
	s := guardServer(t, id)
	mux, _ := stubMux("POST /jobs/{name}/schedule")
	h := s.Guard(mux)

	form := url.Values{}
	form.Set(csrfField, csrfToken)
	form.Set("cron", "0 3 * * *")
	form.Add("day", "mon")
	form.Add("day", "tue")

	req := httptest.NewRequest(http.MethodPost, "/jobs/nightly/schedule",
		strings.NewReader(form.Encode()))
	req.Host = "krow.test"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://krow.test")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.String()

	for _, want := range []string{
		`name="cron"`,
		`value="0 3 * * *"`,
		`value="mon"`,
		`value="tue"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the confirmation page dropped %s, so confirming it would submit something\n"+
				"  other than what was asked for.\n  page: %q", want, body)
		}
	}

	// And it must not echo the submitted CSRF token as a hidden field: the form's own component
	// writes it from the session, and carrying the body's copy forward would mean the page
	// re-submits whatever arrived rather than what the session says. Counted inside the
	// confirmation form alone — the page chrome has a sign-out form with one of its own.
	form4 := body
	if i := strings.Index(form4, `action="/jobs/nightly/schedule"`); i >= 0 {
		form4 = form4[i:]
		if j := strings.Index(form4, "</form>"); j >= 0 {
			form4 = form4[:j]
		}
	} else {
		t.Fatalf("the confirmation form is not on the page: %q", body)
	}
	if n := strings.Count(form4, `name="csrf_token"`); n != 1 {
		t.Errorf("the confirmation form has %d csrf_token fields, want exactly the one the "+
			"component writes from the session: %q", n, form4)
	}
}

// TestConfirmingIsNotAWayPastAuthorisation. The check is deliberately last in Guard: somebody who
// may not reach a route gets the refusal, not a page describing what they would have destroyed.
func TestConfirmingIsNotAWayPastAuthorisation(t *testing.T) {
	id := newFakeIdentity()
	viewer := id.add("vera", model.RoleViewer)
	cookie, csrfToken := id.session(viewer)
	s := guardServer(t, id)
	mux, reached := stubMux("POST /inventories/{id}/delete")
	h := s.Guard(mux)

	form := url.Values{}
	form.Set(csrfField, csrfToken)
	form.Set(confirmField, confirmToken([]byte(csrfToken), http.MethodPost, "/inventories/fleet/delete"))

	req := httptest.NewRequest(http.MethodPost, "/inventories/fleet/delete",
		strings.NewReader(form.Encode()))
	req.Host = "krow.test"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://krow.test")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if *reached {
		t.Fatal("a viewer deleted an inventory by carrying a confirmation token")
	}
	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "Delete this inventory?") {
		t.Error("the refusal describes the destructive act to somebody who may not perform it")
	}
}

// TestBackToStaysOnThisHost. The decline link comes out of the Referer header, which is under the
// caller's control — the same shape as the open redirect already tested on the login form.
func TestBackToStaysOnThisHost(t *testing.T) {
	for _, tc := range []struct {
		name    string
		referer string
		want    string
	}{
		{name: "no referer", referer: "", want: "/"},
		{name: "same host", referer: "http://krow.test/inventories?page=2", want: "/inventories?page=2"},
		{name: "relative", referer: "/inventories", want: "/inventories"},
		{name: "another host", referer: "http://evil.example/inventories", want: "/"},
		{name: "scheme-relative", referer: "//evil.example/x", want: "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/inventories/fleet/delete", nil)
			req.Host = "krow.test"
			if tc.referer != "" {
				req.Header.Set("Referer", tc.referer)
			}
			if got := backTo(req); got != tc.want {
				t.Errorf("backTo(%q) = %q, want %q", tc.referer, got, tc.want)
			}
		})
	}
}

// TestTheConfirmationRefusesToCarrySecretMaterial.
//
// The interstitial works by rendering the submitted body back as hidden inputs — that is what makes
// the second request mean what the first one meant. It is also why a route whose body holds a new
// private key or a new password cannot be confirmed: asking the question would put the material in
// a page, which is the one thing the credential screens promise never happens.
//
// Three checks, because the mistake can be made at three depths: the table, the matcher, and the
// guard that catches a route nobody thought about.
func TestTheConfirmationRefusesToCarrySecretMaterial(t *testing.T) {
	for _, route := range []string{
		"POST /credentials/{id}",
		"POST /admin/accounts/{id}/password",
	} {
		if _, confirmed := routeConfirmations[route]; confirmed {
			t.Errorf("%s is in routeConfirmations, and the secret it writes is in its body.\n"+
				"  The interstitial would render that value as a hidden input. Put the consequence\n"+
				"  on the form, where it is read before the field is typed, and exempt the route\n"+
				"  with that as the reason.", route)
		}
		if strings.TrimSpace(confirmExempt[route]) == "" {
			t.Errorf("%s is exempt with no reason, or in neither table", route)
		}
	}

	// The matcher is narrow on purpose. `secret.name`, `secret.key` and `secret.credentialRef` on
	// the definition form are *references* — the picker exists so a value never travels there — and
	// a matcher sweeping up anything containing "secret" would take the confirmation off the route
	// that most needs one.
	for name, want := range map[string]bool{
		"value.password":       true,
		"value.ssh-privatekey": true,
		"password":             true,
		"secret.name":          false,
		"secret.key":           false,
		"secret.credentialRef": false,
		"displayName":          false,
		"confirm":              false,
	} {
		if got := secretShapedField(name); got != want {
			t.Errorf("secretShapedField(%q) = %v, want %v", name, got, want)
		}
	}

	// And the guard, over real HTTP. A confirmed route reached with key material in its body stops
	// there: the handler does not run, and the refusal does not repeat what it refused to carry.
	id := newFakeIdentity()
	acct := id.add("ana", model.RoleAuthor)
	cookie, csrfToken := id.session(acct)
	s := guardServer(t, id)
	mux, reached := stubMux("POST /jobs/{name}")
	h := s.Guard(mux)

	form := url.Values{}
	form.Set(csrfField, csrfToken)
	form.Set("value.ssh-privatekey", "-----BEGIN OPENSSH PRIVATE KEY-----canary")

	req := httptest.NewRequest(http.MethodPost, "/jobs/nightly", strings.NewReader(form.Encode()))
	req.Host = "krow.test"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://krow.test")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if *reached {
		t.Error("the handler ran: a body carrying key material must not reach it through a confirmation")
	}
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "canary") {
		t.Error("the refusal echoed the material it exists to keep out of a page")
	}
}
