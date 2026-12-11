package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// The Runtimes screen's "Use this" links to /jobs/new?runtime=<name>. Nothing read the
// parameter, so the button opened a form defaulting to whichever runtime sorted first.
func TestUseThisPreselectsTheRuntime(t *testing.T) {
	_, _, h := templateServer(t)

	w := get(h, "/jobs/new?runtime=node-24")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if got := renderedFormValues(t, w.Body.String()).Get("runtimeRef"); got != "node-24" {
		t.Errorf("runtimeRef = %q, want node-24", got)
	}

	// A name the picker does not offer is not pre-filled: the save would refuse it.
	blank := renderedFormValues(t, get(h, "/jobs/new").Body.String()).Get("runtimeRef")
	unknown := renderedFormValues(t, get(h, "/jobs/new?runtime=cobol-85").Body.String()).Get("runtimeRef")
	if unknown != blank {
		t.Errorf("an unknown runtime moved the default: %q, want %q", unknown, blank)
	}
}

// roleFixture is one of each object a control can act on, all in one organisation every account is a
// viewer of: what is under test is which controls a reader is offered, not whether the reader may see
// the row. The guard decides on the global role, so that is the one each case varies.
type roleFixture struct {
	s     *Server
	h     http.Handler
	id    *fakeIdentity
	defID string
	repID string
}

func newRoleFixture(t *testing.T) roleFixture {
	t.Helper()
	s, st, _ := templateServer(t)
	ctx := context.Background()

	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace, d.Organisation = "nightly", testNamespace, "acme"
	d.Spec.Schedule = &model.ScheduleSpec{Cron: "0 3 * * *"}
	created, err := st.Create(ctx, d)
	if err != nil {
		t.Fatalf("create definition: %v", err)
	}
	if _, err := st.CreateCredential(ctx, model.Credential{
		ObjectMeta: model.ObjectMeta{Name: "relay", Namespace: testNamespace, Organisation: "acme"},
		Spec: model.CredentialSpec{Type: model.CredentialGeneric, Keys: []string{"value"},
			SecretName: model.CredentialSecretName("relay"), Managed: true},
	}); err != nil {
		t.Fatalf("create credential: %v", err)
	}
	p, err := st.CreateProject(ctx, model.Project{
		ObjectMeta: model.ObjectMeta{Name: "plays", Namespace: testNamespace, Organisation: "acme"},
		Spec:       model.ProjectSpec{URL: "https://forge.example.invalid/acme/plays.git", DefaultRevision: strings.Repeat("a", 40)},
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if _, err := st.CreateInventory(ctx, model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: "fleet", Namespace: testNamespace, Organisation: "acme"},
		Spec:       model.InventorySpec{Content: "edge-01 ansible_host=192.0.2.11\n"},
	}); err != nil {
		t.Fatalf("create inventory: %v", err)
	}

	s.Arc = oneRunArchive{} // the job page reads its run list; empty is all this needs
	id := newFakeIdentity()
	id.orgs = map[string]model.Role{"acme": model.RoleViewer}
	s.Identity = id
	return roleFixture{s: s, h: s.Guard(s.Routes()), id: id, defID: created.UID, repID: p.UID}
}

func (f roleFixture) page(t *testing.T, role model.Role, path string) string {
	t.Helper()
	a := f.id.add("user-"+string(role), role)
	cookie, _ := f.id.session(a)
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("%s GET %s = %d", role, path, w.Code)
	}
	return w.Body.String()
}

// TestEachControlIsShownOnlyToARoleTheGuardAdmits: the guard refuses these routes either way — a hidden
// button is presentation, not a boundary — but a viewer used to be offered Run, Edit, Suspend and Delete
// on a definition, every action on a repository, and Edit/Forget on credentials and inventories, each of
// which could only end in a 403. Through the mux, so the guard and the rendering are the real ones.
//
// Each case is asserted in both directions: a marker the permitted role does not see either would make
// the viewer half pass vacuously. A marker ends on its closing quote where it has no ID before it, or
// "/edit" would also match /assets/editor.js.
func TestEachControlIsShownOnlyToARoleTheGuardAdmits(t *testing.T) {
	f := newRoleFixture(t)
	def := "/jobs/nightly"
	cases := []struct {
		path, marker string
		need         model.Role
	}{
		{def, def + "/launch", model.RoleOperator},
		{def, def + "/suspend", model.RoleOperator},
		{def, def + "/edit", model.RoleAuthor},
		{def, def + "/delete", model.RoleAuthor},
		{def, "/jobs/new?from=nightly", model.RoleAuthor},
		{def + "?tab=schedule", def + "/schedule", model.RoleAuthor},
		{"/repositories", "/jobs/new?project=plays", model.RoleAuthor},
		{"/repositories", "/repositories/" + f.repID + "/edit", model.RoleAuthor},
		{"/repositories", "/repositories/" + f.repID + "/delete", model.RoleAuthor},
		{"/repositories/" + f.repID, "/repositories/" + f.repID + "/edit", model.RoleAuthor},
		{"/credentials", `/edit"`, model.RoleAuthor},
		{"/credentials", `/delete"`, model.RoleAuthor},
		{"/inventories", "/inventories/new", model.RoleAuthor},
		{"/inventories", `/edit"`, model.RoleAuthor},
		{"/inventories", `/delete"`, model.RoleAuthor},
	}
	below := map[model.Role]model.Role{model.RoleOperator: model.RoleViewer, model.RoleAuthor: model.RoleOperator}
	for _, tc := range cases {
		if page := f.page(t, tc.need, tc.path); !strings.Contains(page, tc.marker) {
			t.Errorf("%s on %s: %s is not offered %s", tc.need, tc.path, tc.need, tc.marker)
		}
		if page := f.page(t, below[tc.need], tc.path); strings.Contains(page, tc.marker) {
			t.Errorf("%s on %s: offered %s, which the guard refuses below %s", below[tc.need], tc.path, tc.marker, tc.need)
		}
	}
}
