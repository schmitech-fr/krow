package ui

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"krow/internal/krow/auth"
	"krow/internal/krow/model"
	"krow/internal/krow/store"
)

// The authorisation boundary, tested as a boundary rather than handler by handler.
//
// The first test in this file is the one that matters most and is the reason the policy is a
// table: it enumerates the *router* and fails if any registered route has no entry. Everything
// else here could be written as a per-handler check that someone forgets to add; that one cannot
// be forgotten, because it is driven by the mux rather than by a list a human maintains.

// TestEveryRouteHasAnExplicitPolicy is the invariant the whole design rests on.
//
// A route with no policy is refused at runtime — Guard fails closed — but a refused route is a
// broken feature, and a developer who hits it will reach for the quickest way to make it work.
// Failing the build instead puts the decision in a diff, next to a comment explaining what the
// level means, while the change is still being written.
func TestEveryRouteHasAnExplicitPolicy(t *testing.T) {
	registered := registeredPatterns(t)
	if len(registered) < 20 {
		t.Fatalf("only found %d routes; the extraction is broken, not the policy table", len(registered))
	}

	for _, pattern := range registered {
		if _, ok := policyFor(pattern); !ok {
			t.Errorf("route %q has no entry in routePolicies.\n"+
				"  Every route needs an explicit minimum role, because the alternative is a\n"+
				"  handler added later with no check and nothing to grep for. Add it to\n"+
				"  guard.go with a one-line reason, and prefer the *lowest* level that can do\n"+
				"  the job — the default when in doubt is admin, never viewer.", pattern)
		}
	}

	// And the other direction: an entry for a route that no longer exists is a stale rule that
	// reads as protection and protects nothing.
	for _, p := range routePolicies {
		if !contains(registered, p.pattern) {
			t.Errorf("routePolicies has an entry for %q, which is not registered on the mux.\n"+
				"  Either the route was renamed and the policy was not, or the policy is dead.",
				p.pattern)
		}
	}
}

// TestPublicRoutesAreTheOnesWeChose pins the unauthenticated surface by value.
//
// The set of routes reachable without a session is the security perimeter, so it is asserted as
// a literal list. Adding to it should require editing this test and explaining why — which is
// exactly the friction wanted, because "make it public for now" is how an endpoint ends up open
// permanently.
func TestPublicRoutesAreTheOnesWeChose(t *testing.T) {
	want := map[string]bool{
		"GET /assets/": true,
		// Requested by the browser without being linked, on the login page as much as anywhere.
		// A fixed image compiled into the binary: it carries no per-user content, so there is
		// nothing a session could protect, and refusing it would only log a 401 per page view.
		"GET /favicon.ico": true,
		"GET /login":       true,
		"POST /login":      true,
		// The two halves of a federated sign-in. Public by necessity — nobody is signed in yet, which
		// is the point — and neither trusts anything it is handed.
		//
		// The start is a POST rather than a link so a prefetcher cannot mint a login attempt, and it
		// does nothing but set a short-lived cookie and redirect to the provider. The callback is a
		// GET because that is where the provider sends the browser; it reads two parameters, compares
		// one against the cookie in constant time, and spends the other once against the token
		// endpoint over TLS with the client secret. A stranger hitting either gets a cookie and a
		// redirect, or a sign-in page saying it could not be verified.
		"POST /login/sso":         true,
		"GET /login/sso/callback": true,
		"POST /logout":            true,
		// The skin switch sets a display-preference cookie on the caller's own browser and
		// redirects to a local path. The sign-in page is a screen too, so it cannot need a session.
	}
	for _, p := range routePolicies {
		if p.public && !want[p.pattern] {
			t.Errorf("%q is public and is not in the reviewed set. If that is intended, add it "+
				"here with the reason it cannot require a session.", p.pattern)
		}
		if !p.public && want[p.pattern] {
			t.Errorf("%q was public and no longer is; update this test", p.pattern)
		}
	}
	// Every non-public route must name a real role, or the comparison in Guard is against a
	// value AtLeast always refuses — which would look like a permissions bug rather than a
	// typo.
	for _, p := range routePolicies {
		if p.signed {
			continue // authenticated by signature; it has no role by design, see below
		}
		if !p.public && !p.need.Valid() {
			t.Errorf("route %q requires %q, which is not a role", p.pattern, p.need)
		}
	}
}

// TestSignedRoutesAreTheOnesWeChose is the third authentication kind, held to the same standard as
// the public set above.
//
// A `signed` route has no role and is skipped by the role rules — so the table could grow one
// silently, and it would be an endpoint a stranger reaches. The reviewed set is therefore listed
// here by hand, and two properties are asserted that the role rules cannot express: a signed route
// must be a write (a signature over a body means nothing on a GET, which has none), and it must
// carry the `why` sentence, because this is the one category where a reviewer cannot infer the
// reasoning from the pattern.
func TestSignedRoutesAreTheOnesWeChose(t *testing.T) {
	want := map[string]bool{
		"POST /hooks/github/{definition}":    true,
		"POST /hooks/gitlab/{definition}":    true,
		"POST /hooks/bitbucket/{definition}": true,
	}
	for _, p := range routePolicies {
		if p.signed && !want[p.pattern] {
			t.Errorf("%q is signature-authenticated and is not in the reviewed set. It is reachable "+
				"by anyone holding the shared secret and by nobody else — say here why that is right.",
				p.pattern)
		}
		if !p.signed && want[p.pattern] {
			t.Errorf("%q was signature-authenticated and no longer is; update this test", p.pattern)
		}
		if !p.signed {
			continue
		}
		if !strings.HasPrefix(p.pattern, "POST ") {
			t.Errorf("%q is signed but is not a write: an HMAC over the body cannot authenticate a "+
				"request that has no body", p.pattern)
		}
		if p.public {
			t.Errorf("%q is both public and signed. Public means no credential at all, which would "+
				"make the signature decorative", p.pattern)
		}
		if p.why == "" {
			t.Errorf("%q is signed and carries no reason", p.pattern)
		}
	}
}

// TestWritesRequireAtLeastOperator: no POST may be reachable by a viewer.
//
// Stated as a rule over the table rather than route by route, so a new mutation cannot be given
// viewer by accident. The two exceptions are named and each is a write *about the caller's own
// session*, not about the product's state.
func TestWritesRequireAtLeastOperator(t *testing.T) {
	allowed := map[string]string{
		"POST /login": "unauthenticated by necessity; throttled and origin-checked",
		"POST /login/sso": "begins the caller's own sign-in. It writes nothing in the product: one " +
			"short-lived cookie and a redirect. The state it puts in that cookie is what the " +
			"callback checks, which is why this half has to be a write at all",
		"POST /logout":           "ends the caller's own session",
		"POST /account/password": "changes the caller's own password, and re-verifies it first",
	}
	for _, p := range routePolicies {
		if !strings.HasPrefix(p.pattern, "POST ") {
			continue
		}
		if _, ok := allowed[p.pattern]; ok {
			continue
		}
		// A signed route carries no role because it has no session to carry one. It is not an
		// unguarded write: Guard verifies an HMAC over the body before the handler runs, and
		// refuses everything when no secret is configured. TestSignedRoutesAreTheOnesWeChose is
		// what keeps that set reviewed, and TestASignedRouteIsRefusedWithoutAValidSignature is
		// what proves the check exists.
		if p.signed {
			continue
		}
		if p.public {
			t.Errorf("%q is a public write and is not one of the reviewed exceptions", p.pattern)
			continue
		}
		if !p.need.AtLeast(model.RoleOperator) {
			t.Errorf("%q is a write reachable with %q. A viewer must not be able to change "+
				"anything: that is the whole content of the role.", p.pattern, p.need)
		}
	}
}

// TestLaunchingIsOperatorAndEditingIsAuthor pins the distinction the model exists to make.
//
// If these two ever collapse into one level, the product has lost the ability to say "you may
// re-run last night's job and not change what it does" — which is the request that motivated
// having four roles instead of two.
func TestLaunchingIsOperatorAndEditingIsAuthor(t *testing.T) {
	for pattern, want := range map[string]model.Role{
		"POST /jobs/{name}/launch":  model.RoleOperator,
		"POST /jobs/{name}/suspend": model.RoleOperator,
		"POST /jobs/{name}":         model.RoleAuthor,
		"POST /jobs":                model.RoleAuthor,
		"POST /jobs/{name}/delete":  model.RoleAuthor,
		"POST /credentials":         model.RoleAuthor,
		"POST /admin/accounts":      model.RoleAdmin,
	} {
		p, ok := policyFor(pattern)
		if !ok {
			t.Errorf("%q has no policy", pattern)
			continue
		}
		if p.need != want {
			t.Errorf("%q requires %q, want exactly %q", pattern, p.need, want)
		}
	}
	// An operator must not reach the authoring routes, and an author must reach them. Asserted
	// through the same function Guard calls, so the test cannot pass while Guard disagrees.
	operator := &model.Principal{Account: account("o", model.RoleOperator)}
	author := &model.Principal{Account: account("a", model.RoleAuthor)}
	if operator.Can(model.RoleAuthor) {
		t.Error("an operator satisfies the author requirement")
	}
	if !operator.Can(model.RoleOperator) || !author.Can(model.RoleOperator) {
		t.Error("the ordering is broken: an author must satisfy an operator requirement")
	}
}

// ---------------------------------------------------------------------------
// Behavioural: the guard against a real mux.
// ---------------------------------------------------------------------------

// stubMux registers no-op handlers for the given patterns and reports whether one was reached.
//
// The guard is what these tests exercise, so the handlers behind it are deliberately empty:
// wiring a real store in would mean a guard test failing because a fixture was incomplete, and
// "did the request get through" is the only thing being asserted.
func stubMux(patterns ...string) (*http.ServeMux, *bool) {
	reached := new(bool)
	mux := http.NewServeMux()
	for _, pattern := range patterns {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) {
			*reached = true
			w.WriteHeader(http.StatusOK)
		})
	}
	return mux, reached
}

func TestAnonymousRequestsAreRedirectedAndWritesRefused(t *testing.T) {
	s := guardServer(t, nil)
	mux, reached := stubMux("GET /jobs", "POST /jobs/{name}/launch")
	h := s.Guard(mux)
	defer func() {
		if *reached {
			t.Error("an anonymous request reached a handler")
		}
	}()

	// A read redirects to the form, and remembers where it was going.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs", nil))
	if rec.Code != http.StatusSeeOther {
		t.Errorf("anonymous GET /jobs = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/login") {
		t.Errorf("redirected to %q, want the login form", loc)
	}

	// A write is refused outright rather than redirected: replaying a POST after login would
	// perform an action the user did not re-confirm.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/jobs/x/launch", nil)
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Error("an anonymous launch returned 200")
	}
	if rec.Code == http.StatusSeeOther && strings.HasPrefix(rec.Header().Get("Location"), "/login") {
		t.Error("an anonymous POST was redirected to the login form; a write must be refused, " +
			"not queued behind a login it would then replay")
	}
}

// TestAnUnknownRouteIsRefusedNotServed proves the fail-closed default with a route the policy
// table has never heard of.
func TestAnUnknownRouteIsRefusedNotServed(t *testing.T) {
	s := guardServer(t, nil)
	mux := http.NewServeMux()
	var reached bool
	mux.HandleFunc("GET /brand-new-feature", func(http.ResponseWriter, *http.Request) { reached = true })

	rec := httptest.NewRecorder()
	s.Guard(mux).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/brand-new-feature", nil))

	if reached {
		t.Error("a route with no policy reached its handler; Guard must fail closed")
	}
	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "bug in krow") {
		t.Errorf("the refusal should say it is a bug rather than a permission problem: %q", rec.Body.String())
	}
}

// Audit SEC-22: a path no route matches is an ordinary 404 — not the "bug in krow" refusal above, which
// every stale bookmark and scanner used to reach, each one writing its chosen path to the log at Error.
func TestAPathNoRouteMatchesIsANotFound(t *testing.T) {
	s := guardServer(t, nil)
	mux, reached := stubMux("GET /jobs")
	rec := httptest.NewRecorder()
	s.Guard(mux).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/no/such/"+strings.Repeat("x", 4096), nil))
	if *reached {
		t.Fatal("an unrouted path reached a handler")
	}
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "bug in krow") {
		t.Error("an unrouted path was reported as a policy bug")
	}
	if got := boundedPath(strings.Repeat("x", 4096)); len(got) > 260 {
		t.Errorf("boundedPath kept %d bytes", len(got))
	}
}

// TestAViewerCannotReachAnAuthorRoute is the ordinary case, end to end through the guard.
func TestAViewerCannotReachAnAuthorRoute(t *testing.T) {
	id := newFakeIdentity()
	viewer := id.add("vera", model.RoleViewer)
	cookie, _ := id.session(viewer)
	s := guardServer(t, id)
	mux, reached := stubMux("GET /jobs/new")
	h := s.Guard(mux)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/jobs/new", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("viewer GET /jobs/new = %d, want 403", rec.Code)
	}
	if *reached {
		t.Error("the viewer's request reached the handler")
	}
	// The body names the missing level: "forbidden" alone sends someone to read logs.
	if !strings.Contains(rec.Body.String(), "author") {
		t.Errorf("the 403 does not name the role required: %q", rec.Body.String())
	}
}

// TestADisabledAccountWithALiveCookieIsAnonymous is the reason sessions are server-side.
//
// A self-contained token would still verify here, and the account would keep its access until
// the token expired. Revocation that only works at expiry is not revocation.
func TestADisabledAccountWithALiveCookieIsAnonymous(t *testing.T) {
	id := newFakeIdentity()
	acct := id.add("dana", model.RoleAuthor)
	cookie, _ := id.session(acct)
	s := guardServer(t, id)
	mux, reached := stubMux("GET /jobs/new")
	h := s.Guard(mux)

	// Works before, which is what makes the "after" meaningful.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/jobs/new", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	h.ServeHTTP(rec, req)
	if !*reached {
		t.Fatalf("the fixture could not reach the route before being disabled: %d", rec.Code)
	}
	*reached = false

	id.disable(acct)

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/jobs/new", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Errorf("a disabled account with a live cookie got %d, want a redirect to the login form", rec.Code)
	}
	if *reached {
		t.Error("a disabled account reached the handler")
	}
}

// ---------------------------------------------------------------------------
// CSRF
// ---------------------------------------------------------------------------

func TestAWriteWithoutACSRFTokenIsRefused(t *testing.T) {
	id := newFakeIdentity()
	acct := id.add("ana", model.RoleAuthor)
	cookie, csrfToken := id.session(acct)
	s := guardServer(t, id)
	mux, reached := stubMux("POST /jobs/{name}/delete")
	h := s.Guard(mux)

	for _, tc := range []struct {
		name   string
		token  string
		origin string
		want   int
	}{
		{name: "no token at all", origin: "http://krow.test", want: http.StatusForbidden},
		{name: "wrong token", token: "not-the-token", origin: "http://krow.test", want: http.StatusForbidden},
		{name: "right token, foreign origin", token: csrfToken, origin: "http://evil.example", want: http.StatusForbidden},
		{name: "right token, no origin header", token: csrfToken, want: http.StatusForbidden},
		// The passing case: correct token, same origin. Anything other than 403 means it got
		// past the guard — the handler's own outcome is not this test's business.
		{name: "right token, same origin", token: csrfToken, origin: "http://krow.test", want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			form := url.Values{}
			if tc.token != "" {
				form.Set(csrfField, tc.token)
			}
			// Deleting a definition is confirmed (see confirm.go), so the passing case has to
			// carry what the interstitial would have carried or it stops at the question
			// instead of at the handler. The refusing cases never get that far — CSRF is
			// checked first — and carrying it changes nothing for them.
			form.Set(confirmField, confirmToken([]byte(csrfToken), http.MethodPost, "/jobs/x/delete"))
			req := httptest.NewRequest(http.MethodPost, "/jobs/x/delete",
				strings.NewReader(form.Encode()))
			req.Host = "krow.test"
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})

			*reached = false
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if tc.want == 0 {
				if !*reached {
					t.Errorf("a correct token from the right origin was refused: %d %q",
						rec.Code, rec.Body.String())
				}
				return
			}
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d (body: %q)", rec.Code, tc.want, rec.Body.String())
			}
			if *reached {
				t.Error("the write reached the handler despite failing the CSRF check")
			}
		})
	}
}

// TestTheCSRFTokenIsAcceptedFromTheHTMXHeader: htmx posts do not always carry a body field, and
// a boundary that only reads the body would push someone to disable the check for fragments.
func TestTheCSRFTokenIsAcceptedFromTheHTMXHeader(t *testing.T) {
	id := newFakeIdentity()
	acct := id.add("hana", model.RoleAuthor)
	cookie, csrfToken := id.session(acct)
	s := guardServer(t, id)
	// The keyscan, which is what actually posts over htmx in this product — and, not by
	// coincidence, one of the routes that is not confirmed: it is a probe that writes nothing.
	// A confirmed route would fail here for the unrelated reason that a bodyless POST carries no
	// confirmation, which would make this test about the wrong thing.
	mux, reached := stubMux("POST /repositories/keyscan")
	h := s.Guard(mux)

	req := httptest.NewRequest(http.MethodPost, "/repositories/keyscan", nil)
	req.Host = "krow.test"
	req.Header.Set("Origin", "http://krow.test")
	req.Header.Set("X-CSRF-Token", csrfToken)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !*reached {
		t.Errorf("a token supplied in the X-CSRF-Token header was refused: %d %q",
			rec.Code, rec.Body.String())
	}
}

// TestSafeMethodsNeedNoToken. A GET that required a token would break every link and every
// bookmark, and a GET must not change anything anyway — which is a rule this product already
// holds ("every mutation is a POST").
func TestSafeMethodsNeedNoToken(t *testing.T) {
	id := newFakeIdentity()
	acct := id.add("gina", model.RoleViewer)
	cookie, _ := id.session(acct)
	s := guardServer(t, id)
	mux, reached := stubMux("GET /executions")
	h := s.Guard(mux)

	req := httptest.NewRequest(http.MethodGet, "/executions", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !*reached {
		t.Errorf("a GET with no CSRF token was refused: %d %q", rec.Code, rec.Body.String())
	}
}

// TestOpenRedirectIsRefused. The login form takes a `next` parameter, which is the standard way
// a phishing link is made to look genuine: a real host, a real login page, and a redirect to
// somewhere else afterwards.
func TestOpenRedirectIsRefused(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{in: "/jobs", want: "/jobs"},
		{in: "/definitions/abc?x=1", want: "/definitions/abc?x=1"},
		{in: "", want: "/"},
		{in: "https://evil.example/", want: "/"},
		{in: "//evil.example/", want: "/"},
		{in: "/\\evil.example", want: "/"},
		{in: "/login?next=/x", want: "/"},
		{in: "/x\r\nSet-Cookie: a=b", want: "/"},
		// A browser drops tab and newline from a URL, so each of these is //evil.example (SEC-39).
		{in: "/\t/evil.example", want: "/"},
		{in: "/\n/evil.example", want: "/"},
		{in: "/\x7f/evil.example", want: "/"},
		{in: "/\x00/evil.example", want: "/"},
	} {
		if got := safeNext(tc.in); got != tc.want {
			t.Errorf("safeNext(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Helpers: a fake identity store, so the guard is tested without a database.
// ---------------------------------------------------------------------------

func guardServer(t *testing.T, id IdentityStore) *Server {
	t.Helper()
	s := &Server{
		Logger:   slog.New(slog.DiscardHandler),
		Identity: id,
		Throttle: auth.NewThrottle(),
	}
	if id == nil {
		// A store that resolves nothing: every request is anonymous. Guard still needs a
		// non-nil Identity, because nil means "authentication disabled".
		s.Identity = newFakeIdentity()
	}
	return s
}

type fakeIdentity struct {
	accounts map[string]model.Account
	sessions map[string]store.Session
	// orgs is every account's memberships, the same for all of them: nil, the default, is none.
	orgs map[string]model.Role
	// touched is the expiry the last TouchSession wrote.
	touched time.Time
}

func newFakeIdentity() *fakeIdentity {
	return &fakeIdentity{
		accounts: map[string]model.Account{},
		sessions: map[string]store.Session{},
	}
}

func (f *fakeIdentity) add(username string, role model.Role) model.Account {
	a := account(username, role)
	f.accounts[a.UID] = a
	return a
}

// account builds one. UID is on the embedded ObjectMeta, so it cannot be set in the outer
// literal — a small thing, and the reason this helper exists rather than being inlined.
func account(username string, role model.Role) model.Account {
	a := model.Account{Username: username, Role: role, Source: model.AccountLocal}
	a.UID = "acct-" + username
	return a
}

func (f *fakeIdentity) disable(a model.Account) {
	a.Disabled = true
	f.accounts[a.UID] = a
}

// session returns the cookie value and the CSRF token, mirroring what signIn does: the store
// holds the *hash*, so a test that stored the raw token would be testing a different lookup than
// production uses.
func (f *fakeIdentity) session(a model.Account) (cookie, csrfToken string) {
	cookie, _ = auth.NewToken()
	csrfToken, _ = auth.NewToken()
	f.sessions[auth.HashToken(cookie)] = store.Session{
		TokenHash: auth.HashToken(cookie), AccountID: a.UID, CSRFToken: csrfToken,
		ExpiresAt: time.Now().Add(time.Hour), LastSeenAt: time.Now(), CreatedAt: time.Now(),
	}
	return cookie, csrfToken
}

func (f *fakeIdentity) SessionByHash(_ context.Context, hash string) (store.Session, error) {
	s, ok := f.sessions[hash]
	if !ok {
		return store.Session{}, store.ErrNoAccount
	}
	return s, nil
}

func (f *fakeIdentity) AccountByID(_ context.Context, id string) (model.Account, error) {
	a, ok := f.accounts[id]
	if !ok {
		return model.Account{}, store.ErrNoAccount
	}
	return a, nil
}

func (f *fakeIdentity) MembershipsOf(context.Context, string) (map[string]model.Role, error) {
	out := map[string]model.Role{}
	for org, role := range f.orgs {
		out[org] = role
	}
	return out, nil
}

func (f *fakeIdentity) TouchSession(_ context.Context, hash string, expires time.Time) error {
	f.touched = expires
	return nil
}

// The rest of IdentityStore, unused by these tests. Present because the interface is what the
// guard depends on, and a partial implementation would not compile.
func (f *fakeIdentity) AccountByUsername(context.Context, string) (model.Account, error) {
	return model.Account{}, store.ErrNoAccount
}
func (f *fakeIdentity) AccountBySubject(context.Context, string) (model.Account, error) {
	return model.Account{}, store.ErrNoAccount
}
func (f *fakeIdentity) BindSubject(context.Context, string, string) error     { return nil }
func (f *fakeIdentity) ListAccounts(context.Context) ([]model.Account, error) { return nil, nil }
func (f *fakeIdentity) CountAdmins(context.Context) (int, error)              { return 1, nil }
func (f *fakeIdentity) CreateAccount(_ context.Context, a model.Account) (model.Account, error) {
	return a, nil
}
func (f *fakeIdentity) UpdateAccount(context.Context, model.Account) error { return nil }
func (f *fakeIdentity) SetPassword(context.Context, string, string) error  { return nil }
func (f *fakeIdentity) TouchLogin(context.Context, string) error           { return nil }
func (f *fakeIdentity) DeleteAccount(context.Context, string) error        { return nil }
func (f *fakeIdentity) ListOrganisations(context.Context) ([]model.Organisation, error) {
	return nil, nil
}
func (f *fakeIdentity) OrganisationByName(context.Context, string) (model.Organisation, error) {
	return model.Organisation{}, store.ErrNoAccount
}
func (f *fakeIdentity) CreateOrganisation(_ context.Context, o model.Organisation) (model.Organisation, error) {
	return o, nil
}
func (f *fakeIdentity) DeleteOrganisation(context.Context, string) error       { return nil }
func (f *fakeIdentity) SetMembership(context.Context, model.Membership) error  { return nil }
func (f *fakeIdentity) RemoveMembership(context.Context, string, string) error { return nil }
func (f *fakeIdentity) MembersOf(context.Context, string) ([]model.Membership, error) {
	return nil, nil
}
func (f *fakeIdentity) CreateSession(context.Context, string, string, string, time.Time, string, string) error {
	return nil
}
func (f *fakeIdentity) DeleteSession(_ context.Context, hash string) error {
	delete(f.sessions, hash)
	return nil
}
func (f *fakeIdentity) TrimSessions(context.Context, string, string) (int64, error) { return 0, nil }
func (f *fakeIdentity) DeleteSessionsOf(context.Context, string) (int64, error)     { return 0, nil }

func contains(list []string, want string) bool {
	return slices.Contains(list, want)
}

// registeredPatterns extracts every route pattern the package registers on its mux.
//
// Read out of the source rather than out of http.ServeMux, which does not expose its patterns.
// The alternative was threading a recorder through all twenty-five registration calls, and a
// source scan has a property that is worth more here: it reads the *registration statements*,
// which are the thing a developer adds when they add a route. A recorder could be bypassed by
// registering on the mux directly; a grep over `mux.Handle` cannot be.
//
// Same technique as secretwrite.TestSecretTypesAppearOnlyInThisPackage and
// TestOnlyTheResolverWritesAResolvedSecretName — walk the tree, compare against a committed set.
func registeredPatterns(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package directory: %v", err)
	}
	// Both forms: HandleFunc for handlers, Handle for the asset file server.
	re := regexp.MustCompile(`mux\.Handle(?:Func)?\(\s*"([^"]+)"`)
	var out []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		for _, m := range re.FindAllStringSubmatch(string(body), -1) {
			out = append(out, m[1])
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// TestAnOversizedBodyIsCappedBeforeAnyHandlerParsesIt is audit SEC-3.
//
// Without the cap, ParseForm read up to Go's 10 MB default per request, allocated before any
// validation looked at a byte — an unauthenticated memory bill. With it, the reader itself
// refuses at 2 MiB; the handler behind the guard must never see the request succeed.
func TestAnOversizedBodyIsCappedBeforeAnyHandlerParsesIt(t *testing.T) {
	s := guardServer(t, nil)
	s.Identity = nil // authentication off: the cap must hold in the most permissive mode too
	mux := http.NewServeMux()
	reached := false
	mux.HandleFunc("POST /jobs", func(w http.ResponseWriter, r *http.Request) {
		reached = true
		if err := r.ParseForm(); err != nil {
			// This is the expected path: the guard capped the reader and the parse refuses.
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	h := s.Guard(mux)

	body := strings.NewReader("snippetContent=" + strings.Repeat("a", 3<<20))
	r := httptest.NewRequest(http.MethodPost, "/jobs", body)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if w.Code == http.StatusOK {
		t.Fatalf("a 3 MiB form body was parsed successfully; the request cap is not applied")
	}
	_ = reached // reaching the handler is fine — parsing the oversized body is not
}
