package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// #114: a following template that cannot take its repository's revision says so on its page, through
// the mux, and the badge goes once the template is pinned or the repository's revision is one it takes.
func TestATemplateRefusedItsRepositorysRevisionSaysSoOnItsPage(t *testing.T) {
	const sha = "9f1c0a7b6d4e2f8a3b5c7d9e1f0a2b4c6d8e0f13"
	s, st, _ := templateServer(t)
	s.Arc = oneRunArchive{}
	h := s.Guard(s.Routes())
	ctx := context.Background()
	p, err := st.CreateProject(ctx, model.Project{
		ObjectMeta: model.ObjectMeta{Name: "infra", Namespace: testNamespace, Organisation: "acme"},
		Spec:       model.ProjectSpec{URL: "https://github.com/acme/infra.git", DefaultRevision: sha},
	})
	if err != nil {
		t.Fatal(err)
	}
	spec := model.DefinitionSpec{
		Code: model.CodeSource{Kind: model.CodeSourceGit, Git: &model.GitSource{
			ProjectRef: "infra", URL: p.Spec.URL, RefKind: model.GitRefCommit, Revision: sha, Entrypoint: "run.py",
		}},
		Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
	}
	spec.Defaults()
	d := model.Definition{Spec: spec}
	d.Name, d.Namespace, d.Organisation = "converge", testNamespace, "acme"
	created, err := st.Create(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	page := func() string {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/jobs/converge", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status %d", w.Code)
		}
		return w.Body.String()
	}
	if strings.Contains(page(), "Behind repository") {
		t.Fatal("a template in step with its repository is badged behind it")
	}

	// The repository moves to a revision the template refuses: "main" as a commit looks like a branch.
	p.Spec.DefaultRefKind, p.Spec.DefaultRevision = model.GitRefCommit, "main"
	if err := st.UpdateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	body := page()
	if !strings.Contains(body, "Behind repository") || !strings.Contains(body, "looks like a branch") ||
		!strings.Contains(body, "infra: commit main") {
		t.Fatal("the page does not say the template is behind its repository, nor why")
	}

	// Pinned, the template no longer follows: no badge.
	pinned := created.Spec
	g := *pinned.Code.Git
	g.Pinned = true
	pinned.Code.Git = &g
	if _, err := st.Update(ctx, created.UID, pinned, created.Generation); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(page(), "Behind repository") {
		t.Error("a pinned template is still badged behind its repository")
	}
}
