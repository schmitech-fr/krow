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

// Trigger filtering and following the delivery's commit, end to end through Guard.
//
// model's own tests cover the matcher. These cover the two decisions the receiver makes with it: what
// a refused delivery answers, and which commit reaches the applier — the one field in this product
// where an external caller influences what code runs.

// triggeredServer stores a definition with the given trigger and returns a server wired to reach it.
func triggeredServer(t *testing.T, tr model.TriggerSpec) (*recordingApplier, http.Handler) {
	t.Helper()
	st := scopedStore(t)
	spec := model.DefinitionSpec{
		Code: model.CodeSource{
			Kind: model.CodeSourceGit,
			Git: &model.GitSource{
				ProjectRef: "pipelines",
				URL:        "https://github.com/acme/etl.git",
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
	return app, s.Guard(mux)
}

func deliver(t *testing.T, h http.Handler, body, event string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, hookRequest("s3cr3t", body, event, "d-1"))
	return rec
}

func pushBody(ref, after string) string {
	return `{"repository":{"full_name":"acme/etl"},"ref":"` + ref + `","after":"` + after + `"}`
}

const pushedCommit = "abcdef1234567890abcdef1234567890abcdef12"

// TestADeliveryOffTheAcceptedBranchLaunchesNothing is the gap that existed before this: GitHub's hook
// settings can filter by event and cannot filter by branch at all, so "run only on main" was not
// expressible anywhere and every push ran the job.
func TestADeliveryOffTheAcceptedBranchLaunchesNothing(t *testing.T) {
	app, h := triggeredServer(t, model.TriggerSpec{Refs: []string{"main"}})

	rec := deliver(t, h, pushBody("refs/heads/wip/experiment", pushedCommit), "push")

	// 200 and not 4xx, deliberately: the hook is correctly configured and this event simply is not
	// one this definition answers. A 4xx would show every such delivery red in GitHub's settings for
	// ever and train somebody to ignore the colour.
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 — a non-matching delivery is not an error", rec.Code)
	}
	if len(app.launches) != 0 {
		t.Fatalf("a push to wip/experiment launched %v", app.launches)
	}
	// The reason is in the body because the body is what GitHub's delivery log shows.
	for _, want := range []string{"main", "wip/experiment"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("the reply does not mention %q: %s", want, rec.Body.String())
		}
	}
}

func TestADeliveryOnTheAcceptedBranchLaunches(t *testing.T) {
	app, h := triggeredServer(t, model.TriggerSpec{Events: []string{"push"}, Refs: []string{"main"}})

	rec := deliver(t, h, pushBody("refs/heads/main", pushedCommit), "push")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", rec.Code, rec.Body.String())
	}
	if len(app.launches) != 1 {
		t.Fatalf("launches = %v, want one", app.launches)
	}
}

// TestWithoutFollowingTheRefThePinnedRevisionRuns is the default, and it is the behaviour every
// definition had before the trigger existed: a push is a signal saying "go", and the code that runs is
// the code the author pinned.
func TestWithoutFollowingTheRefThePinnedRevisionRuns(t *testing.T) {
	app, h := triggeredServer(t, model.TriggerSpec{Refs: []string{"main"}})

	if rec := deliver(t, h, pushBody("refs/heads/main", pushedCommit), "push"); rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", rec.Code, rec.Body.String())
	}
	if len(app.revisions) != 1 || app.revisions[0] != "" {
		t.Errorf("revisions = %q, want one empty: with followRef off the payload's commit must not "+
			"reach the applier at all", app.revisions)
	}
}

// TestFollowingTheRefRunsTheCommitThatWasPushed is the feature. Everything else in this product runs
// what an author pinned; this is the single opt-in where a delivery chooses.
func TestFollowingTheRefRunsTheCommitThatWasPushed(t *testing.T) {
	app, h := triggeredServer(t, model.TriggerSpec{
		Events: []string{"push"}, Refs: []string{"main"}, FollowRef: true,
	})

	rec := deliver(t, h, pushBody("refs/heads/main", pushedCommit), "push")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", rec.Code, rec.Body.String())
	}
	if len(app.revisions) != 1 || app.revisions[0] != pushedCommit {
		t.Fatalf("revisions = %q, want the pushed commit %s", app.revisions, pushedCommit)
	}
	// Named in the reply, which is read in GitHub's delivery log beside the push that caused it —
	// where "did my commit actually build?" is the question.
	if !strings.Contains(rec.Body.String(), pushedCommit) {
		t.Errorf("the reply does not name the commit that ran: %s", rec.Body.String())
	}
}

// TestABranchDeletionHasNoCommitToRun. `after` is forty zeros on a deletion, and the ref filter admits
// it because the ref is a real branch name — so without the check this would clone a commit that does
// not exist and fail inside a pod.
func TestABranchDeletionHasNoCommitToRun(t *testing.T) {
	app, h := triggeredServer(t, model.TriggerSpec{
		Events: []string{"push"}, Refs: []string{"*"}, FollowRef: true,
	})

	rec := deliver(t, h, pushBody("refs/heads/old-feature", zeroCommit), "push")
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200: a deletion is not a failed delivery", rec.Code)
	}
	if len(app.launches) != 0 {
		t.Fatalf("a branch deletion launched %v", app.launches)
	}
	if !strings.Contains(rec.Body.String(), "old-feature") {
		t.Errorf("the reply does not say which branch went: %s", rec.Body.String())
	}
}

// TestAnEventWithNoCommitIsRefusedRatherThanRunningThePinnedRevision.
//
// The dangerous fallback. The definition says it runs the delivery's commit; quietly running a
// different one and reporting success would make the screen a liar about the one thing a pipeline
// exists to do.
func TestAnEventWithNoCommitIsRefusedRatherThanRunningThePinnedRevision(t *testing.T) {
	app, h := triggeredServer(t, model.TriggerSpec{
		Events: []string{"release"}, Refs: []string{"*"}, FollowRef: true,
	})

	body := `{"repository":{"full_name":"acme/etl"},"ref":"refs/tags/v1.2.3"}`
	rec := deliver(t, h, body, "release")

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400: this one *is* a misconfiguration worth showing red", rec.Code)
	}
	if len(app.launches) != 0 {
		t.Fatalf("launched %v on the pinned revision while claiming to follow the ref", app.launches)
	}
	for _, want := range []string{"push", "pull_request"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("the refusal does not say which events carry a commit: %s", rec.Body.String())
		}
	}
}

// TestAPullRequestsHeadCommitIsFollowed — the second event that carries a commit, and its ref lives
// somewhere else in the payload as a bare branch name. Normalising it is what lets one `main` pattern
// cover both events instead of having to be written twice.
func TestAPullRequestsHeadCommitIsFollowed(t *testing.T) {
	app, h := triggeredServer(t, model.TriggerSpec{
		Events: []string{"pull_request"}, Refs: []string{"feature/*"}, FollowRef: true,
	})

	// The head repository is the same as the hook's, which is what this test is about: a branch in
	// the operator's own repository. A payload naming a *different* head repo is a fork and is
	// refused — see TestAForkPullRequestDoesNotRunItsOwnCommit, added after review found that this
	// receiver could not tell the two apart.
	body := `{"repository":{"full_name":"acme/etl"},` +
		`"pull_request":{"head":{"sha":"` + pushedCommit + `","ref":"feature/new-etl",` +
		`"repo":{"full_name":"acme/etl"}}}}`
	rec := deliver(t, h, body, "pull_request")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", rec.Code, rec.Body.String())
	}
	if len(app.revisions) != 1 || app.revisions[0] != pushedCommit {
		t.Errorf("revisions = %q, want the pull request's head commit", app.revisions)
	}
}

// TestTheZeroTriggerStillLaunchesEveryDelivery is the compatibility guard at the receiver, matching
// the one in model: every definition in every existing install has a zero trigger.
func TestTheZeroTriggerStillLaunchesEveryDelivery(t *testing.T) {
	app, h := triggeredServer(t, model.TriggerSpec{})

	if rec := deliver(t, h, pushBody("refs/heads/anything", pushedCommit), "push"); rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", rec.Code, rec.Body.String())
	}
	if len(app.launches) != 1 {
		t.Errorf("launches = %v, want one: an unconfigured trigger accepts what it always did", app.launches)
	}
	if app.revisions[0] != "" {
		t.Errorf("revision = %q, want empty", app.revisions[0])
	}
}
