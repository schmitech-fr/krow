package apply

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"

	"krow/internal/krow/follow"
	"krow/internal/krow/model"
	"krow/internal/krow/store"
	"krow/internal/sqlitex"
	"krow/schema"
)

// v0.3.2's promise end to end, through the real store and the real applier: a repository moving
// from a pinned commit to following main re-emits the CronJob of a scheduled template that follows
// it, and the CronJob that lands clones main and carries the new spec hash.
func TestARepositoryChangeReEmitsTheFollowingCronJob(t *testing.T) {
	ctx := context.Background()
	db, err := sqlitex.Open(ctx, filepath.Join(t.TempDir(), "meta.db"), sqlitex.RoleMeta)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := sqlitex.Migrate(ctx, db, schema.Meta, schema.MetaMigrations); err != nil {
		t.Fatal(err)
	}
	st := store.New(db)

	const pinned = "a1abcc1f0e9d8c7b6a5f4e3d2c1b0a9f8e7d6c5b"
	p, err := st.CreateProject(ctx, model.Project{
		ObjectMeta: model.ObjectMeta{Name: "fleet-playbooks", Namespace: "krow-jobs"},
		Spec: model.ProjectSpec{URL: "https://git.example/ops/playbooks.git",
			DefaultRefKind: model.GitRefCommit, DefaultRevision: pinned},
	})
	if err != nil {
		t.Fatal(err)
	}
	d := definition(true)
	d.UID = ""
	d.Spec.Code = model.CodeSource{Kind: model.CodeSourceGit, Git: &model.GitSource{
		ProjectRef: p.Name, URL: p.Spec.URL, RefKind: model.GitRefCommit, Revision: pinned,
		Entrypoint: "site.py", Depth: 1,
	}}
	d, err = st.Create(ctx, d)
	if err != nil {
		t.Fatal(err)
	}

	client := fake.NewClientset()
	a := applier(t, client)
	first, err := a.Apply(ctx, d)
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if !strings.Contains(cronJobYAML(t, client, first.CronJobName), pinned) {
		t.Fatal("the first CronJob does not clone the pinned commit")
	}

	p.Spec.DefaultRefKind, p.Spec.DefaultRevision = model.GitRefBranch, "main"
	if err := st.UpdateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	res, err := follow.Follower{Store: st, Applier: a}.Project(ctx, p)
	if err != nil || len(res.Updated) != 1 {
		t.Fatalf("moved %v, err %v", res.Updated, err)
	}

	body := cronJobYAML(t, client, first.CronJobName)
	if strings.Contains(body, pinned) {
		t.Error("the re-emitted CronJob still clones the old commit")
	}
	if !strings.Contains(body, "main") {
		t.Error("the re-emitted CronJob does not follow main")
	}
	hash, _ := st.SpecHashOf(ctx, d.UID)
	if hash == first.SpecHash || !strings.Contains(body, hash) {
		t.Errorf("the CronJob does not carry the new spec hash %s (was %s): drift would be wrong", hash, first.SpecHash)
	}
}

func cronJobYAML(t *testing.T, client *fake.Clientset, name string) string {
	t.Helper()
	cj, err := client.BatchV1().CronJobs("krow-jobs").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read CronJob %s: %v", name, err)
	}
	out, err := yaml.Marshal(cj)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
