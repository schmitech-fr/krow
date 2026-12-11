package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// The dialog's probe is a question about a request and never the request. Through the real mux and the
// real guard, for each of the three kinds of route: one the guard asks for, one nothing asks for, and a
// delete that asks by name in its handler. In every case nothing changes.
func TestAProbeNeverActs(t *testing.T) {
	s, st, _ := templateServer(t)
	s.Arc = oneRunArchive{}
	h := s.Guard(s.Routes())
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace, d.Organisation = "nightly", testNamespace, "acme"
	d.Spec.Schedule = &model.ScheduleSpec{Cron: "0 3 * * *"}
	created, err := st.Create(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	probe := func(path string, form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set(confirmProbeHeader, "probe")
		r.Header.Set("Origin", "http://example.com") // a same-origin fetch, as confirm.js sends it
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	question := func(w *httptest.ResponseRecorder) confirmQuestion {
		t.Helper()
		var q confirmQuestion
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("probe answered %d %s, want the question as JSON", w.Code, w.Header().Get("Content-Type"))
		}
		if err := json.Unmarshal(w.Body.Bytes(), &q); err != nil {
			t.Fatal(err)
		}
		return q
	}
	current := func() model.Definition {
		got, err := st.Get(context.Background(), created.UID, model.AllOrganisations())
		if err != nil {
			t.Fatalf("the job is gone: %v", err)
		}
		return got
	}

	// Asked by the guard: the question and its token — even when the probe carries a valid token.
	q := question(probe("/jobs/nightly/suspend", url.Values{}))
	if q.Token == "" || q.Name != "" || !strings.Contains(q.Question, "runs") {
		t.Errorf("suspend probe = %+v", q)
	}
	tok := url.Values{confirmField: {q.Token}}
	question(probe("/jobs/nightly/suspend", tok))
	if current().Spec.Suspend {
		t.Error("a probe carrying a valid token suspended the job")
	}

	// Nothing asks: 204, and the handler is never reached — a launch probe launches nothing.
	if w := probe("/jobs/nightly/launch", url.Values{}); w.Code != http.StatusNoContent {
		t.Errorf("launch probe = %d, want 204", w.Code)
	}
	if n := len(s.Applier.(*recordingApplier).launches); n != 0 {
		t.Errorf("a launch probe launched %d jobs", n)
	}

	// A delete asks for the name — even when the probe already carries the right one.
	q = question(probe("/jobs/nightly/delete", url.Values{confirmNameField: {"nightly"}}))
	if q.Name != "nightly" || q.Token != "" {
		t.Errorf("delete probe = %+v, want the name to type", q)
	}
	current()
}
