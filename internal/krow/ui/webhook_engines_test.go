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
)

// GitLab and Bitbucket, end to end through Guard.
//
// The three forges share one core, so what is worth testing here is what does *not* — the proof a
// delivery is genuine, and the payload shapes the shared refusals are fed from.

// engineServer stores one definition and returns a handler carrying all three hook routes.
func engineServer(t *testing.T, tr model.TriggerSpec) (*recordingApplier, http.Handler) {
	t.Helper()
	st := scopedStore(t)
	spec := model.DefinitionSpec{
		Code: model.CodeSource{
			Kind: model.CodeSourceGit,
			Git: &model.GitSource{
				ProjectRef: "pipelines",
				URL:        "https://gitlab.example.com/acme/etl.git",
				Revision:   "1111111111111111111111111111111111111111",
				Entrypoint: "run.py",
			},
		},
		Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
		Trigger: tr,
	}
	spec.Defaults()
	d := model.Definition{Spec: spec}
	d.Name, d.Namespace = "nightly-report", "krow-jobs"
	if _, err := st.Create(context.Background(), d); err != nil {
		t.Fatalf("store the definition: %v", err)
	}
	app := &recordingApplier{}
	s := &Server{
		Logger:           slog.New(slog.DiscardHandler),
		WebhookSecret:    "s3cr3t",
		DefaultNamespace: "krow-jobs",
		Defs:             st,
		Applier:          app,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /hooks/github/{definition}", s.githubHook)
	mux.HandleFunc("POST /hooks/gitlab/{definition}", s.gitlabHook)
	mux.HandleFunc("POST /hooks/bitbucket/{definition}", s.bitbucketHook)
	return app, s.Guard(mux)
}

func engineSecret(engine model.ForgeEngine) string {
	return webhookSecretForEngine("s3cr3t", "krow-jobs", "nightly-report", engine)
}

func gitlabRequest(body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/hooks/gitlab/nightly-report", strings.NewReader(body))
	r.Header.Set("X-Gitlab-Token", engineSecret(model.ForgeGitLab))
	r.Header.Set("X-Gitlab-Event", "Push Hook")
	r.Header.Set("X-Gitlab-Event-UUID", "gl-1")
	return r
}

func bitbucketRequest(body, eventKey string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/hooks/bitbucket/nightly-report", strings.NewReader(body))
	mac := hmac.New(sha256.New, []byte(engineSecret(model.ForgeBitbucket)))
	mac.Write([]byte(body))
	r.Header.Set("X-Hub-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	r.Header.Set("X-Event-Key", eventKey)
	r.Header.Set("X-Request-UUID", "bb-1")
	return r
}

const gitlabPush = `{"object_kind":"push","ref":"refs/heads/main",` +
	`"after":"abcdef1234567890abcdef1234567890abcdef12",` +
	`"project":{"path_with_namespace":"acme/etl"}}`

const bitbucketPush = `{"repository":{"full_name":"acme/etl"},"push":{"changes":[` +
	`{"new":{"name":"main","type":"branch","target":{"hash":"abcdef1234567890abcdef1234567890abcdef12"}}}]}}`

// A GitLab delivery is authenticated by a header token, not by a signature, so the GitHub check
// would refuse every one of them.
func TestAGitLabDeliveryLaunchesOnItsOwnTokenHeader(t *testing.T) {
	app, h := engineServer(t, model.TriggerSpec{Refs: []string{"main"}, FollowRef: true})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, gitlabRequest(gitlabPush))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", rec.Code, rec.Body.String())
	}
	if len(app.launches) != 1 {
		t.Fatalf("launches = %v, want one", app.launches)
	}
	if got := app.revisions[0]; got != pushedCommit {
		t.Errorf("revision = %q, want the commit the delivery carried", got)
	}
	// Recorded against the forge that delivered it, which is who launched it.
	if got := app.launchedBy[0]; got != "gitlab webhook" {
		t.Errorf("launched by %q, want gitlab webhook", got)
	}
}

// Bitbucket signs the body like GitHub and puts the digest in a different header, so reading the
// GitHub one would leave every Bitbucket delivery unauthenticated — and refused.
func TestABitbucketDeliveryLaunchesOnItsOwnSignatureHeader(t *testing.T) {
	app, h := engineServer(t, model.TriggerSpec{Refs: []string{"main"}, FollowRef: true})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, bitbucketRequest(bitbucketPush, "repo:push"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", rec.Code, rec.Body.String())
	}
	if len(app.launches) != 1 {
		t.Fatalf("launches = %v, want one", app.launches)
	}
	if got := app.revisions[0]; got != pushedCommit {
		t.Errorf("revision = %q, want the commit the delivery carried", got)
	}
}

// The separation that makes GitLab's weaker scheme safe to offer beside the other two.
//
// GitLab sends the secret in a header, so anyone who can read one delivery holds that value. If it
// were also the HMAC key for the signed routes, reading a plaintext header would buy the ability to
// forge signed deliveries for the same job.
func TestOneEnginesSecretDoesNotOpenAnother(t *testing.T) {
	_, h := engineServer(t, model.TriggerSpec{})

	t.Run("the gitlab token does not sign a bitbucket delivery", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/hooks/bitbucket/nightly-report",
			strings.NewReader(bitbucketPush))
		mac := hmac.New(sha256.New, []byte(engineSecret(model.ForgeGitLab)))
		mac.Write([]byte(bitbucketPush))
		r.Header.Set("X-Hub-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		r.Header.Set("X-Event-Key", "repo:push")
		r.Header.Set("X-Request-UUID", "bb-2")

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("the github secret is not the gitlab token", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/hooks/gitlab/nightly-report",
			strings.NewReader(gitlabPush))
		r.Header.Set("X-Gitlab-Token", engineSecret(model.ForgeGitHub))
		r.Header.Set("X-Gitlab-Event", "Push Hook")
		r.Header.Set("X-Gitlab-Event-UUID", "gl-2")

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("the instance secret itself opens nothing", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/hooks/gitlab/nightly-report",
			strings.NewReader(gitlabPush))
		r.Header.Set("X-Gitlab-Token", "s3cr3t")
		r.Header.Set("X-Gitlab-Event", "Push Hook")
		r.Header.Set("X-Gitlab-Event-UUID", "gl-3")

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", rec.Code)
		}
	})
}

// GitHub's derivation is unchanged by the arrival of the other two, because hooks configured under
// it are already pasted into repositories: changing it would break every live hook at once.
func TestTheGitHubDerivationIsUnchanged(t *testing.T) {
	if a, b := engineSecret(model.ForgeGitHub),
		webhookSecretFor("s3cr3t", "krow-jobs", "nightly-report"); a != b {
		t.Errorf("the github secret changed: %q != %q", a, b)
	}
	for _, e := range []model.ForgeEngine{model.ForgeGitLab, model.ForgeBitbucket} {
		if engineSecret(e) == engineSecret(model.ForgeGitHub) {
			t.Errorf("%s shares github's secret", e)
		}
	}
}

// A forge krow does not speak to must not reach a handler, and must not have a secret derived for
// it — hookRoute is what stands between an unknown path and webhookSecretForEngine.
func TestAnUnknownEngineDerivesNoSecretAndIsRefused(t *testing.T) {
	for _, path := range []string{
		"/hooks/gitea/nightly-report",
		"/hooks/nightly-report",
		"/hooks/github/nightly-report/extra",
		"/hooks/github/",
	} {
		if _, _, ok := hookRoute(path); ok {
			t.Errorf("hookRoute(%q) was accepted; it must not be", path)
		}
	}
	s := &Server{WebhookSecret: "s3cr3t", DefaultNamespace: "krow-jobs"}
	if got := s.webhookSecretForPath("/hooks/gitea/nightly-report"); got != "" {
		t.Errorf("a secret was derived for an unknown engine: %q", got)
	}
}

// GitLab and Bitbucket name their events nothing like GitHub, and model.TriggerSpec's event set is
// closed — so an unmapped name is a trigger that can be written for and never fires.
func TestForeignEventNamesAreMappedIntoTheAcceptedSet(t *testing.T) {
	accepted := map[string]bool{}
	for _, e := range model.TriggerEvents() {
		accepted[e] = true
	}
	for _, tc := range []struct{ header, want string }{
		{"Push Hook", "push"},
		{"Tag Push Hook", "push"},
		{"Merge Request Hook", "pull_request"},
		{"Note Hook", "issue_comment"},
		{"Pipeline Hook", "workflow_run"},
		{"Release Hook", "release"},
	} {
		if got := gitlabEventName(tc.header, ""); got != tc.want {
			t.Errorf("gitlabEventName(%q) = %q, want %q", tc.header, got, tc.want)
		} else if !accepted[got] {
			t.Errorf("gitlabEventName(%q) = %q, which no trigger can name", tc.header, got)
		}
	}
	for _, tc := range []struct{ key, want string }{
		{"repo:push", "push"},
		{"pullrequest:created", "pull_request"},
		{"pullrequest:updated", "pull_request"},
		{"repo:commit_comment_created", "issue_comment"},
	} {
		if got := bitbucketEventName(tc.key); got != tc.want {
			t.Errorf("bitbucketEventName(%q) = %q, want %q", tc.key, got, tc.want)
		} else if !accepted[got] {
			t.Errorf("bitbucketEventName(%q) = %q, which no trigger can name", tc.key, got)
		}
	}
}

// A merge request from a fork carries a head branch named in somebody else's copy, so a `main`
// filter matches it — and with followRef on, their commit would run with this job's credentials.
func TestAGitLabMergeRequestFromAForkIsRefused(t *testing.T) {
	app, h := engineServer(t, model.TriggerSpec{Refs: []string{"main"}, FollowRef: true})
	body := `{"object_kind":"merge_request","project":{"path_with_namespace":"acme/etl"},` +
		`"object_attributes":{"source_branch":"main","source_project_id":99,"target_project_id":1,` +
		`"last_commit":{"id":"abcdef1234567890abcdef1234567890abcdef12"}}}`
	r := httptest.NewRequest(http.MethodPost, "/hooks/gitlab/nightly-report", strings.NewReader(body))
	r.Header.Set("X-Gitlab-Token", engineSecret(model.ForgeGitLab))
	r.Header.Set("X-Gitlab-Event", "Merge Request Hook")
	r.Header.Set("X-Gitlab-Event-UUID", "gl-fork")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body: %s", rec.Code, rec.Body.String())
	}
	if len(app.launches) != 0 {
		t.Errorf("a fork merge request launched %v", app.launches)
	}
}

// Bitbucket's pull request payload carries a twelve-character short hash. Expanding it would mean
// resolving against the forge and racing a second push; a short SHA reaching `git fetch` is
// ambiguous. So it is refused, and the refusal names the cause.
func TestABitbucketShortHashIsRefusedRatherThanTruncatedlyRun(t *testing.T) {
	app, h := engineServer(t, model.TriggerSpec{Refs: []string{"main"}, FollowRef: true})
	body := `{"repository":{"full_name":"acme/etl"},"pullrequest":{"source":{` +
		`"branch":{"name":"main"},"commit":{"hash":"abcdef123456"},` +
		`"repository":{"full_name":"acme/etl"}}}}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, bitbucketRequest(body, "pullrequest:created"))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
	if len(app.launches) != 0 {
		t.Errorf("a short hash launched %v", app.launches)
	}
	if !strings.Contains(rec.Body.String(), "40-character") {
		t.Errorf("the refusal does not say what was wrong: %s", rec.Body.String())
	}
}

// A branch deletion is a ref a filter admits with no commit to build. Bitbucket says so by sending
// a null `new` rather than git's forty zeros, so the shared zero-commit check never sees it.
func TestABitbucketBranchDeletionLaunchesNothing(t *testing.T) {
	app, h := engineServer(t, model.TriggerSpec{Refs: []string{"old-feature"}, FollowRef: true})
	body := `{"repository":{"full_name":"acme/etl"},"push":{"changes":[` +
		`{"new":null,"old":{"name":"old-feature","type":"branch"}}]}}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, bitbucketRequest(body, "repo:push"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if len(app.launches) != 0 {
		t.Errorf("a deletion launched %v", app.launches)
	}
	if !strings.Contains(rec.Body.String(), "old-feature") {
		t.Errorf("the reply does not say which branch went: %s", rec.Body.String())
	}
}

// The per-delivery id is what makes a redelivery collide instead of running twice. Bitbucket's
// X-Hook-UUID identifies the *hook* and is identical on every delivery, so reading it would launch
// exactly once and never again.
func TestTheDeliveryIdIsPerDeliveryAndNotPerHook(t *testing.T) {
	for _, engine := range model.ForgeEngines() {
		for _, name := range deliveryHeaders(engine) {
			if strings.EqualFold(name, "X-Hook-UUID") {
				t.Errorf("%s reads %s, which is constant for the life of the hook", engine, name)
			}
		}
	}
	app, h := engineServer(t, model.TriggerSpec{})
	for i := range 2 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, gitlabRequest(gitlabPush))
		if rec.Code != http.StatusOK {
			t.Fatalf("delivery %d: status = %d; body: %s", i, rec.Code, rec.Body.String())
		}
	}
	if len(app.runIDs) != 2 || app.runIDs[0] != app.runIDs[1] {
		t.Errorf("run ids = %v; a redelivery must derive the same one so the apiserver refuses it",
			app.runIDs)
	}
}

// Two forges' delivery ids live in different namespaces, so one forge cannot suppress another's
// launch by happening to reuse an id.
func TestTwoEnginesDeliveryIdsDoNotCollide(t *testing.T) {
	a := runSeed(model.ForgeGitLab, "same-id")
	b := runSeed(model.ForgeBitbucket, "same-id")
	if a == b {
		t.Errorf("gitlab and bitbucket seeded the same run id from %q", "same-id")
	}
	if got := runSeed(model.ForgeGitHub, "same-id"); got != "same-id" {
		t.Errorf("github's seed changed to %q; every live hook's redelivery would run twice", got)
	}
}
