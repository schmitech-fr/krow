package ui

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// Same rule for the library: forgetting a repository or a fleet git declares would come straight back.
func TestALibraryObjectGitDeclaresCannotBeForgottenHere(t *testing.T) {
	ctx := context.Background()
	s, _ := contributionServer(t)
	st := scopedStore(t)
	s.Defs, s.Logger = st, slog.New(slog.DiscardHandler)

	p, err := st.CreateProject(ctx, model.Project{
		ObjectMeta: model.ObjectMeta{Name: "infra", Namespace: "krow-jobs", ManagedBy: "krow/infra"},
		Spec:       model.ProjectSpec{URL: "https://github.com/acme/infra.git"},
	})
	if err != nil {
		t.Fatalf("create the repository: %v", err)
	}
	r := postForm("/repositories/"+p.UID+"/delete", url.Values{})
	r.SetPathValue("id", p.UID)
	s.deleteProject(httptest.NewRecorder(), r)
	if _, err := st.GetProject(ctx, p.UID, model.AllOrganisations()); err != nil {
		t.Errorf("a repository git declares was deleted: %v", err)
	}

	inv, err := st.CreateInventory(ctx, model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: "fleet", Namespace: "krow-jobs", ManagedBy: "krow/fleet"},
		Spec:       model.InventorySpec{Content: "host-1\n"},
	})
	if err != nil {
		t.Fatalf("create the inventory: %v", err)
	}
	r = postForm("/inventories/"+inv.UID+"/delete", url.Values{})
	r.SetPathValue("id", inv.UID)
	s.deleteInventory(httptest.NewRecorder(), r)
	if _, err := st.GetInventory(ctx, inv.UID, model.AllOrganisations()); err != nil {
		t.Errorf("an inventory git declares was deleted: %v", err)
	}
}

// A repository git declares is read-only on its edit form, and says so with a badge whose tooltip
// names the resource — not with a banner above the form, which is what job templates used to carry
// before they stopped being custom resources (2026-11-17).
func TestARepositoryGitDeclaresShowsABadgeAndNoBanner(t *testing.T) {
	ctx := context.Background()
	s, _ := contributionServer(t)
	st := scopedStore(t)
	s.Defs, s.Logger = st, slog.New(slog.DiscardHandler)

	p, err := st.CreateProject(ctx, model.Project{
		ObjectMeta: model.ObjectMeta{Name: "infra", Namespace: "krow-jobs", ManagedBy: "krow/infra"},
		Spec:       model.ProjectSpec{URL: "https://github.com/acme/infra.git"},
	})
	if err != nil {
		t.Fatalf("create the repository: %v", err)
	}
	r := httptest.NewRequest("GET", "/repositories/"+p.UID+"/edit", nil)
	r.SetPathValue("id", p.UID)
	w := httptest.NewRecorder()
	s.editProject(w, r)
	body := w.Body.String()
	if !strings.Contains(body, "GitOps</span>") {
		t.Errorf("the edit form of a repository git declares carries no GitOps badge:\n%s", body)
	}
	if strings.Contains(body, "warnbox") {
		t.Errorf("the edit form of a repository git declares still shows a banner:\n%s", body)
	}
	if strings.Contains(body, `type="submit">Save`) {
		t.Errorf("the edit form of a repository git declares offers Save")
	}
}
