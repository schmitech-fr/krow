package ui

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

// A launch records who pressed Launch — the signed-in account, through the guard — and the job's page
// says it. With authentication off there is nobody to name, and the page says so rather than inventing
// one.
func TestALaunchRecordsWhoLaunchedIt(t *testing.T) {
	f := newRoleFixture(t)
	app := f.s.Applier.(*recordingApplier)
	op := f.id.add("olivia", model.RoleOperator)
	cookie, csrf := f.id.session(op)
	form := url.Values{csrfField: {csrf}}
	r := httptest.NewRequest(http.MethodPost, "/jobs/nightly/launch", strings.NewReader(form.Encode()))
	r.Host = "krow.test"
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "http://krow.test")
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("launch = %d: %s", w.Code, w.Body.String())
	}
	if len(app.launchedBy) != 1 || app.launchedBy[0] != "olivia" {
		t.Fatalf("launched by %v, want olivia", app.launchedBy)
	}

	f.s.Arc = listArchive{runs: []archive.Execution{{ID: "01RUN", SourceKind: archive.SourceKindDefinition,
		SourceKey: f.defID, SourceName: "nightly", JobName: "nightly-1", PodName: "nightly-1-a",
		CreatedAt: time.Now(), Phase: archive.PhaseSucceeded, LaunchedBy: "olivia"}}}
	page := f.page(t, model.RoleViewer, "/executions/nightly-1")
	// The label and the value as a term and its definition, whatever classes the skin puts on them.
	if !regexp.MustCompile(`<dt[^>]*>Launched by</dt>\s*<dd[^>]*>olivia</dd>`).MatchString(page) {
		t.Error("the job's page does not say who launched it")
	}
	if list := f.page(t, model.RoleViewer, "/executions"); !strings.Contains(list, ">olivia<") {
		t.Error("the jobs list does not say who launched it")
	}
}

// With authentication off nobody is signed in, and nobody is named. (A webhook launch is recorded against
// its forge: see the GitLab engine test.)
func TestWithNobodySignedInNobodyIsNamed(t *testing.T) {
	if got := launchedBy(httptest.NewRequest(http.MethodGet, "/", nil)); got != "" {
		t.Errorf("with nobody signed in, launchedBy = %q, want empty", got)
	}
}
