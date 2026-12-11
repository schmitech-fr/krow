package store

import (
	"context"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/schema"
)

// 0035 makes every template with a repository follow it, except where the repository declares no
// revision: there is nothing to follow, so the template keeps its own, pinned. Prod's eleven
// templates are the first case — fleet-playbooks now declares branch main.
func TestTheMigrationFollowsEveryRepositoryThatHasARevision(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	for name, rev := range map[string]string{"fleet-playbooks": "main", "no-revision": ""} {
		kind := model.GitRefBranch
		if rev == "" {
			kind = ""
		}
		if _, err := s.CreateProject(ctx, model.Project{
			ObjectMeta: model.ObjectMeta{Name: name, Namespace: "krow-jobs"},
			Spec: model.ProjectSpec{URL: "https://git.example/" + name + ".git",
				DefaultRefKind: kind, DefaultRevision: rev},
		}); err != nil {
			t.Fatalf("create project %s: %v", name, err)
		}
	}
	cases := []struct {
		name, project string
		wantPinned    bool
	}{
		{"update-servers", "fleet-playbooks", false},
		{"typed-by-hand", "no-revision", true},
		{"no-repository", "", false},
	}
	ids := map[string]string{}
	for _, tc := range cases {
		d := model.Definition{Spec: branchSpec(strings.Repeat("a", 40))}
		d.Spec.Code.Git.RefKind = model.GitRefCommit
		d.Spec.Code.Git.ProjectRef = tc.project
		d.Name, d.Namespace = tc.name, "krow-jobs"
		created, err := s.Create(ctx, d)
		if err != nil {
			t.Fatalf("create %s: %v", tc.name, err)
		}
		ids[tc.name] = created.UID
	}
	// The column as the ALTER leaves it, then the migration's own UPDATE.
	if _, err := s.db.ExecContext(ctx, `UPDATE definition SET git_pinned = 0`); err != nil {
		t.Fatal(err)
	}
	body, err := schema.Meta.ReadFile("krow/0035_follow_repository.sql")
	if err != nil {
		t.Fatal(err)
	}
	stmt := string(body)
	stmt = stmt[strings.Index(stmt, "UPDATE definition"):]
	stmt = stmt[:strings.Index(stmt, ";")]
	if _, err := s.db.ExecContext(ctx, stmt); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for _, tc := range cases {
		got, err := s.Get(ctx, ids[tc.name], model.AllOrganisations())
		if err != nil {
			t.Fatal(err)
		}
		if got.Spec.Code.Git.Pinned != tc.wantPinned {
			t.Errorf("%s: pinned = %v, want %v", tc.name, got.Spec.Code.Git.Pinned, tc.wantPinned)
		}
	}
}
