package ui

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// hookServer is a Server with just enough wired to reach the webhook: Guard verifies the signature,
// the applier records what it was asked to launch.
func hookServer(t *testing.T, secret string, app *recordingApplier) (*Server, http.Handler) {
	t.Helper()
	s := &Server{
		Logger:           slog.New(slog.DiscardHandler),
		WebhookSecret:    secret,
		DefaultNamespace: "krow-jobs",
		Defs:             nil,
		Applier:          app,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /hooks/github/{definition}", s.githubHook)
	return s, s.Guard(mux)
}

// recordingApplier is the boundary the webhook writes through. It records rather than acts, because
// the property under test is *what krow decided*, not what a cluster did with it.
type recordingApplier struct {
	launches   []string
	launchedBy []string
	cancelled  []string
	runIDs     []string
	parameters []int
	options    []int
	// revisions is what each launch was told to check out, "" for the definition's own pinned
	// revision. Recorded because it is the one field a forge delivery can influence that decides
	// which code runs, so "was it empty" is an assertion worth being able to make.
	revisions []string
	err       error
}

func (a *recordingApplier) Apply(_ context.Context, d model.Definition) (port.Applied, error) {
	return port.Applied{}, nil
}

// Cancel exists so the fake satisfies port.Applier. Recorded rather than panicking, because unlike
// the reconciler's fake this one stands in for the UI's applier, and the UI does cancel runs.
func (a *recordingApplier) Cancel(_ context.Context, d model.Definition, jobName string) (port.Cancelled, error) {
	a.cancelled = append(a.cancelled, d.Namespace+"/"+jobName)
	return port.Cancelled{Namespace: d.Namespace, JobName: jobName, Deleted: true}, nil
}

func (a *recordingApplier) Launch(_ context.Context, d model.Definition, req port.LaunchRequest) (port.Launched, error) {
	a.launches = append(a.launches, d.Name)
	a.runIDs = append(a.runIDs, req.RunID)
	// A push carries no survey answers and no option overrides: whoever can reach the endpoint must
	// not be able to decide which hosts a play touches. Recorded so the test can assert the absence.
	a.parameters = append(a.parameters, len(req.Parameters))
	a.options = append(a.options, len(req.Options))
	a.revisions = append(a.revisions, req.Revision)
	a.launchedBy = append(a.launchedBy, req.LaunchedBy)
	if a.err != nil {
		return port.Launched{}, a.err
	}
	// A UID, because a real apiserver assigns one. The fake cluster not assigning UIDs has bitten
	// this codebase twice already — see the note in docs/DESIGN.md — so a fake that omits one here would
	// prove the wrong thing about the happy path.
	return port.Launched{
		Namespace: d.Namespace,
		JobName:   d.Name + "-" + req.RunID,
		UID:       "uid-" + req.RunID,
	}, nil
}

func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// hookRequest builds a delivery for the definition "nightly-report".
//
// secret is the *instance* secret; the signature is over the value derived from it for this
// definition, because that is what a correctly configured hook in GitHub would carry. Signing with the
// instance secret directly is what a hook configured before the derivation existed would send, and
// TestOneDefinitionsHookSecretDoesNotOpenAnother asserts that is refused.
func hookRequest(secret, body, event, delivery string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/hooks/github/nightly-report", strings.NewReader(body))
	if secret != "" {
		r.Header.Set("X-Hub-Signature-256",
			sign(webhookSecretFor(secret, "krow-jobs", "nightly-report"), []byte(body)))
	}
	r.Header.Set("X-GitHub-Event", event)
	if delivery != "" {
		r.Header.Set("X-GitHub-Delivery", delivery)
	}
	return r
}

// TestASignedRouteIsRefusedWithoutAValidSignature is the reason this endpoint can exist at all.
//
// It creates Jobs and a stranger can reach its URL, so the signature is the only thing between the
// two. Every case here must be 401 *and* must not have launched anything — a refusal that still ran
// the job would be the worst possible outcome, and only the second assertion catches it.
func TestASignedRouteIsRefusedWithoutAValidSignature(t *testing.T) {
	const secret = "s3cr3t"
	body := `{"repository":{"full_name":"acme/etl"}}`

	cases := []struct {
		name string
		mut  func(*http.Request)
	}{
		{"no signature at all", func(r *http.Request) { r.Header.Del("X-Hub-Signature-256") }},
		{"signature from another secret", func(r *http.Request) {
			r.Header.Set("X-Hub-Signature-256", sign("wrong-secret", []byte(body)))
		}},
		{"unprefixed digest", func(r *http.Request) {
			r.Header.Set("X-Hub-Signature-256", strings.TrimPrefix(sign(secret, []byte(body)), "sha256="))
		}},
		{"not hex", func(r *http.Request) { r.Header.Set("X-Hub-Signature-256", "sha256=zzzz") }},
		{"sha1 spelling", func(r *http.Request) {
			r.Header.Set("X-Hub-Signature-256", "sha1="+strings.TrimPrefix(sign(secret, []byte(body)), "sha256="))
		}},
		{"empty", func(r *http.Request) { r.Header.Set("X-Hub-Signature-256", "") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			app := &recordingApplier{}
			_, h := hookServer(t, secret, app)
			r := hookRequest(secret, body, "push", "d-1")
			c.mut(r)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)

			if rec.Code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", rec.Code)
			}
			if len(app.launches) != 0 {
				t.Errorf("a refused delivery still launched %v", app.launches)
			}
		})
	}
}

// TestOneDefinitionsHookSecretDoesNotOpenAnother is the property the derivation exists for.
//
// The URL names what runs, so with a single instance-wide secret anyone holding the value pasted into
// one repository's settings could re-point a hook at any other definition — a harmless report's secret
// would launch the job that deploys production. Repositories hand that value to whoever administers
// them, and those are not the same people.
//
// Three cases, because there are three ways to get it wrong: the instance secret used directly (a hook
// configured before this existed), another definition's derived secret, and the same definition's
// secret from an instance watching another namespace.
func TestOneDefinitionsHookSecretDoesNotOpenAnother(t *testing.T) {
	const instance = "s3cr3t"
	body := `{"repository":{"full_name":"acme/etl"}}`

	for _, tc := range []struct{ name, signWith string }{
		{"the instance secret itself", instance},
		{"another definition's derived secret", webhookSecretFor(instance, "krow-jobs", "deploy-prod")},
		{"the same definition in another namespace", webhookSecretFor(instance, "other-ns", "nightly-report")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &recordingApplier{}
			_, h := hookServer(t, instance, app)
			r := httptest.NewRequest(http.MethodPost, "/hooks/github/nightly-report",
				strings.NewReader(body))
			r.Header.Set("X-Hub-Signature-256", sign(tc.signWith, []byte(body)))
			r.Header.Set("X-GitHub-Event", "push")
			r.Header.Set("X-GitHub-Delivery", "d-1")

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", rec.Code)
			}
			if len(app.launches) != 0 {
				t.Errorf("a delivery signed with the wrong key launched %v", app.launches)
			}
		})
	}
}

// TestTheDerivedSecretIsStableAndDefinitionSpecific. The screen shows this value for somebody to paste
// into GitHub, so it has to be the same on every render — and it must actually differ per definition,
// which a derivation that ignored its input would not.
func TestTheDerivedSecretIsStableAndDefinitionSpecific(t *testing.T) {
	a := webhookSecretFor("s3cr3t", "krow-jobs", "nightly-report")
	if a != webhookSecretFor("s3cr3t", "krow-jobs", "nightly-report") {
		t.Error("the derivation is not stable, so the screen would show a different secret each visit")
	}
	if a == webhookSecretFor("s3cr3t", "krow-jobs", "deploy-prod") {
		t.Error("two definitions derived the same secret")
	}
	if a == "s3cr3t" {
		t.Error("the derived secret is the instance secret, so the derivation buys nothing")
	}
	// No instance secret means no hook at all, and this is one of the two places that is enforced —
	// serveSigned refuses before reaching here, and this returns nothing for a signature to match.
	if webhookSecretFor("", "krow-jobs", "nightly-report") != "" {
		t.Error("a secret was derived from no instance secret")
	}
}

// TestASignedRouteWithNoSecretConfiguredRefusesEverything is the fail-closed half.
//
// The dangerous reading of "no secret is configured" is "no signature is expected". This asserts the
// other one: the route is unreachable until an operator supplies a secret, so a deployment that
// forgot it has a broken hook rather than an open one. The body here is *correctly signed* with a
// secret the server does not have — which is what a real caller would send.
func TestASignedRouteWithNoSecretConfiguredRefusesEverything(t *testing.T) {
	app := &recordingApplier{}
	_, h := hookServer(t, "", app)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, hookRequest("any-secret", `{}`, "push", "d-1"))

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 with no secret configured", rec.Code)
	}
	if len(app.launches) != 0 {
		t.Error("an unconfigured hook launched something")
	}
}

// TestTheSignatureIsCheckedWithAuthenticationDisabled is the ordering bug this was written to
// prevent, and it is the one that would have shipped.
//
// Guard's first act is to pass everything through when s.Identity is nil — which is the default
// configuration and what the chart renders for auth.enabled=false. A signature check placed after
// that line would leave the webhook wide open in exactly the deployment most likely to exist.
func TestTheSignatureIsCheckedWithAuthenticationDisabled(t *testing.T) {
	app := &recordingApplier{}
	s, h := hookServer(t, "s3cr3t", app)
	if s.Identity != nil {
		t.Fatal("this test is only meaningful with identity disabled")
	}

	rec := httptest.NewRecorder()
	r := hookRequest("s3cr3t", `{}`, "push", "d-1")
	r.Header.Set("X-Hub-Signature-256", sign("wrong", []byte(`{}`)))
	h.ServeHTTP(rec, r)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d: with --auth off the signature was not checked at all", rec.Code)
	}
	if len(app.launches) != 0 {
		t.Error("an unsigned delivery launched a job in the default configuration")
	}
}

// TestAPingDoesNotLaunch: GitHub sends one when the hook is created. Answering it without running
// anything is what makes "did I paste the URL and the secret correctly" answerable without a run.
func TestAPingDoesNotLaunch(t *testing.T) {
	const secret = "s3cr3t"
	app := &recordingApplier{}
	_, h := hookServer(t, secret, app)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, hookRequest(secret, `{"zen":"Keep it logically awesome."}`, "ping", "d-ping"))

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 so the hook does not show red in GitHub", rec.Code)
	}
	if len(app.launches) != 0 {
		t.Errorf("a ping launched %v", app.launches)
	}
}

// TestAPingDoesNotClaimTheDefinitionExists guards a sentence rather than a behaviour, which is
// unusual and deliberate.
//
// The ping cannot check the name — see the handler — so its message must not imply that it did. A
// green ping for a URL that fires into nothing is worse than a red one, because nobody looks again.
// If somebody later adds the check, this test should be replaced by one asserting it.
func TestAPingDoesNotClaimTheDefinitionExists(t *testing.T) {
	const secret = "s3cr3t"
	_, h := hookServer(t, secret, &recordingApplier{})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, hookRequest(secret, `{"zen":"x"}`, "ping", "d-ping"))

	body := rec.Body.String()
	if !strings.Contains(body, "is not checked here") {
		t.Errorf("the ping message does not qualify what it verified: %q", body)
	}
	if strings.Contains(body, "wired to") {
		t.Error("the ping claims the hook is wired to a definition it never looked up")
	}
}

// TestADeliveryWithoutAnIDIsRefused: the delivery id is the whole of the idempotency. Accepting a
// delivery without one would mean the endpoint's only guarantee silently does not hold.
func TestADeliveryWithoutAnIDIsRefused(t *testing.T) {
	const secret = "s3cr3t"
	app := &recordingApplier{}
	_, h := hookServer(t, secret, app)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, hookRequest(secret, `{}`, "push", ""))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
	if len(app.launches) != 0 {
		t.Error("a delivery with no id was launched anyway")
	}
}

// TestAnOversizedBodyIsRefusedBeforeVerification: the cap has to come first. A signature check that
// must buffer the whole body before it can run cannot protect the buffer, and this route is
// reachable by anyone — including someone who does not hold the secret and is only trying to make
// krow allocate.
func TestAnOversizedBodyIsRefusedBeforeVerification(t *testing.T) {
	const secret = "s3cr3t"
	app := &recordingApplier{}
	_, h := hookServer(t, secret, app)

	big := strings.Repeat("a", maxWebhookBody+10)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, hookRequest(secret, big, "push", "d-1"))

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", rec.Code)
	}
	if len(app.launches) != 0 {
		t.Error("an oversized delivery was launched")
	}
}

// TestTheBodyReachesTheHandlerAfterVerification: Guard reads the body to compute the HMAC, so it has
// to hand it back. Without this the handler would see an empty body and every delivery would be a
// parse failure — a bug the signature tests above cannot see, because they never get that far.
func TestTheBodyReachesTheHandlerAfterVerification(t *testing.T) {
	const secret = "s3cr3t"
	app := &recordingApplier{}
	s, h := hookServer(t, secret, app)
	s.Defs = nil // the lookup is what we stop at; this asserts parsing happened first

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, hookRequest(secret, `{"not":"json"`, "push", "d-1"))

	// A truncated body must be a parse failure, which is only observable if the body survived Guard.
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 from the JSON decode", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "could not be read") {
		t.Errorf("body = %q", rec.Body.String())
	}
}

func (a *recordingApplier) Remove(context.Context, model.Definition) error { return nil }
