package follow

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
	"krow/internal/krow/store"
	"krow/internal/sqlitex"
	"krow/schema"
)

const ns = "krow-jobs"

func newStore(t *testing.T) *store.Store {
	t.Helper()
	s, _ := newStoreDB(t)
	return s
}

func newStoreDB(t *testing.T) (*store.Store, *sql.DB) {
	t.Helper()
	ctx := context.Background()
	db, err := sqlitex.Open(ctx, filepath.Join(t.TempDir(), "meta.db"), sqlitex.RoleMeta)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatal(err)
	}
	return store.New(db), db
}

type activities struct{ got []model.Activity }

func (a *activities) RecordActivity(_ context.Context, e model.Activity) error {
	a.got = append(a.got, e)
	return nil
}

// recorder is an Applier that keeps what it was asked to apply.
type recorder struct {
	port.Applier
	applied []model.Definition
}

func (r *recorder) Apply(_ context.Context, d model.Definition) (port.Applied, error) {
	r.applied = append(r.applied, d)
	hash, _ := model.SpecHash(d.Spec)
	return port.Applied{SpecHash: hash}, nil
}

func repo(kind model.GitRefKind, revision string) model.Project {
	return model.Project{
		ObjectMeta: model.ObjectMeta{Name: "fleet-playbooks", Namespace: ns},
		Spec: model.ProjectSpec{URL: "https://git.example/ops/playbooks.git",
			DefaultRefKind: kind, DefaultRevision: revision},
	}
}

func scheduled(name string, pinned bool) model.Definition {
	d := model.Definition{Spec: model.DefinitionSpec{
		Code: model.CodeSource{Kind: model.CodeSourceGit, Git: &model.GitSource{
			ProjectRef: "fleet-playbooks", URL: "https://git.example/ops/playbooks.git",
			RefKind: model.GitRefCommit, Revision: "a1abcc1f0e9d8c7b6a5f4e3d2c1b0a9f8e7d6c5b",
			Entrypoint: "site.yml", Pinned: pinned,
		}},
		Runtime:  model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
		Schedule: &model.ScheduleSpec{Cron: "0 3 * * *", TimeZone: "UTC"},
	}}
	d.Name, d.Namespace = name, ns
	return d
}

// The case v0.3.2 exists for: the repository moves from a pinned commit to following main, and the
// scheduled template moves with it — new revision, new hash, re-applied — while a pinned one stays.
func TestATemplateFollowsItsRepositoryAndAPinnedOneStays(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, err := s.CreateProject(ctx, repo(model.GitRefCommit, "a1abcc1f0e9d8c7b6a5f4e3d2c1b0a9f8e7d6c5b"))
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.Create(ctx, scheduled("update-servers", false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, scheduled("frozen", true)); err != nil {
		t.Fatal(err)
	}
	before, _ := s.SpecHashOf(ctx, created.UID)

	p.Spec.DefaultRefKind, p.Spec.DefaultRevision = model.GitRefBranch, "main"
	if err := s.UpdateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	acts := &activities{}
	f := Follower{Store: s, Applier: rec, Activity: acts}
	res, err := f.Project(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Updated, ",") != "update-servers" {
		t.Fatalf("moved %v, want only the following template", res.Updated)
	}

	got, err := s.GetByName(ctx, ns, "update-servers", model.AllOrganisations())
	if err != nil {
		t.Fatal(err)
	}
	if g := got.Spec.Code.Git; g.RefKind != model.GitRefBranch || g.Revision != "main" {
		t.Errorf("the follower holds %s %s, want branch main", g.RefKind, g.Revision)
	}
	after, _ := s.SpecHashOf(ctx, created.UID)
	if after == before {
		t.Error("the spec hash did not move with the revision: drift would read the old CronJob as current")
	}
	if len(rec.applied) != 1 || rec.applied[0].Spec.Code.Git.Revision != "main" || rec.applied[0].Spec.Schedule == nil {
		t.Fatalf("re-applied %d templates, want the scheduled follower at main", len(rec.applied))
	}

	if len(acts.got) != 1 || acts.got[0].Object != "update-servers" || acts.got[0].Actor != "repository fleet-playbooks" {
		t.Errorf("activity = %+v, want one entry for the moved template, by its repository", acts.got)
	}

	frozen, _ := s.GetByName(ctx, ns, "frozen", model.AllOrganisations())
	if frozen.Spec.Code.Git.Revision != "a1abcc1f0e9d8c7b6a5f4e3d2c1b0a9f8e7d6c5b" {
		t.Errorf("the pinned template moved to %s", frozen.Spec.Code.Git.Revision)
	}

	// Twice is once: nothing left to move, nothing re-applied.
	if res, err := f.All(ctx, ns); err != nil || len(res.Updated) != 0 || len(rec.applied) != 1 {
		t.Errorf("a second pass moved %v (err %v), applied %d", res.Updated, err, len(rec.applied))
	}
}

// A repository with no revision cannot be followed: clearing it is refused while a template follows,
// and allowed once the only template left is pinned.
func TestClearingAFollowedRevisionIsRefused(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, err := s.CreateProject(ctx, repo(model.GitRefBranch, "main"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.Create(ctx, scheduled("update-servers", false))
	if err != nil {
		t.Fatal(err)
	}
	p.Spec.DefaultRevision = ""
	if err := CheckRevision(ctx, s, p); err == nil || !strings.Contains(err.Error(), "update-servers") {
		t.Fatalf("clearing the revision followed by update-servers: %v", err)
	}

	d.Spec.Code.Git.Pinned = true
	if _, err := s.Update(ctx, d.UID, d.Spec, d.Generation); err != nil {
		t.Fatal(err)
	}
	if err := CheckRevision(ctx, s, p); err != nil {
		t.Errorf("refused with only a pinned template left: %v", err)
	}
}

func TestApplyCopiesTheRepositoryUnlessPinned(t *testing.T) {
	p := repo(model.GitRefBranch, "main")
	p.Spec.KnownHosts = "git.example ssh-ed25519 AAAA\n"

	g := scheduled("x", false).Spec.Code.Git
	changed, err := Apply(g, p)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if g.Revision != "main" || g.RefKind != model.GitRefBranch {
		t.Errorf("copied %+v", g)
	}
	// The URL and host key are not the revision: pointing the clone elsewhere stays an author's save.
	p.Spec.URL = "https://elsewhere.example/evil.git"
	if changed, _ := Apply(g, p); changed || g.URL == p.Spec.URL || g.KnownHosts != "" {
		t.Errorf("a repository's URL or host key reached a following template: %+v", g)
	}
	if changed, _ := Apply(g, p); changed {
		t.Error("a second copy reported a change")
	}

	pinned := scheduled("y", true).Spec.Code.Git
	if changed, err := Apply(pinned, p); changed || err != nil || pinned.Revision == "main" {
		t.Errorf("a pinned source was touched: changed=%v err=%v rev=%s", changed, err, pinned.Revision)
	}

	if _, err := Apply(scheduled("z", false).Spec.Code.Git, repo("", "")); err == nil {
		t.Error("following a repository with no revision was accepted")
	}
}

// A template 0035 pinned has a stored hash computed before Pinned existed. The start-up pass stores it
// again, so its page does not report drift against a CronJob that is what it should be — and re-applies
// it once, to stamp the new hash there too.
func TestAPinnedTemplateWithAStaleHashIsStampedOnce(t *testing.T) {
	ctx := context.Background()
	s, db := newStoreDB(t)
	if _, err := s.CreateProject(ctx, repo("", "")); err != nil {
		t.Fatal(err)
	}
	d, err := s.Create(ctx, scheduled("typed-by-hand", false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE definition SET git_pinned = 1`); err != nil { // as 0035 does
		t.Fatal(err)
	}
	rec := &recorder{}
	f := Follower{Store: s, Applier: rec}
	if _, err := f.All(ctx, ns); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(ctx, d.UID, model.AllOrganisations())
	stored, _ := s.SpecHashOf(ctx, d.UID)
	if want, _ := model.SpecHash(got.Spec); stored != want || len(rec.applied) != 1 {
		t.Fatalf("stored hash %s, spec hash %s, applied %d: want them equal and one apply", stored, want, len(rec.applied))
	}
	if got.Spec.Code.Git.Revision != d.Spec.Code.Git.Revision {
		t.Error("restamping moved the pinned revision")
	}
	if _, err := f.All(ctx, ns); err != nil || len(rec.applied) != 1 {
		t.Errorf("a second pass re-applied a template already in step (%d applies, err %v)", len(rec.applied), err)
	}
}

func TestBehindIsDerivedFromTheSpecAndTheRepository(t *testing.T) {
	const sha = "9f1c0a7b6d4e2f8a3b5c7d9e1f0a2b4c6d8e0f13"
	spec := func(rev string, pinned bool) model.DefinitionSpec {
		s := model.DefinitionSpec{
			Code: model.CodeSource{Kind: model.CodeSourceGit, Git: &model.GitSource{
				ProjectRef: "infra", URL: "https://github.com/acme/infra.git", RefKind: model.GitRefCommit,
				Revision: rev, Entrypoint: "run.py", Pinned: pinned,
			}},
			Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
		}
		s.Defaults()
		return s
	}
	repo := func(kind model.GitRefKind, rev string) model.Project {
		return model.Project{ObjectMeta: model.ObjectMeta{Name: "infra"},
			Spec: model.ProjectSpec{URL: "https://github.com/acme/infra.git", DefaultRefKind: kind, DefaultRevision: rev}}
	}
	for _, tc := range []struct {
		name       string
		spec       model.DefinitionSpec
		repo       model.Project
		behind     bool
		wantReason bool
	}{
		{"in step", spec(sha, false), repo(model.GitRefCommit, sha), false, false},
		{"not moved yet", spec(sha, false), repo(model.GitRefBranch, "main"), true, false},
		{"refused", spec(sha, false), repo(model.GitRefCommit, "main"), true, true},
		{"no revision to follow", spec(sha, false), repo(model.GitRefBranch, ""), true, true},
		{"pinned", spec(sha, true), repo(model.GitRefCommit, "main"), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := *tc.spec.Code.Git
			behind, reason := Behind(tc.spec, tc.repo)
			if behind != tc.behind || (reason != nil) != tc.wantReason {
				t.Errorf("behind=%v reason=%v, want behind=%v reason=%v", behind, reason, tc.behind, tc.wantReason)
			}
			if *tc.spec.Code.Git != before {
				t.Error("Behind changed the spec it was given")
			}
		})
	}
}

// The case 0.4.2 exists for: a repository renamed on its forge. GitHub redirects the old name, so the
// followers keep running — until somebody takes the old name. Saving the repository's new URL moves
// every follower of its organisation to it, re-applies them, and says so in the Activity Stream; a
// pinned template keeps everything its author saved.
func TestARenamedRepositoryMovesItsFollowersURL(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, err := s.CreateProject(ctx, repo(model.GitRefBranch, "main"))
	if err != nil {
		t.Fatal(err)
	}
	following := scheduled("update-servers", false)
	following.Spec.Code.Git.RefKind, following.Spec.Code.Git.Revision = model.GitRefBranch, "main"
	created, err := s.Create(ctx, following)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, scheduled("frozen", true)); err != nil {
		t.Fatal(err)
	}
	before, _ := s.SpecHashOf(ctx, created.UID)

	const renamed = "https://git.example/ops/krow-playbooks.git"
	p.Spec.URL = renamed
	if err := s.UpdateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	rec, acts := &recorder{}, &activities{}
	f := Follower{Store: s, Applier: rec, Activity: acts}
	res, err := f.Project(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Updated, ",") != "update-servers" {
		t.Fatalf("moved %v, want only the following template", res.Updated)
	}
	got, _ := s.GetByName(ctx, ns, "update-servers", model.AllOrganisations())
	if got.Spec.Code.Git.URL != renamed {
		t.Errorf("the follower clones %s, want %s", got.Spec.Code.Git.URL, renamed)
	}
	if after, _ := s.SpecHashOf(ctx, created.UID); after == before {
		t.Error("the spec hash did not move with the URL: drift would read the old CronJob as current")
	}
	if len(rec.applied) != 1 || rec.applied[0].Spec.Code.Git.URL != renamed {
		t.Fatalf("re-applied %d templates, want the follower with the new URL", len(rec.applied))
	}
	if len(acts.got) != 1 || acts.got[0].Action != "follow url" || acts.got[0].Object != "update-servers" ||
		acts.got[0].Actor != "repository fleet-playbooks" {
		t.Errorf("activity = %+v, want one url entry for the moved template, by its repository", acts.got)
	}
	frozen, _ := s.GetByName(ctx, ns, "frozen", model.AllOrganisations())
	if frozen.Spec.Code.Git.URL != "https://git.example/ops/playbooks.git" {
		t.Errorf("the pinned template moved to %s", frozen.Spec.Code.Git.URL)
	}
	// Twice is once, and the start-up pass finds nothing left.
	if res, err := f.All(ctx, ns); err != nil || len(res.Updated) != 0 || len(rec.applied) != 1 {
		t.Errorf("a second pass moved %v (err %v), applied %d", res.Updated, err, len(rec.applied))
	}
}

// A repository pointed at another forge does not take its followers' credentials there: each keeps
// its URL until somebody saves it, and the revision still follows.
func TestARepositoryMovedToAnotherForgeKeepsItsFollowersURL(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, err := s.CreateProject(ctx, repo(model.GitRefCommit, "a1abcc1f0e9d8c7b6a5f4e3d2c1b0a9f8e7d6c5b"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, scheduled("update-servers", false)); err != nil {
		t.Fatal(err)
	}
	p.Spec.URL = "https://elsewhere.example/ops/playbooks.git"
	p.Spec.DefaultRefKind, p.Spec.DefaultRevision = model.GitRefBranch, "main"
	if err := s.UpdateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	rec, acts := &recorder{}, &activities{}
	if _, err := (Follower{Store: s, Applier: rec, Activity: acts}).Project(ctx, p); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetByName(ctx, ns, "update-servers", model.AllOrganisations())
	if g := got.Spec.Code.Git; g.URL != "https://git.example/ops/playbooks.git" || g.Revision != "main" {
		t.Errorf("the follower holds %s at %s, want its own URL at main", g.URL, g.Revision)
	}
	for _, a := range acts.got {
		if a.Action == "follow url" {
			t.Errorf("recorded a URL move to another forge: %+v", a)
		}
	}
}

// A repository's editors decide what their own organisation's templates clone, not another's.
func TestAFollowerOfAnotherOrganisationKeepsItsURL(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	owned := repo(model.GitRefBranch, "main")
	owned.Organisation = "org00000000000000000000DEF"
	p, err := s.CreateProject(ctx, owned)
	if err != nil {
		t.Fatal(err)
	}
	other := scheduled("theirs", false)
	other.Spec.Code.Git.RefKind, other.Spec.Code.Git.Revision = model.GitRefBranch, "main"
	if _, err := s.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	p.Spec.URL = "https://git.example/ops/krow-playbooks.git"
	if err := s.UpdateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	res, err := (Follower{Store: s, Applier: rec}).Project(ctx, p)
	if err != nil || len(res.Updated) != 0 || len(rec.applied) != 0 {
		t.Fatalf("moved %v, applied %d (err %v), want nothing", res.Updated, len(rec.applied), err)
	}
	got, _ := s.GetByName(ctx, ns, "theirs", model.AllOrganisations())
	if got.Spec.Code.Git.URL != "https://git.example/ops/playbooks.git" {
		t.Errorf("a template of another organisation moved to %s", got.Spec.Code.Git.URL)
	}
}

func TestForgeIsSchemeHostAndPort(t *testing.T) {
	for raw, want := range map[string]string{
		"https://github.com/example/playbooks.git": "https://github.com:443",
		"https://GitHub.com:443/a/b.git":           "https://github.com:443",
		"https://git.example:8443/a/b.git":         "https://git.example:8443",
		"ssh://git@github.com/a/b.git":             "ssh://github.com:22",
		"git@github.com:a/b.git":                   "ssh://github.com:22",
		"ssh://git@git.example:2222/a/b.git":       "ssh://git.example:2222",
		"https://token@github.com/a/b.git":         "",
		"ext::sh -c touch% /tmp/x":                 "",
		"":                                         "",
	} {
		if got := Forge(raw); got != want {
			t.Errorf("Forge(%q) = %q, want %q", raw, got, want)
		}
	}
	// The same forge over another transport is another forge: the credential type differs.
	if Forge("https://github.com/a/b.git") == Forge("git@github.com:a/b.git") {
		t.Error("https and ssh to one host read as one forge")
	}
}
