package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// A run in progress is not in the archive yet, so without this block it vanished once its page was
// left. It shows on the Overview, the Jobs list, the template's row and its page, links to the live
// output, and polls only while it lists something.
func TestARunningJobShowsWhereverItsTemplateDoes(t *testing.T) {
	f := newRoleFixture(t)
	f.s.Active = stubActive{{
		Definition: "nightly", DefinitionID: f.defID, JobName: "krow-nightly-abc12",
		Namespace: testNamespace, StartedAt: time.Now().Add(-90 * time.Second), LaunchedBy: "olivia",
	}}
	for _, path := range []string{"/", "/executions", "/jobs/nightly"} {
		body := f.page(t, model.RoleViewer, path)
		for _, want := range []string{`id="running"`, `href="/executions/krow-nightly-abc12"`, `every 5s`, "1m 30s"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: no %q", path, want)
			}
		}
	}
	if body := f.page(t, model.RoleViewer, "/jobs"); !strings.Contains(body, `id="running-nightly"`) || !strings.Contains(body, `hx-trigger="every 5s"`) {
		t.Errorf("/jobs: the template row does not say it is running")
	}

	// Nothing running: the blocks are there to be swapped into, and nothing polls.
	f.s.Active = stubActive{}
	for _, path := range []string{"/", "/executions", "/jobs", "/jobs/nightly"} {
		if body := f.page(t, model.RoleViewer, path); strings.Contains(body, `every 5s`) {
			t.Errorf("%s: polls with nothing running", path)
		}
	}
}

var _ port.ActiveRuns = stubActive{}

type stubRunners []port.ActiveRunner

func (s stubRunners) ActiveRunners(context.Context, string) ([]port.ActiveRunner, error) {
	return s, nil
}

var _ port.ActiveRunners = stubRunners{}

// The sidebar's count: every page loads it, it polls, and it tells the page when the count changed so
// an empty Running block can fill itself without a reload.
func TestTheSidebarCountsRunsAndSaysWhenTheCountChanged(t *testing.T) {
	f := newRoleFixture(t)
	f.s.Active = stubActive{{Definition: "nightly", DefinitionID: f.defID, JobName: "krow-nightly-abc12",
		Namespace: testNamespace, StartedAt: time.Now()}}
	f.s.Runners = stubRunners{{ScaleSet: "cairn-ci", PodName: "cairn-ci-runner-x1", Namespace: "arc-runners",
		StartedAt: time.Now().Add(-time.Minute)}}
	f.s.RunnerNamespace = "arc-runners"

	if body := f.page(t, model.RoleViewer, "/"); !strings.Contains(body, `hx-get="/executions/-/running?n=-1"`) {
		t.Error("a page does not load the running count")
	}
	get := func(role model.Role, n string) *httptest.ResponseRecorder {
		a := f.id.add("user-"+string(role), role)
		cookie, _ := f.id.session(a)
		r := httptest.NewRequest(http.MethodGet, "/executions/-/running?n="+n, nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: GET the running count = %d", role, w.Code)
		}
		return w
	}
	// A runner pod belongs to no organisation: an admin counts it, a viewer does not.
	if w := get(model.RoleAdmin, "0"); !strings.Contains(w.Body.String(), `title="2 running"`) ||
		w.Header().Get("HX-Trigger") != "krow-running" {
		t.Errorf("admin: body %q, trigger %q", w.Body.String(), w.Header().Get("HX-Trigger"))
	}
	if w := get(model.RoleAdmin, "2"); w.Header().Get("HX-Trigger") != "" {
		t.Error("an unchanged count still told the page to refresh")
	}
	if w := get(model.RoleAdmin, "-1"); w.Header().Get("HX-Trigger") != "" {
		t.Error("the first load after a page render told the page to refresh what it just rendered")
	}
	if w := get(model.RoleViewer, "1"); !strings.Contains(w.Body.String(), `title="1 running"`) {
		t.Errorf("viewer: %q", w.Body.String())
	}
	if body := f.page(t, model.RoleAdmin, "/executions"); !strings.Contains(body, "cairn-ci-runner-x1") {
		t.Error("an admin's Running block does not list the runner pod")
	}
	if body := f.page(t, model.RoleViewer, "/executions"); strings.Contains(body, "cairn-ci-runner-x1") {
		t.Error("a viewer was shown a runner pod")
	}
	// A template that shares a scale set's name does not list its runner pods.
	if got := (Nav{Running: []RunningRow{{Definition: "cairn-ci", Runner: true}}}).RunningFor("cairn-ci"); len(got) != 0 {
		t.Error("a runner pod was listed under a template of the same name")
	}
}
