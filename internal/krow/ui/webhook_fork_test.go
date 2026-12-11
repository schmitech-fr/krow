package ui

import (
	"net/http"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// The two ways a signed delivery could decide what code runs, both found by review rather than by use.
//
// `followRef` is documented as "whoever can push to that repository chooses the code", which is a
// decision an operator can weigh. Neither of these was that decision.

// TestAForkPullRequestDoesNotRunItsOwnCommit is the hole the ref filter could not close.
//
// A pull request from a fork carries a head *branch name* — very often `main` — while the commit
// behind it lives in a stranger's copy. deliveryRef normalises it to `refs/heads/main`, so a
// definition filtering on `main` matched it, and followRef then ran an outside contributor's commit
// with the definition's machine SSH key and vault password. No pattern an operator could write would
// have refused it, because the ref says nothing about which repository it is in.
func TestAForkPullRequestDoesNotRunItsOwnCommit(t *testing.T) {
	app, h := triggeredServer(t, model.TriggerSpec{
		Events: []string{"pull_request"}, Refs: []string{"main"}, FollowRef: true,
	})

	body := `{"repository":{"full_name":"acme/etl"},` +
		`"pull_request":{"head":{"sha":"` + pushedCommit + `","ref":"main",` +
		`"repo":{"full_name":"stranger/etl"}}}}`
	rec := deliver(t, h, body, "pull_request")

	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rec.Code)
	}
	if len(app.launches) != 0 {
		t.Fatalf("a fork's commit was launched with the job's credentials: %v", app.launches)
	}
	// The reply is read in GitHub's delivery log, so it has to name both repositories: "refused" on
	// its own looks like a broken hook rather than a deliberate boundary.
	for _, want := range []string{"stranger/etl", "acme/etl", "fork"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("the refusal does not mention %q: %s", want, rec.Body.String())
		}
	}
}

// TestAPullRequestFromTheSameRepositoryStillRuns — the check must not refuse the case followRef was
// built for, which is a branch in the operator's own repository.
func TestAPullRequestFromTheSameRepositoryStillRuns(t *testing.T) {
	app, h := triggeredServer(t, model.TriggerSpec{
		Events: []string{"pull_request"}, Refs: []string{"feature/*"}, FollowRef: true,
	})

	body := `{"repository":{"full_name":"acme/etl"},` +
		`"pull_request":{"head":{"sha":"` + pushedCommit + `","ref":"feature/new-etl",` +
		`"repo":{"full_name":"acme/etl"}}}}`
	if rec := deliver(t, h, body, "pull_request"); rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", rec.Code, rec.Body.String())
	}
	if len(app.revisions) != 1 || app.revisions[0] != pushedCommit {
		t.Errorf("revisions = %q, want the head commit", app.revisions)
	}
}

// TestAPayloadWithNoHeadRepositoryIsTreatedAsAFork. GitHub omits the head repo when the fork has been
// deleted, and "the payload did not say" must not resolve to "same repository" on the one check
// standing between an outside contributor and a machine SSH key.
func TestAPayloadWithNoHeadRepositoryIsTreatedAsAFork(t *testing.T) {
	app, h := triggeredServer(t, model.TriggerSpec{
		Events: []string{"pull_request"}, Refs: []string{"*"}, FollowRef: true,
	})

	body := `{"repository":{"full_name":"acme/etl"},` +
		`"pull_request":{"head":{"sha":"` + pushedCommit + `","ref":"main"}}}`
	if rec := deliver(t, h, body, "pull_request"); rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403 for a payload that names no head repository", rec.Code)
	}
	if len(app.launches) != 0 {
		t.Error("a payload with no head repository launched something")
	}
}

// TestAPayloadCommitThatIsNotAFullSHAIsRefused.
//
// Taking the revision out of the spec hash took it out of validation with it: model.Validate
// constrains a pinned revision and this value never passes through it, going from a JSON field to
// `git fetch … origin "$KROW_GIT_REVISION"` as a positional argument. git reads options after
// positionals, so a value beginning `--upload-pack=` is a flag rather than a refspec.
func TestAPayloadCommitThatIsNotAFullSHAIsRefused(t *testing.T) {
	for _, tc := range []struct{ name, sha string }{
		{"an option git would honour", "--upload-pack=touch /tmp/pwned"},
		{"a branch name", "main"},
		{"an abbreviated sha", "abcdef1"},
		{"not hex at all", strings.Repeat("z", 40)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, h := triggeredServer(t, model.TriggerSpec{
				Events: []string{"push"}, Refs: []string{"*"}, FollowRef: true,
			})
			rec := deliver(t, h, pushBody("refs/heads/main", tc.sha), "push")

			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", rec.Code)
			}
			if len(app.launches) != 0 {
				t.Fatalf("%q reached the clone as a revision", tc.sha)
			}
		})
	}
}
