package ui

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// Copy is the new-template form filled from an existing template, saved by the ordinary create: the copy
// gets a name of its own, keeps everything else, and starts disabled when the original runs on a
// schedule — a copy is never a second CronJob firing the same work before anybody has looked at it.
func TestCopyingATemplateGoesThroughTheCreateAndStartsDisabled(t *testing.T) {
	_, st, h := templateServer(t)
	fillLibrary(t, st)
	v := renderedFormValues(t, get(h, "/jobs/new?template=docker-maintenance").Body.String())
	v.Set("suspend", "") // the original runs
	if w := postValues(h, "/jobs", v); w.Code != http.StatusSeeOther {
		t.Fatalf("create the original = %d:\n%s", w.Code, refusalsIn(w.Body.String()))
	}
	orig, err := st.GetByName(context.Background(), testNamespace, v.Get("name"), model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}

	form := get(h, "/jobs/new?from="+orig.Name)
	if form.Code != http.StatusOK {
		t.Fatalf("the copy form = %d", form.Code)
	}
	cv := renderedFormValues(t, form.Body.String())
	if cv.Get("name") != "" || !strings.HasSuffix(cv.Get("displayName"), "(copy)") || cv.Get("suspend") != "1" {
		t.Errorf("copy form: name %q, display %q, suspend %q", cv.Get("name"), cv.Get("displayName"), cv.Get("suspend"))
	}
	cv.Set("name", orig.Name+"-copy")
	if w := postValues(h, "/jobs", cv); w.Code != http.StatusSeeOther {
		t.Fatalf("save the copy = %d:\n%s", w.Code, refusalsIn(w.Body.String()))
	}
	copied, err := st.GetByName(context.Background(), testNamespace, orig.Name+"-copy", model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if !copied.Spec.Suspend || copied.Spec.Schedule == nil || copied.Spec.Schedule.Cron != orig.Spec.Schedule.Cron {
		t.Errorf("the copy = suspend %v, schedule %+v; want the original's schedule, disabled", copied.Spec.Suspend, copied.Spec.Schedule)
	}
	if copied.Spec.Runtime != orig.Spec.Runtime || copied.UID == orig.UID {
		t.Errorf("the copy did not keep the runtime, or is the same row")
	}
	if w := get(h, "/jobs/new?from=no-such-template"); w.Code != http.StatusNotFound {
		t.Errorf("copying a template that does not exist = %d, want 404", w.Code)
	}
}
