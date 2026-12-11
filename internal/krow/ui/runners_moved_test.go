package ui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// The Runners screen moved under Activity as a source. What has to hold through the mux, with the real
// guard: the old URLs land on the same view with their filter, the runner pods stay admin-only, and the
// tab that leads to them is offered only to a reader who may open it.
func TestRunnerPodsAreASourceOfActivity(t *testing.T) {
	f := newRoleFixture(t)

	// The old address, with a filter and a window, lands on the same view.
	admin := f.id.add("root", model.RoleAdmin)
	cookie, _ := f.id.session(admin)
	r := httptest.NewRequest(http.MethodGet, "/runners?scaleset=krow-runners&window=7d", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != http.StatusMovedPermanently {
		t.Fatalf("GET /runners = %d, want 301", w.Code)
	}
	loc := w.Header().Get("Location")
	for _, want := range []string{"/executions?", "source=runners", "scaleset=krow-runners", "window=7d"} {
		if !strings.Contains(loc, want) {
			t.Errorf("GET /runners redirects to %q, which does not carry %q", loc, want)
		}
	}

	// An administrator gets the view and the tabs; the old nav entry is gone.
	page := f.page(t, model.RoleAdmin, "/executions?source=runners")
	if !strings.Contains(page, "Runner pods") || !strings.Contains(page, `href="/executions"`) {
		t.Error("the runner view does not offer its way back to all runs")
	}
	if strings.Contains(page, `href="/runners"`) {
		t.Error("a link still points at the old /runners screen")
	}
	if !strings.Contains(f.page(t, model.RoleAdmin, "/executions"), "source=runners") {
		t.Error("an administrator is not offered the runner pods on Activity")
	}

	// Anyone else: no tab, and the view itself refuses — a runner pod belongs to no organisation.
	if strings.Contains(f.page(t, model.RoleAuthor, "/executions"), "source=runners") {
		t.Error("an author is offered a tab that would refuse them")
	}
	author := f.id.add("ana", model.RoleAuthor)
	cookie, _ = f.id.session(author)
	for _, path := range []string{"/executions?source=runners", "/executions/-/rows?source=runners"} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Errorf("author GET %s = %d, want 403", path, w.Code)
		}
	}
}
