package store

import (
	"context"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/schema"
)

func branchSpec(revision string) model.DefinitionSpec {
	sp := fullSpec()
	sp.Code = model.CodeSource{Kind: model.CodeSourceGit, Git: &model.GitSource{
		URL: "https://github.com/acme/infra.git", RefKind: model.GitRefBranch,
		Revision: revision, Entrypoint: "site.yml", Depth: 1,
	}}
	return sp
}

// With no column the kind read back empty, so a job following a branch was validated as a commit and
// its hash no longer matched the one recorded when it was saved.
func TestABranchFollowingJobKeepsItsKindAcrossStorage(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	d := model.Definition{Spec: branchSpec("main")}
	d.Name, d.Namespace = "follows-main", "krow-jobs"
	want, err := model.SpecHash(d.Spec)
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.Create(ctx, d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := s.Get(ctx, created.UID, model.AllOrganisations())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.Code.Git.RefKind != model.GitRefBranch {
		t.Fatalf("RefKind = %q after storage", got.Spec.Code.Git.RefKind)
	}
	if hash, _ := model.SpecHash(got.Spec); hash != want {
		t.Errorf("spec hash changed across storage: %s, want %s", hash, want)
	}
}

// The migration restores the kind only where it can be known. Marking a pinned job as a branch would
// turn it into one that runs different code on different days, so each "stays" case matters as much.
func TestTheMigrationRecoversTheKindOnlyWhereItIsKnown(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if _, err := s.CreateProject(ctx, model.Project{
		ObjectMeta: model.ObjectMeta{Name: "infra", Namespace: "krow-jobs"},
		Spec: model.ProjectSpec{
			URL: "https://github.com/acme/infra.git", DefaultRefKind: model.GitRefBranch, DefaultRevision: "release-1",
		},
	}); err != nil {
		t.Fatalf("create project: %v", err)
	}

	cases := []struct {
		name, revision, project string
		want                    model.GitRefKind
	}{
		{"common-name", "main", "", model.GitRefBranch},
		{"with-a-slash", "feature/x", "", model.GitRefBranch},
		{"from-a-branch-repository", "release-1", "infra", model.GitRefBranch},
		{"full-sha", strings.Repeat("a", 40), "infra", ""},
		{"tag", "v1.2.3", "", ""},
		{"slashed-tag", "v1/2", "", ""},
		{"unknown-name-no-repository", "release-1", "", ""},
	}
	ids := map[string]string{}
	for _, tc := range cases {
		d := model.Definition{Spec: branchSpec(tc.revision)}
		d.Spec.Code.Git.ProjectRef = tc.project
		d.Name, d.Namespace = tc.name, "krow-jobs"
		created, err := s.Create(ctx, d)
		if err != nil {
			t.Fatalf("create %s: %v", tc.name, err)
		}
		ids[tc.name] = created.UID
	}
	// Every row as it stands just before the migration: the kind is not recorded.
	if _, err := s.db.ExecContext(ctx, `UPDATE definition SET git_ref_kind = ''`); err != nil {
		t.Fatal(err)
	}

	body, err := schema.Meta.ReadFile("krow/0027_definition_git_ref_kind.sql")
	if err != nil {
		t.Fatalf("read the migration: %v", err)
	}
	stmt := string(body)
	stmt = stmt[strings.Index(stmt, "UPDATE definition"):]
	stmt = stmt[:strings.Index(stmt, ";")]
	if _, err := s.db.ExecContext(ctx, stmt); err != nil {
		t.Fatalf("backfill: %v", err)
	}

	for _, tc := range cases {
		got, err := s.Get(ctx, ids[tc.name], model.AllOrganisations())
		if err != nil {
			t.Fatalf("get %s: %v", tc.name, err)
		}
		if got.Spec.Code.Git.RefKind != tc.want {
			t.Errorf("%s: RefKind = %q, want %q", tc.name, got.Spec.Code.Git.RefKind, tc.want)
		}
	}
}
