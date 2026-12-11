package ui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/oidc"
)

// signOutProvider discovers a Provider whose end session endpoint is the given one.
func signOutProvider(t *testing.T, endSession string) *oidc.Provider {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		doc := map[string]any{
			"issuer":                 srv.URL,
			"authorization_endpoint": srv.URL + "/authorize",
			"token_endpoint":         srv.URL + "/token",
		}
		if endSession != "" {
			doc["end_session_endpoint"] = endSession
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(srv.Close)
	p, err := oidc.Discover(t.Context(), oidc.Config{
		Issuer: srv.URL, ClientID: "krow", ClientSecret: "s3cret",
		RedirectURL: "https://krow.example.com/login/sso/callback",
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	return p
}

// signOutThrough posts /logout and follows the redirect to the login page, through Guard, because the
// principal this depends on is put in the context by Guard: calling the handler directly would test a
// request the process cannot produce. cookie and csrf may be empty, for a stale or absent session.
func signOutThrough(t *testing.T, s *Server, cookie, csrf string) (location, page string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("GET /login", s.loginForm)
	h := s.Guard(mux)

	req := httptest.NewRequest(http.MethodPost, "/logout",
		strings.NewReader(url.Values{"csrf_token": {csrf}}.Encode()))
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://"+req.Host)
	req.AddCookie(&http.Cookie{Name: s.cookieName(), Value: cookie})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /logout = %d, want a redirect:\n%s", rec.Code, rec.Body)
	}
	location = rec.Header().Get("Location")

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, location, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d:\n%s", location, rec.Code, rec.Body)
	}
	return location, rec.Body.String()
}

const signOutLinkText = "Sign out of the provider too"

// TestAFederatedSignOutOffersTheProviderAndEndsTheKrowSession is the reported behaviour: "Sign in" right
// after "Sign out" asked for nothing, because the provider's session was still alive and no screen said
// so. krow's own session must be gone whatever else happens, since the link is only an offer.
func TestAFederatedSignOutOffersTheProviderAndEndsTheKrowSession(t *testing.T) {
	id := newFakeIdentity()
	a := id.add("jdoe", model.RoleViewer)
	a.Source = model.AccountOIDC
	id.accounts[a.UID] = a
	cookie, csrf := id.session(a)

	s := guardServer(t, id)
	s.SSO = signOutProvider(t, "https://login.example.com/logout")

	location, page := signOutThrough(t, s, cookie, csrf)
	if location != "/login?reason=signedout-sso" {
		t.Errorf("redirected to %q", location)
	}
	if !strings.Contains(page, signOutLinkText) ||
		!strings.Contains(page, `href="https://login.example.com/logout?client_id=krow"`) {
		t.Errorf("the page does not offer the provider's sign-out:\n%s", page)
	}
	if !strings.Contains(page, "still signed in at your provider") {
		t.Errorf("the page does not say the provider's session is alive:\n%s", page)
	}
	if strings.Contains(page, "id_token_hint") {
		t.Errorf("the link carries a token krow does not keep:\n%s", page)
	}
	if len(id.sessions) != 0 {
		t.Errorf("the krow session outlived the sign-out: %d left", len(id.sessions))
	}
}

// TestOnlyAFederatedSignOutMentionsTheProvider walks the three ways the plain sentence is the true one.
func TestOnlyAFederatedSignOutMentionsTheProvider(t *testing.T) {
	t.Run("a local account on an instance with a provider", func(t *testing.T) {
		id := newFakeIdentity()
		cookie, csrf := id.session(id.add("admin", model.RoleAdmin))
		s := guardServer(t, id)
		s.SSO = signOutProvider(t, "https://login.example.com/logout")
		assertPlainSignOut(t, s, cookie, csrf)
	})
	t.Run("a federated account at a provider that publishes no endpoint", func(t *testing.T) {
		id := newFakeIdentity()
		a := id.add("jdoe", model.RoleViewer)
		a.Source = model.AccountOIDC
		id.accounts[a.UID] = a
		cookie, csrf := id.session(a)
		s := guardServer(t, id)
		s.SSO = signOutProvider(t, "")
		assertPlainSignOut(t, s, cookie, csrf)
	})
	t.Run("a stale cookie, which resolves to nobody", func(t *testing.T) {
		s := guardServer(t, nil)
		s.SSO = signOutProvider(t, "https://login.example.com/logout")
		assertPlainSignOut(t, s, "no-such-session", "")
	})
}

func assertPlainSignOut(t *testing.T, s *Server, cookie, csrf string) {
	t.Helper()
	location, page := signOutThrough(t, s, cookie, csrf)
	if location != "/login?reason=signedout" {
		t.Errorf("redirected to %q", location)
	}
	if strings.Contains(page, signOutLinkText) || strings.Contains(page, "still signed in") {
		t.Errorf("the page talks about a provider session this account does not have:\n%s", page)
	}
}

// TestACraftedReasonCannotClaimAProviderSession: the reason is a query string anybody can write. On an
// instance with no provider it must not say somebody is still signed in to one, and on one with a
// provider it can only show the link that instance would have shown anyway.
func TestACraftedReasonCannotClaimAProviderSession(t *testing.T) {
	s := guardServer(t, nil)
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/login?reason=signedout-sso&href=https://evil.example.com", nil)
	s.loginForm(rec, r)
	body := rec.Body.String()
	if strings.Contains(body, "still signed in") || strings.Contains(body, signOutLinkText) {
		t.Errorf("no provider is configured and the page claims one:\n%s", body)
	}
	if !strings.Contains(body, "Signed out.") {
		t.Errorf("the fallback sentence is missing:\n%s", body)
	}
	if strings.Contains(body, "evil.example.com") {
		t.Errorf("the query string reached the page:\n%s", body)
	}
}
