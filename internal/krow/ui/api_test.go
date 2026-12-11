package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

func apiGet(t *testing.T, h http.Handler, path string, cookie string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if cookie != "" {
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func apiItems(t *testing.T, w *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("status %d, content-type %q: %s", w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
	var body struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	return body.Items
}

// The API reads through the same guard and the same scope as the screens. A reader sees through it
// what the screens show them; a reader whose scope admits nothing gets empty lists — not an error, not
// everything — and somebody not signed in is refused with a status a script can read rather than
// redirected to an HTML form.
func TestTheAPIReadsThroughTheGuardAndTheScope(t *testing.T) {
	f := newRoleFixture(t)
	lists := []string{"/api/v1/jobs", "/api/v1/repositories", "/api/v1/credentials", "/api/v1/inventories"}

	viewer := f.id.add("vera", model.RoleViewer)
	cookie, _ := f.id.session(viewer)
	for _, path := range lists {
		if items := apiItems(t, apiGet(t, f.h, path, cookie)); len(items) != 1 {
			t.Errorf("%s as a member of acme = %d items, want the fixture's one", path, len(items))
		}
	}
	jobs := apiItems(t, apiGet(t, f.h, "/api/v1/jobs", cookie))
	if jobs[0]["name"] != "nightly" || jobs[0]["schedule"] != "0 3 * * *" || jobs[0]["url"] != "/jobs/nightly" {
		t.Errorf("job = %v", jobs[0])
	}
	creds := apiItems(t, apiGet(t, f.h, "/api/v1/credentials", cookie))
	if creds[0]["name"] != "relay" || creds[0]["type"] == nil {
		t.Errorf("credential = %v", creds[0])
	}

	// Nobody's scope: the same account with no membership anywhere.
	f.id.orgs = nil
	for _, path := range append(lists, "/api/v1/executions") {
		if items := apiItems(t, apiGet(t, f.h, path, cookie)); len(items) != 0 {
			t.Errorf("%s with the zero scope = %d items, want none", path, len(items))
		}
	}

	if w := apiGet(t, f.h, "/api/v1/jobs", ""); w.Code != http.StatusUnauthorized ||
		!strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Errorf("anonymous = %d %q, want 401 JSON", w.Code, w.Header().Get("Content-Type"))
	}
}

// The logs endpoint streams the stored output as text, by archive id or by Job name, and refuses a run
// with nothing stored rather than answering with an empty body that reads as "it printed nothing".
func TestTheAPIStreamsAnExecutionsLogs(t *testing.T) {
	s, st, h := templateServer(t)
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace, d.Organisation = "nightly", testNamespace, "acme"
	created, err := st.Create(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	run := archive.Execution{ID: "01RUN", SourceKind: archive.SourceKindDefinition, SourceKey: created.UID,
		SourceName: "nightly", JobName: "nightly-1", PodName: "nightly-1-abcde", Namespace: testNamespace,
		CreatedAt: time.Now(), Phase: archive.PhaseSucceeded, LogState: archive.LogStateStored}
	s.Arc = listArchive{runs: []archive.Execution{run}}
	s.Logs = oneSectionLogs{body: "line one\nline two\n"}

	for _, ref := range []string{"01RUN", "nightly-1"} {
		w := apiGet(t, h, "/api/v1/executions/"+ref+"/logs", "")
		if w.Code != http.StatusOK || w.Body.String() != "line one\nline two\n" ||
			!strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: %d %q %q", ref, w.Code, w.Header().Get("Content-Type"), w.Body.String())
		}
	}
	items := apiItems(t, apiGet(t, h, "/api/v1/executions", ""))
	if len(items) != 1 || items[0]["jobName"] != "nightly-1" || items[0]["logsUrl"] != "/api/v1/executions/01RUN/logs" {
		t.Errorf("executions = %v", items)
	}

	run.LogState = archive.LogStateExpired
	s.Arc = listArchive{runs: []archive.Execution{run}}
	if w := apiGet(t, h, "/api/v1/executions/01RUN/logs", ""); w.Code != http.StatusNotFound {
		t.Errorf("a run whose logs expired = %d, want 404", w.Code)
	}
	if w := apiGet(t, h, "/api/v1/executions/nope/logs", ""); w.Code != http.StatusNotFound ||
		!strings.Contains(w.Body.String(), `"error"`) {
		t.Errorf("an unknown run = %d %s, want a JSON 404", w.Code, w.Body.String())
	}
}

// The runtimes endpoint is the catalog, image pinned by digest.
func TestTheAPIListsTheCatalog(t *testing.T) {
	_, _, h := templateServer(t)
	items := apiItems(t, apiGet(t, h, "/api/v1/runtimes", ""))
	if len(items) == 0 {
		t.Fatal("no runtimes")
	}
	for _, it := range items {
		if img, _ := it["image"].(string); !strings.Contains(img, "@sha256:") {
			t.Errorf("%v: image not pinned by digest", it)
		}
	}
}
