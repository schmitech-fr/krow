package ui

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// The action a delivery carried, end to end, on all three forges.
//
// Each forge puts it somewhere different — GitHub in `action`, GitLab in `object_attributes.action`,
// Bitbucket in the event key — and the point of these tests is that one filter written in one
// definition reads the same on all three. A forge whose action is not extracted looks identical from
// the outside to a filter nobody configured: every delivery refused, nothing anywhere saying why.

// pullRequestBody is what GitHub sends for a pull request, reduced to the fields read.
func pullRequestBody(action string) string {
	return fmt.Sprintf(
		`{"action":%q,"repository":{"full_name":"acme/etl"},"pull_request":{"head":{`+
			`"sha":"abcdef1234567890abcdef1234567890abcdef12","ref":"main",`+
			`"repo":{"full_name":"acme/etl"}}}}`, action)
}

func pullRequestRequest(t *testing.T, body, delivery string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/hooks/github/nightly-report", strings.NewReader(body))
	mac := hmac.New(sha256.New, []byte(engineSecret(model.ForgeGitHub)))
	mac.Write([]byte(body))
	r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	r.Header.Set("X-GitHub-Event", "pull_request")
	r.Header.Set("X-GitHub-Delivery", delivery)
	return r
}

// The failure the action filter exists for: one pull request, three deliveries, and without the
// filter three launches. Driven through Guard and the real handler, because the decoder is where it
// would break and the decoder is what a unit test on TriggerSpec cannot reach.
func TestOnePullRequestReachesTheApplierOnce(t *testing.T) {
	app, h := engineServer(t, model.TriggerSpec{
		Events: []string{"pull_request"}, Actions: []string{"opened"},
	})

	for i, action := range []string{"opened", "synchronize", "closed"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, pullRequestRequest(t, pullRequestBody(action), fmt.Sprintf("gh-%d", i)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s answered %d: %s", action, rec.Code, rec.Body.String())
		}
	}
	if n := len(app.launches); n != 1 {
		t.Errorf("%d launches for one pull request; the two that are not `opened` must be refused", n)
	}
}

// GitLab's merge request action is the direct equivalent of GitHub's, so one filter must read the
// same on both. Without the mapping this delivery carries no action and is refused — which looks
// exactly like a definition nobody configured a hook for.
func TestAGitLabMergeRequestActionIsRead(t *testing.T) {
	const opened = `{"object_kind":"merge_request","project":{"path_with_namespace":"acme/etl"},` +
		`"object_attributes":{"action":"open","source_branch":"main",` +
		`"source_project_id":7,"target_project_id":7,` +
		`"last_commit":{"id":"abcdef1234567890abcdef1234567890abcdef12"}}}`

	for name, tc := range map[string]struct {
		actions []string
		want    int
	}{
		"the action matches":        {[]string{"open"}, 1},
		"the action does not match": {[]string{"merge"}, 0},
		"no action filter, so any":  {nil, 1},
	} {
		t.Run(name, func(t *testing.T) {
			app, h := engineServer(t, model.TriggerSpec{
				Events: []string{"pull_request"}, Actions: tc.actions,
				Refs: []string{"main"}, FollowRef: true,
			})
			r := gitlabRequest(opened)
			r.Header.Set("X-Gitlab-Event", "Merge Request Hook")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			if len(app.launches) != tc.want {
				t.Errorf("%d launches, want %d (%s)", len(app.launches), tc.want, rec.Body.String())
			}
		})
	}
}

// Bitbucket puts the action in `X-Event-Key` rather than the body, so it is read back out of it.
// Leaving it empty would make an action filter refuse every Bitbucket delivery — a field that is
// silently GitHub-only, which is worse than a field that does not exist.
func TestABitbucketActionComesFromTheEventKey(t *testing.T) {
	const pr = `{"repository":{"full_name":"acme/etl"},"pullrequest":{"source":{` +
		`"branch":{"name":"main"},` +
		`"commit":{"hash":"abcdef1234567890abcdef1234567890abcdef12"},` +
		`"repository":{"full_name":"acme/etl"}}}}`

	for key, want := range map[string]int{
		"pullrequest:created": 1,
		"pullrequest:updated": 0,
	} {
		t.Run(key, func(t *testing.T) {
			app, h := engineServer(t, model.TriggerSpec{
				Events: []string{"pull_request"}, Actions: []string{"created"},
				Refs: []string{"main"}, FollowRef: true,
			})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, bitbucketRequest(pr, key))

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			if len(app.launches) != want {
				t.Errorf("%d launches, want %d (%s)", len(app.launches), want, rec.Body.String())
			}
		})
	}
}

// `repo:push` names the event and not an action, so it must not be reported as one — otherwise
// `actions: [push]` would work on Bitbucket and on nothing else, and the field would mean two
// different things depending on the forge.
func TestABitbucketPushCarriesNoAction(t *testing.T) {
	if got := bitbucketAction("repo:push"); got != "" {
		t.Errorf("bitbucketAction(repo:push) = %q, want empty", got)
	}
	if got := bitbucketAction("pullrequest:created"); got != "created" {
		t.Errorf("bitbucketAction(pullrequest:created) = %q", got)
	}
	if got := bitbucketAction("diagnostics"); got != "" {
		t.Errorf("a key with no colon yielded %q", got)
	}
}
