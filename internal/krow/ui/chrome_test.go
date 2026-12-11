package ui

import (
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// The sidebar, through the mux with the real guard: each entry is offered only to a role its route
// admits, the current section is marked, a detail page carries the way back to its list, and the
// identifier on a job page can be copied.
func TestTheSidebarOffersOnlyWhatTheReaderMayOpen(t *testing.T) {
	f := newRoleFixture(t)

	viewer := f.page(t, model.RoleViewer, "/jobs")
	for _, want := range []string{`<aside`, `href="/executions"`, `href="/repositories"`, `href="/runtimes"`} {
		if !strings.Contains(viewer, want) {
			t.Errorf("a viewer's sidebar lacks %s", want)
		}
	}
	for _, refused := range []string{`href="/templates"`, `href="/admin/accounts"`, `href="/admin/organisations"`} {
		if strings.Contains(viewer, refused) {
			t.Errorf("a viewer is offered %s, which the guard refuses", refused)
		}
	}
	// The modern sidebar marks the open section with aria-current; the classic one with class="active".
	if !strings.Contains(viewer, `<a href="/jobs" aria-current="page"`) {
		t.Error("the current section is not marked")
	}

	admin := f.page(t, model.RoleAdmin, "/jobs")
	for _, want := range []string{`href="/templates"`, `href="/admin/accounts"`, `href="/admin/organisations"`} {
		if !strings.Contains(admin, want) {
			t.Errorf("an administrator's sidebar lacks %s", want)
		}
	}
}

func TestADetailPageLeadsBackToItsListAndALinkDoesNotRepeatItself(t *testing.T) {
	f := newRoleFixture(t)

	list := f.page(t, model.RoleViewer, "/jobs")
	if strings.Contains(list, `aria-label="Breadcrumb"`) {
		t.Error("the list page carries a breadcrumb that only repeats its heading")
	}

	job := f.page(t, model.RoleViewer, "/jobs/nightly")
	at := strings.Index(job, `aria-label="Breadcrumb"`)
	if at < 0 {
		t.Fatal("the job page has no breadcrumb")
	}
	crumb := job[at:min(len(job), at+400)]
	if !strings.Contains(crumb, `href="/jobs"`) || !strings.Contains(crumb, "nightly") {
		t.Errorf("the job page's breadcrumb does not lead back to Definitions and name the job: %s", crumb)
	}
	if !strings.Contains(job, `data-copy="nightly"`) {
		t.Error("the job's name cannot be copied")
	}
}
