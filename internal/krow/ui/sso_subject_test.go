package ui

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/oidc"
)

// Audit SEC-18: a single sign-on account is its provider's subject, not the handle derived from its
// claims. These run against the real store, because the property lives in a column and a unique index
// — a fake would prove the handler calls the right method, not that the database refuses the second
// subject.

func subjectServer(t *testing.T) *Server {
	t.Helper()
	return &Server{
		Logger:     slog.New(slog.DiscardHandler),
		Identity:   scopedStore(t),
		SSOMapping: SSOConfig{GroupsClaim: "groups", DefaultRole: model.RoleViewer},
	}
}

func signInClaims(sub, preferred string) oidc.Claims {
	return oidc.Claims{Subject: sub, PreferredUsername: preferred, Raw: map[string]any{}}
}

// The scenario the finding names: two people the provider keeps apart whose handles sanitise to the
// same string. Before, the second landed in the first one's account with its memberships.
func TestTwoSubjectsWhoseHandlesCollideNeverShareAnAccount(t *testing.T) {
	s := subjectServer(t)
	req := httptest.NewRequest("GET", "/", nil)

	first, err := s.accountFor(req, signInClaims("subject-1", "a.b+x"))
	if err != nil {
		t.Fatalf("first sign-in: %v", err)
	}
	if first.Username != "a.b-x" {
		t.Fatalf("handle = %q, want a.b-x (the test depends on the two colliding)", first.Username)
	}
	_, err = s.accountFor(req, signInClaims("subject-2", "A.B x"))
	if err == nil {
		t.Fatal("a second subject signed in to the first one's account")
	}
	if !strings.Contains(err.Error(), "another identity already uses that username") {
		t.Errorf("refusal does not say why: %v", err)
	}
}

// The account follows the subject, not the handle: a user renamed at the provider keeps their account,
// and its name — which the archive and the Activity Stream attribute launches to — does not change.
func TestARenamedUserKeepsTheirAccount(t *testing.T) {
	s := subjectServer(t)
	req := httptest.NewRequest("GET", "/", nil)

	before, err := s.accountFor(req, signInClaims("subject-1", "ada"))
	if err != nil {
		t.Fatalf("first sign-in: %v", err)
	}
	after, err := s.accountFor(req, signInClaims("subject-1", "ada.lovelace"))
	if err != nil {
		t.Fatalf("sign-in after a rename: %v", err)
	}
	if after.UID != before.UID || after.Username != "ada" {
		t.Errorf("after a rename: account %s %q, want %s %q", after.UID, after.Username, before.UID, "ada")
	}
}

// An account created before krow stored subjects is bound by the first subject that signs in with its
// handle — and only by that one.
func TestALegacyAccountIsBoundOnceThenClosed(t *testing.T) {
	s := subjectServer(t)
	ctx := context.Background()
	req := httptest.NewRequest("GET", "/", nil)
	legacy, err := s.Identity.CreateAccount(ctx, model.Account{
		Username: "grace", Source: model.AccountOIDC, Role: model.RoleViewer,
	})
	if err != nil {
		t.Fatalf("seed legacy account: %v", err)
	}

	got, err := s.accountFor(req, signInClaims("subject-g", "grace"))
	if err != nil {
		t.Fatalf("first sign-in after the upgrade: %v", err)
	}
	if got.UID != legacy.UID {
		t.Fatalf("the legacy account was not adopted: got %s, want %s", got.UID, legacy.UID)
	}
	stored, err := s.Identity.AccountBySubject(ctx, "subject-g")
	if err != nil || stored.UID != legacy.UID {
		t.Fatalf("the subject was not bound: %v %+v", err, stored)
	}
	if _, err := s.accountFor(req, signInClaims("subject-other", "grace")); err == nil {
		t.Fatal("a second subject took a bound legacy account")
	}
}

// An email the provider explicitly says is unverified cannot name an account; an absent
// email_verified is accepted, because several providers never send it.
func TestAnUnverifiedEmailCannotClaimAHandle(t *testing.T) {
	s := subjectServer(t)
	req := httptest.NewRequest("GET", "/", nil)
	no, yes := false, true

	c := oidc.Claims{Subject: "subject-e", Email: "victim@example.com", EmailVerified: &no, Raw: map[string]any{}}
	if _, err := s.accountFor(req, c); err == nil || !strings.Contains(err.Error(), "not verified") {
		t.Fatalf("an unverified email named an account: %v", err)
	}
	c.EmailVerified = &yes
	if _, err := s.accountFor(req, c); err != nil {
		t.Fatalf("a verified email was refused: %v", err)
	}
	c = oidc.Claims{Subject: "subject-f", Email: "absent@example.com", Raw: map[string]any{}}
	if _, err := s.accountFor(req, c); err != nil {
		t.Fatalf("an email with no email_verified claim was refused: %v", err)
	}
	// Unverified, but the handle comes from preferred_username: the email is not what names the account.
	c = oidc.Claims{Subject: "subject-h", PreferredUsername: "hopper", Email: "x@example.com", EmailVerified: &no, Raw: map[string]any{}}
	if _, err := s.accountFor(req, c); err != nil {
		t.Fatalf("an unverified email blocked a handle it does not name: %v", err)
	}
}

// A local account is never adopted, subject or not — unchanged, and kept here beside the rest of the rule.
func TestALocalAccountIsStillNeverAdoptedBySSO(t *testing.T) {
	s := subjectServer(t)
	if _, err := s.Identity.CreateAccount(context.Background(), model.Account{
		Username: "admin", Source: model.AccountLocal, Role: model.RoleAdmin,
		PasswordHash: "$argon2id$v=19$m=65536,t=3,p=2$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA",
	}); err != nil {
		t.Fatalf("seed local admin: %v", err)
	}
	if _, err := s.accountFor(httptest.NewRequest("GET", "/", nil), signInClaims("subject-a", "admin")); err == nil {
		t.Fatal("SSO adopted the local admin")
	}
}
