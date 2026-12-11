package ui

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// With authentication disabled — which is the DEFAULT — the chrome must not offer a link to a screen
// whose handler needs the identity store.
func TestAuthDisabledDoesNotOfferAdminLinks(t *testing.T) {
	s := &Server{Logger: slog.New(slog.DiscardHandler)}
	n := s.nav(httptest.NewRequest(http.MethodGet, "/", nil), "x", "")

	if n.AuthEnabled {
		t.Fatal("AuthEnabled with a nil Identity")
	}
	// Can stays true, and that is correct: it answers "is this permitted", and with authentication
	// disabled Guard permits everything. The question the chrome has to ask is different — does the
	// screen exist at all — and conflating the two is what produced the crash.
	if !n.Can("admin") {
		t.Error("Can(admin) is false with authentication disabled; it must agree with Guard, " +
			"which passes everything through")
	}
	if n.HasIdentity() {
		t.Error("HasIdentity is true with a nil Identity store")
	}

	// The assertion that matters is the rendered output, not the predicate.
	var out strings.Builder
	if err := NextLayout(n).Render(context.Background(), &out); err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.Contains(out.String(), "/admin/accounts") {
		t.Error("the chrome renders a link to /admin/accounts with authentication disabled, " +
			"where that handler has no identity store")
	}
	// And with identity present, the link comes back — otherwise this test would pass by hiding
	// the feature entirely.
	withAuth := Nav{AuthEnabled: true, Principal: &model.Principal{Account: account("a", model.RoleAdmin)}}
	out.Reset()
	if err := NextLayout(withAuth).Render(context.Background(), &out); err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(out.String(), "/admin/accounts") {
		t.Error("an admin with identity enabled sees no Admin link")
	}
}

// And the handler itself must refuse rather than panic, because a URL can be typed.
func TestAdminScreensRefuseWhenIdentityIsAbsent(t *testing.T) {
	s := &Server{Logger: slog.New(slog.DiscardHandler)}
	for _, path := range []string{"/admin/accounts", "/admin/organisations", "/account"} {
		t.Run(path, func(t *testing.T) {
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("panicked with a nil Identity: %v", p)
				}
			}()
			rec := httptest.NewRecorder()
			s.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code == http.StatusOK {
				t.Errorf("%s returned 200 with no identity store", path)
			}
			if !strings.Contains(strings.ToLower(rec.Body.String()), "authentication") {
				t.Errorf("%s did not explain that authentication is disabled: %q", path, rec.Body.String())
			}
		})
	}
}
