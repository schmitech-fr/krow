package ui

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

func gitForm(pin, revision string) Form {
	v := baseValues()
	v.Set("codeKind", "git")
	v.Set("gitProjectRef", "data-pipelines")
	v.Set("gitProjectWas", "data-pipelines")
	v.Set("gitEntrypoint", "run.py")
	if pin != "" {
		v.Set("gitPin", pin)
	}
	v.Set("gitRevision", revision)
	return DecodeForm(v, "/d", true, runtimes(), library())
}

func followingLibrary() stubLibrary {
	lib := newStubLibrary()
	p := lib.projects["data-pipelines"]
	p.Spec.DefaultRefKind = model.GitRefBranch
	lib.projects["data-pipelines"] = p
	return lib
}

// Follow takes the repository's revision whatever the page carried; Pin keeps the typed commit; a
// body with no choice at all keeps the pre-v0.3.2 rule, a typed revision being the one that runs.
func TestFollowOrPinDecidesTheRevision(t *testing.T) {
	const sha = "9f1c0a7b6d4e2f8a3b5c7d9e1f0a2b4c6d8e0f13"
	for _, tc := range []struct {
		name, pin, typed string
		wantPinned       bool
		wantRev          string
		wantKind         model.GitRefKind
	}{
		{"follow", "follow", sha, false, "main", model.GitRefBranch},
		{"pin", "pin", sha, true, sha, model.GitRefCommit},
		{"older body, revision typed", "", sha, true, sha, model.GitRefCommit},
		{"older body, nothing typed", "", "", false, "main", model.GitRefBranch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := gitForm(tc.pin, tc.typed)
			spec, verr := f.Spec()
			if verr != nil {
				t.Fatal(verr)
			}
			r := LibraryResolver{Library: followingLibrary(), Namespace: testNamespace, Scope: model.AllOrganisations()}
			if errs := r.Resolve(context.Background(), &spec); len(errs) > 0 {
				t.Fatalf("resolve: %v", errs)
			}
			s := &Server{}
			if errs := s.pinGitRevision(context.Background(), f, &spec); len(errs) > 0 {
				t.Fatalf("pin: %v", errs)
			}
			g := spec.Code.Git
			if g.Pinned != tc.wantPinned || g.Revision != tc.wantRev || g.RefKind != tc.wantKind {
				t.Errorf("pinned=%v %s %s, want pinned=%v %s %s",
					g.Pinned, g.RefKind, g.Revision, tc.wantPinned, tc.wantKind, tc.wantRev)
			}
			if err := spec.Validate(); err != nil {
				t.Errorf("does not validate: %v", err)
			}
		})
	}
}

func TestPinningWithoutACommitIsRefusedOnTheCommitBox(t *testing.T) {
	f := gitForm("pin", "")
	spec, _ := f.Spec()
	errs := (&Server{}).pinGitRevision(context.Background(), f, &spec)
	if len(errs) != 1 || errs[0].Field != "code.git.revision" {
		t.Fatalf("errors = %v, want one on code.git.revision", errs)
	}
}

func TestFollowingARepositoryWithNoRevisionIsRefused(t *testing.T) {
	lib := newStubLibrary()
	p := lib.projects["data-pipelines"]
	p.Spec.DefaultRevision = ""
	lib.projects["data-pipelines"] = p
	spec, _ := gitForm("follow", "").Spec()
	r := LibraryResolver{Library: lib, Namespace: testNamespace, Scope: model.AllOrganisations()}
	errs := r.Resolve(context.Background(), &spec)
	if len(errs) == 0 || errs[0].Field != "code.git.pinned" {
		t.Fatalf("errors = %v, want one on code.git.pinned", errs)
	}
}

// Through the repository edit handler: the save moves a following template to the new revision, and
// clearing the revision while it follows is refused on the form.
func TestSavingARepositoryMovesTheTemplatesThatFollowIt(t *testing.T) {
	s, p := editableProject(t)
	ctx := context.Background()
	d := model.Definition{Spec: model.DefinitionSpec{
		Code: model.CodeSource{Kind: model.CodeSourceGit, Git: &model.GitSource{
			ProjectRef: p.Name, URL: p.Spec.URL, RefKind: model.GitRefCommit,
			Revision: "9f1c0a7b6d4e2f8a3b5c7d9e1f0a2b4c6d8e0f13", Entrypoint: "run.py",
		}},
		Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
	}}
	d.Name, d.Namespace = "converge", p.Namespace
	if _, err := s.Defs.Create(ctx, d); err != nil {
		t.Fatal(err)
	}
	form := func(rev string) url.Values {
		return url.Values{"url": {p.Spec.URL}, "defaultRefKind": {"branch"}, "defaultRevision": {rev},
			"credentialRef": {p.Spec.CredentialRef}}
	}

	if w := submitProjectEdit(t, s, p.UID, form("main")); w.Code != http.StatusSeeOther {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	got, err := s.Defs.GetByName(ctx, p.Namespace, "converge", model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if g := got.Spec.Code.Git; g.RefKind != model.GitRefBranch || g.Revision != "main" {
		t.Errorf("the following template holds %s %s after the save, want branch main", g.RefKind, g.Revision)
	}

	if w := submitProjectEdit(t, s, p.UID, form("")); w.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(w.Body.String(), "converge") {
		t.Errorf("clearing a followed revision: status %d, want 422 naming the template", w.Code)
	}
}
