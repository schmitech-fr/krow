package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// TestWithAuthenticationOffACrossSiteWriteIsRefused: with `--auth` off there is no session and so no
// token, and the origin check is the whole CSRF defence. Without it any page the user visited could
// post to /jobs and then to its launch, which is code running in the cluster (audit SEC-37). A form
// posted from krow's own page still goes through, and a GET is never checked.
func TestWithAuthenticationOffACrossSiteWriteIsRefused(t *testing.T) {
	s, st, _ := templateServer(t)
	app := &recordingApplier{}
	s.Applier = app
	s.Arc = oneRunArchive{}
	h := s.Guard(s.Routes())
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace, d.Organisation = "nightly", testNamespace, "acme"
	if _, err := st.Create(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	launch := func(header, value string) int {
		r := httptest.NewRequest(http.MethodPost, "/jobs/nightly/launch", strings.NewReader(""))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if header != "" {
			r.Header.Set(header, value)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}

	for _, c := range []struct{ header, value string }{
		{"Origin", "https://evil.example"},
		{"Referer", "https://evil.example/page"},
		{"", ""},
	} {
		if code := launch(c.header, c.value); code != http.StatusForbidden {
			t.Errorf("%s %q: answered %d, want 403", c.header, c.value, code)
		}
	}
	if len(app.launches) != 0 {
		t.Fatalf("a cross-site write launched %d job(s)", len(app.launches))
	}

	if code := launch("Origin", "http://example.com"); code != http.StatusSeeOther {
		t.Errorf("a same-origin launch answered %d, want 303", code)
	}
	if len(app.launches) != 1 {
		t.Errorf("the same-origin launch did not reach the applier (%d launches)", len(app.launches))
	}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/jobs/nightly", nil))
	if w.Code != http.StatusOK {
		t.Errorf("a GET with no Origin answered %d, want 200", w.Code)
	}
}
