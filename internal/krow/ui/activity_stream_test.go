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

// What happened is recorded, through the real guard, with who did it and the object's name — and
// what did not happen is not: a confirmation asking first, or a refusal, changed nothing. The stream is
// the administrator's.
func TestTheActivityStreamRecordsWhatHappenedAndNothingElse(t *testing.T) {
	f := newRoleFixture(t)
	st := f.s.Defs
	f.s.Activity = st
	post := func(cookie, csrf, path string, form url.Values) int {
		form.Set(csrfField, csrf)
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		r.Host = "krow.test"
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", "http://krow.test")
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		return w.Code
	}
	au := f.id.add("ana", model.RoleAuthor)
	cookie, csrf := f.id.session(au)

	if code := post(cookie, csrf, "/jobs/nightly/launch", url.Values{}); code != http.StatusSeeOther {
		t.Fatalf("launch = %d", code)
	}
	invs, _ := st.ListInventories(context.Background(), testNamespace, model.AllOrganisations())
	del := "/inventories/" + invs[0].UID + "/delete"
	if code := post(cookie, csrf, del, url.Values{}); code != http.StatusOK {
		t.Fatalf("the first press should ask: %d", code)
	}
	if code := post(cookie, csrf, del, url.Values{confirmNameField: {"fleet"}}); code != http.StatusSeeOther {
		t.Fatalf("the confirmed delete = %d", code)
	}

	got, _, err := st.ListActivity(context.Background(), model.ActivityQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("recorded %d entries, want the launch and the delete only: %+v", len(got), got)
	}
	if got[0].Actor != "ana" || got[0].Kind != "inventory" || got[0].Object != "fleet" || !strings.HasSuffix(got[0].Action, "/delete") {
		t.Errorf("delete entry = %+v (the name must be read before the object is gone)", got[0])
	}
	if got[1].Kind != "template" || got[1].Object != "nightly" || got[1].Action != "POST /jobs/{name}/launch" {
		t.Errorf("launch entry = %+v", got[1])
	}

	page := f.page(t, model.RoleAdmin, "/activity-stream")
	if !strings.Contains(page, "deleted") || !strings.Contains(page, ">fleet<") || !strings.Contains(page, `href="/jobs/nightly"`) {
		t.Error("the screen does not show the two entries")
	}
	a := f.id.add("author-only", model.RoleAuthor)
	c, _ := f.id.session(a)
	r := httptest.NewRequest(http.MethodGet, "/activity-stream", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: c})
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Errorf("an author reached the Activity Stream: %d", w.Code)
	}
}

// Every write the guard admits is either recorded with a sentence or deliberately not recorded.
func TestEveryWriteHasAnActivityVerb(t *testing.T) {
	for _, p := range routePolicies {
		if !strings.HasPrefix(p.pattern, "POST ") || unrecorded[p.pattern] {
			continue
		}
		if _, ok := activityVerbs[p.pattern]; !ok {
			t.Errorf("%s changes something and has no entry in activityVerbs", p.pattern)
		}
	}
}
