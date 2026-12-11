package oidc_test

import (
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"krow/internal/krow/oidc"
)

// What has to hold for the trust argument in the package comment to be sound.
//
// The ID token's signature is deliberately not checked — OIDC Core 3.1.3.7 permits that for the
// authorization-code flow, because the token arrives over TLS from the token endpoint. Everything
// that argument rests on is asserted here: the endpoint must be https, the code flow must be the
// only flow, and the four claims TLS *cannot* vouch for must be checked.

// stubProvider is an OIDC provider in about forty lines.
type stubProvider struct {
	server *httptest.Server
	// claims is what the id_token will carry, so a test can make one wrong.
	claims map[string]any
	// lastForm is what krow POSTed to the token endpoint.
	lastForm url.Values
	lastAuth string
}

func newStub(t *testing.T) *stubProvider {
	t.Helper()
	s := &stubProvider{}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{
			"issuer":                 s.server.URL,
			"authorization_endpoint": s.server.URL + "/authorize",
			"token_endpoint":         s.server.URL + "/token",
			"end_session_endpoint":   s.server.URL + "/logout",
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		s.lastForm = r.PostForm
		s.lastAuth = r.Header.Get("authorization")
		writeJSON(w, map[string]any{"id_token": idToken(s.claims)})
	})
	s.server = httptest.NewServer(mux)
	t.Cleanup(s.server.Close)
	return s
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// idToken builds an unsigned JWT. Unsigned on purpose: the signature is not what this package
// trusts, and a test that signed one would be testing a check that does not exist.
func idToken(claims map[string]any) string {
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	body, _ := json.Marshal(claims)
	return head + "." + base64.RawURLEncoding.EncodeToString(body) + ".not-a-signature"
}

// discover wires a Provider against the stub. httptest serves plain HTTP on 127.0.0.1, which
// requireHTTPS permits precisely so that this is testable — a loopback provider is not reachable by
// a network attacker.
func discover(t *testing.T, s *stubProvider) *oidc.Provider {
	t.Helper()
	p, err := oidc.Discover(t.Context(), oidc.Config{
		Issuer:       s.server.URL,
		ClientID:     "krow",
		ClientSecret: "s3cret",
		RedirectURL:  "https://krow.example.com/login/sso/callback",
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	return p
}

func validClaims(s *stubProvider, nonce string) map[string]any {
	return map[string]any{
		"iss":                s.server.URL,
		"aud":                "krow",
		"exp":                time.Now().Add(time.Hour).Unix(),
		"sub":                "8f2c-uuid",
		"nonce":              nonce,
		"preferred_username": "jdoe",
		"name":               "J. Doe",
		"email":              "jdoe@example.com",
		"groups":             []any{"developers", "platform-sre"},
	}
}

// TestTheAuthorizationRequestIsACodeFlowWithPKCE.
//
// Three things, and each one is load-bearing rather than conventional. `response_type=code` is what
// makes the token arrive over TLS instead of in a URL. `state` is what ties the callback to this
// browser. `code_challenge_method=S256` is what makes a stolen code unusable — and it must never be
// `plain`, which would be offering the downgrade rather than the protection.
func TestTheAuthorizationRequestIsACodeFlowWithPKCE(t *testing.T) {
	p := discover(t, newStub(t))
	start, err := p.AuthCodeURL()
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	u, err := url.Parse(start.URL)
	if err != nil {
		t.Fatalf("parse the authorization URL: %v", err)
	}
	q := u.Query()
	for field, want := range map[string]string{
		"response_type":         "code",
		"client_id":             "krow",
		"redirect_uri":          "https://krow.example.com/login/sso/callback",
		"code_challenge_method": "S256",
	} {
		if q.Get(field) != want {
			t.Errorf("%s = %q, want %q", field, q.Get(field), want)
		}
	}
	if !strings.Contains(q.Get("scope"), "openid") {
		t.Errorf("scope = %q, want it to include openid — without it this is not OIDC at all",
			q.Get("scope"))
	}
	if q.Get("state") == "" || q.Get("nonce") == "" || q.Get("code_challenge") == "" {
		t.Error("the authorization request is missing state, nonce or the PKCE challenge")
	}
	if start.State == "" || start.Nonce == "" || start.Verifier == "" {
		t.Error("the caller was given nothing to compare the callback against")
	}
	// The verifier must not travel in the front channel — that is the whole of PKCE.
	if strings.Contains(start.URL, start.Verifier) {
		t.Error("the PKCE verifier is in the authorization URL; only its hash may be")
	}
}

// TestTheCodeIsExchangedWithTheClientSecretAndTheVerifier.
func TestTheCodeIsExchangedWithTheClientSecretAndTheVerifier(t *testing.T) {
	s := newStub(t)
	p := discover(t, s)
	start, _ := p.AuthCodeURL()
	s.claims = validClaims(s, start.Nonce)

	claims, err := p.Exchange(t.Context(), "the-code", start)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if s.lastForm.Get("grant_type") != "authorization_code" {
		t.Errorf("grant_type = %q", s.lastForm.Get("grant_type"))
	}
	if s.lastForm.Get("code_verifier") != start.Verifier {
		t.Error("the PKCE verifier did not reach the token endpoint, so PKCE is decoration")
	}
	// client_secret_basic: in a header rather than in the body, so a proxy that logs form
	// parameters does not log the secret.
	if !strings.HasPrefix(s.lastAuth, "Basic ") {
		t.Errorf("authorization = %q, want client_secret_basic", s.lastAuth)
	}
	if s.lastForm.Get("client_secret") != "" {
		t.Error("the client secret was sent in the body as well as the header")
	}
	if claims.PreferredUsername != "jdoe" || claims.Email != "jdoe@example.com" {
		t.Errorf("claims = %+v", claims)
	}
}

// TestATokenForSomebodyElseIsRefused is the set of checks TLS cannot make.
//
// A token can arrive over a perfectly authentic connection and still be the wrong token: minted for
// another client, expired, replayed from a different login, or issued by something else entirely.
// These four are why the signature not being checked does not mean nothing is checked.
func TestATokenForSomebodyElseIsRefused(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(m map[string]any)
		mentions string
	}{
		{name: "another audience", mentions: "not for this client",
			mutate: func(m map[string]any) { m["aud"] = "some-other-app" }},
		{name: "expired", mentions: "expired",
			mutate: func(m map[string]any) { m["exp"] = time.Now().Add(-time.Minute).Unix() }},
		{name: "a replayed nonce", mentions: "does not match this sign-in",
			mutate: func(m map[string]any) { m["nonce"] = "somebody-else's-login" }},
		{name: "another issuer", mentions: "issued by",
			mutate: func(m map[string]any) { m["iss"] = "https://evil.example.com" }},
		{name: "no subject", mentions: "no subject",
			mutate: func(m map[string]any) { delete(m, "sub") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStub(t)
			p := discover(t, s)
			start, _ := p.AuthCodeURL()
			s.claims = validClaims(s, start.Nonce)
			tc.mutate(s.claims)

			_, err := p.Exchange(t.Context(), "the-code", start)
			if err == nil {
				t.Fatal("the token was accepted")
			}
			if !strings.Contains(err.Error(), tc.mentions) {
				t.Errorf("the refusal does not say %q: %v", tc.mentions, err)
			}
		})
	}
}

// TestAnAudienceListIsAccepted: `aud` may be a string or an array, and a provider that switches
// shapes must not take sign-in down.
func TestAnAudienceListIsAccepted(t *testing.T) {
	s := newStub(t)
	p := discover(t, s)
	start, _ := p.AuthCodeURL()
	s.claims = validClaims(s, start.Nonce)
	s.claims["aud"] = []any{"another-client", "krow"}

	if _, err := p.Exchange(t.Context(), "the-code", start); err != nil {
		t.Fatalf("an aud array containing this client was refused: %v", err)
	}
}

// TestAPlaintextIssuerIsRefused is the check the whole trust argument rests on.
//
// Reading an unverified JWT off an unauthenticated connection is exactly what OIDC Core 3.1.3.7 does
// *not* permit, so this is a startup failure rather than a warning.
func TestAPlaintextIssuerIsRefused(t *testing.T) {
	_, err := oidc.Discover(t.Context(), oidc.Config{
		Issuer:       "http://login.example.com",
		ClientID:     "krow",
		ClientSecret: "s3cret",
		RedirectURL:  "https://krow.example.com/login/sso/callback",
	})
	if err == nil {
		t.Fatal("a plaintext issuer was accepted")
	}
	if !strings.Contains(err.Error(), "https") {
		t.Errorf("the refusal does not explain itself: %v", err)
	}
}

// TestAMismatchedIssuerInTheDocumentIsRefused.
//
// This is the check that makes every later `iss` comparison mean anything: without it, a
// misconfigured URL would silently anchor the whole flow to whatever answered.
func TestAMismatchedIssuerInTheDocumentIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{
			"issuer":                 "https://somewhere.else",
			"authorization_endpoint": "https://somewhere.else/authorize",
			"token_endpoint":         "https://somewhere.else/token",
		})
	}))
	defer srv.Close()

	_, err := oidc.Discover(t.Context(), oidc.Config{
		Issuer: srv.URL, ClientID: "krow", ClientSecret: "s3cret",
		RedirectURL: "https://krow.example.com/login/sso/callback",
	})
	if err == nil {
		t.Fatal("a discovery document declaring a different issuer was accepted")
	}
	if !strings.Contains(err.Error(), "must match") {
		t.Errorf("the refusal does not explain itself: %v", err)
	}
}

// TestTheUsernameIsStableAndLegible.
//
// Stability is the property that matters: the same claim must produce the same handle on every
// login, or a person quietly acquires a second account with different permissions. Legibility is
// second — a screen full of UUIDs is a screen nobody can audit — which is why sub is the last resort
// and not the first.
func TestTheUsernameIsStableAndLegible(t *testing.T) {
	cases := []struct {
		name   string
		claim  string
		claims map[string]any
		want   string
	}{
		{name: "preferred_username wins", want: "jdoe",
			claims: map[string]any{"preferred_username": "jdoe", "email": "j@x.com", "sub": "uuid"}},
		{name: "email when there is no preferred_username", want: "j.doe-tag-example.com",
			claims: map[string]any{"email": "J.Doe+tag@example.com", "sub": "uuid"}},
		{name: "sub as the last resort", want: "8f2c-1234",
			claims: map[string]any{"sub": "8f2c-1234"}},
		{name: "a configured claim beats all of them", claim: "upn", want: "jdoe-corp.example",
			claims: map[string]any{"upn": "jdoe@corp.example", "preferred_username": "wrong"}},
		{name: "a claim that sanitises to nothing falls through", want: "uuid",
			claims: map[string]any{"preferred_username": "///", "sub": "uuid"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := claimsFrom(t, tc.claims)
			if got := c.Username(tc.claim); got != tc.want {
				t.Errorf("username = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestGroupsAreReadInBothShapes: providers emit a list or a delimited string, and guessing one
// means every user silently lands on the default role.
func TestGroupsAreReadInBothShapes(t *testing.T) {
	for _, raw := range []any{
		[]any{"developers", "platform-sre"},
		"developers platform-sre",
		"developers,platform-sre",
	} {
		c := claimsFrom(t, map[string]any{"sub": "u", "groups": raw})
		got := c.Groups("groups")
		if strings.Join(got, "|") != "developers|platform-sre" {
			t.Errorf("groups from %v = %v", raw, got)
		}
	}
}

// claimsFrom runs a claim set through a real exchange, so the test exercises the decode path rather
// than a constructor that does not exist in production.
func claimsFrom(t *testing.T, claims map[string]any) oidc.Claims {
	t.Helper()
	s := newStub(t)
	p := discover(t, s)
	start, _ := p.AuthCodeURL()
	full := validClaims(s, start.Nonce)
	// Only the identity claims are replaced; iss/aud/exp stay valid, because this is not what is
	// under test here.
	delete(full, "preferred_username")
	delete(full, "email")
	delete(full, "name")
	delete(full, "groups")
	maps.Copy(full, claims)
	s.claims = full
	got, err := p.Exchange(t.Context(), "the-code", start)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	return got
}

// discoverWithEndSession wires a Provider against a discovery document declaring the given end
// session endpoint. "" leaves the key out, which is what a provider without one publishes.
func discoverWithEndSession(t *testing.T, endSession string) *oidc.Provider {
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
		writeJSON(w, doc)
	}))
	t.Cleanup(srv.Close)
	p, err := oidc.Discover(t.Context(), oidc.Config{
		Issuer: srv.URL, ClientID: "krow app", ClientSecret: "s3cret",
		RedirectURL: "https://krow.example.com/login/sso/callback",
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	return p
}

// TestTheSignOutLinkCarriesTheClientAndNoToken: client_id is how a provider knows which application is
// asking when there is no id_token_hint, and neither of the other two parameters may appear, because
// one needs a token krow does not keep and the other needs a registration most installs have not made.
func TestTheSignOutLinkCarriesTheClientAndNoToken(t *testing.T) {
	cases := map[string]struct{ endpoint, want string }{
		"plain":         {"https://login.example.com/logout", "https://login.example.com/logout?client_id=krow+app"},
		"keeps a query": {"https://login.example.com/logout?tenant=a", "https://login.example.com/logout?tenant=a&client_id=krow+app"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := discoverWithEndSession(t, tc.endpoint).SignOutURL(); got != tc.want {
				t.Errorf("SignOutURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAnEndSessionEndpointThatCannotBeLinkedIsDropped: this value ends up as an href on the login page,
// so a discovery document must not be able to put a script or a plaintext URL there. Dropped rather than
// refused, because Discover succeeding here is half of what is being asserted: an optional link is not
// worth taking sign-in away from an install it works for.
func TestAnEndSessionEndpointThatCannotBeLinkedIsDropped(t *testing.T) {
	for _, endpoint := range []string{
		"",
		"http://login.example.com/logout",
		"javascript:alert(document.cookie)",
		"data:text/html,x",
		"//login.example.com/logout",
	} {
		t.Run(endpoint, func(t *testing.T) {
			if got := discoverWithEndSession(t, endpoint).SignOutURL(); got != "" {
				t.Errorf("SignOutURL() = %q, want none", got)
			}
		})
	}
}
