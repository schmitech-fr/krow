package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

func postValues(h http.Handler, path string, v url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(v.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// The Survey moved the runtime options a launch may change next to the questions, and moved nothing
// else: the fields keep their names, so a job saved, opened and saved again without a change keeps its
// spec hash — and a launch that overrides every prompted value leaves the stored job untouched. Through
// the real form, the real store and the real launch route, because a hash is only proved stable by a
// round trip.
func TestTheSurveyMovesFieldsAndNotTheSpecHash(t *testing.T) {
	_, st, h := templateServer(t)
	fillLibrary(t, st)
	form := get(h, "/jobs/new?template=update-fleet").Body.String()
	survey := form[strings.Index(form, `step-survey`):]
	// Up to the next step, Advanced: the Survey holds disclosures of its own, so its first </details>
	// is not its end.
	survey = survey[:strings.Index(survey, `step-adv`)]
	if !strings.Contains(survey, `name="option.limit"`) {
		t.Fatal("the option a launch may change is not in the Survey")
	}
	if fixed := form[strings.Index(form, `id="runtime-extras"`):strings.Index(form, `step-survey`)]; strings.Contains(fixed, `name="option.limit"`) {
		t.Error("the prompted option is also still among the runtime's fixed options")
	}

	v := renderedFormValues(t, form)
	if w := postValues(h, "/jobs", v); w.Code != http.StatusSeeOther {
		t.Fatalf("create = %d:\n%s", w.Code, refusalsIn(w.Body.String()))
	}
	rows, err := st.List(context.Background(), "", model.AllOrganisations())
	if err != nil || len(rows) != 1 {
		t.Fatalf("list = %d rows, %v", len(rows), err)
	}
	hash := func() string {
		t.Helper()
		d, err := st.Get(context.Background(), rows[0].UID, model.AllOrganisations())
		if err != nil {
			t.Fatal(err)
		}
		h, err := model.SpecHash(d.Spec)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	before := hash()

	job := jobURL(rows[0].Name)
	edit := renderedFormValues(t, get(h, job+"/edit").Body.String())
	if w := postValues(h, job, edit); w.Code != http.StatusSeeOther {
		t.Fatalf("re-save = %d:\n%s", w.Code, refusalsIn(w.Body.String()))
	}
	if after := hash(); after != before {
		t.Errorf("saving the form back unchanged moved the spec hash: %s, want %s", after, before)
	}

	launch := url.Values{LaunchOptionsPrompted: {"1"}, "option.limit": {"edge-01"}, "option.tags": {"wireguard"}}
	if w := postValues(h, job+"/launch", launch); w.Code != http.StatusSeeOther {
		t.Fatalf("launch = %d:\n%s", w.Code, w.Body.String())
	}
	if after := hash(); after != before {
		t.Errorf("a launch's values reached the stored job: hash %s, want %s", after, before)
	}
}
