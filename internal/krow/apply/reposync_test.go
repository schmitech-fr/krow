package apply

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"krow/internal/krow/emit"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
	"krow/internal/krow/repovars"
)

type creds map[string]string

func (c creds) GetCredentialByName(_ context.Context, _, name string, scope model.Scope) (model.Credential, error) {
	if !scope.Admits("ops") {
		return model.Credential{}, port.ErrNotFound
	}
	secret, ok := c[name]
	if !ok {
		return model.Credential{}, port.ErrNotFound
	}
	return model.Credential{Spec: model.CredentialSpec{SecretName: secret}}, nil
}

// A sync starts when the variables on file are not the repository's as it is, never twice at once, and
// on the button whatever is on file.
func TestASyncStartsOnlyWhenTheVariablesAreNotCurrent(t *testing.T) {
	ctx := context.Background()
	client := fake.NewClientset()
	clock := time.Unix(1_800_000_000, 0)
	s := RepoSyncer{Client: client, Builder: emit.New(""), Image: "krow:test", ServiceAccount: "krow-repo-sync",
		Credentials: creds{"github": "krow-cred-github"}, Now: func() time.Time { clock = clock.Add(time.Second); return clock }}
	p := model.Project{
		ObjectMeta: model.ObjectMeta{Name: "fleet-playbooks", Namespace: "krow-jobs", Organisation: "ops"},
		Spec: model.ProjectSpec{URL: "https://github.com/o/r.git", DefaultRefKind: model.GitRefBranch,
			DefaultRevision: "main", CredentialRef: "github"},
	}
	jobs := func() []string {
		l, _ := client.BatchV1().Jobs("krow-jobs").List(ctx, metav1.ListOptions{})
		var out []string
		for _, j := range l.Items {
			out = append(out, j.Name)
		}
		return out
	}

	if started, err := s.Sync(ctx, p, false); err != nil || !started {
		t.Fatalf("never synced: started=%v err=%v", started, err)
	}
	j, _ := client.BatchV1().Jobs("krow-jobs").Get(ctx, jobs()[0], metav1.GetOptions{})
	var secret bool
	for _, v := range j.Spec.Template.Spec.Volumes {
		secret = secret || (v.Secret != nil && v.Secret.SecretName == "krow-cred-github")
	}
	if !secret {
		t.Error("the Job does not mount the repository's credential")
	}
	if started, _ := s.Sync(ctx, p, true); started || len(jobs()) != 1 {
		t.Errorf("a second sync started while one runs: %v", jobs())
	}

	// The Job finishes and writes the ConfigMap at main.
	j.Status.Succeeded = 1
	if _, err := client.BatchV1().Jobs("krow-jobs").UpdateStatus(ctx, j, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := repovars.Publish(ctx, client, "krow-jobs", repovars.Meta{Project: p.Name, URL: p.Spec.URL,
		Revision: "main"}, repovars.Snapshot{}, clock); err != nil {
		t.Fatal(err)
	}
	if started, _ := s.Sync(ctx, p, false); started {
		t.Error("a save that changed nothing started a sync")
	}
	if started, _ := s.Sync(ctx, p, true); !started {
		t.Error("the Sync button started nothing")
	}
	if failed, _ := s.LastFailed(ctx, p); failed {
		t.Error("LastFailed with a running sync")
	}

	// A new revision is a new sync, once the running one is done.
	for _, name := range jobs() {
		j, _ := client.BatchV1().Jobs("krow-jobs").Get(ctx, name, metav1.GetOptions{})
		if j.Status.Succeeded == 0 {
			j.Status.Failed = 1
			_, _ = client.BatchV1().Jobs("krow-jobs").UpdateStatus(ctx, j, metav1.UpdateOptions{})
		}
	}
	if failed, _ := s.LastFailed(ctx, p); !failed {
		t.Error("LastFailed does not see the newest Job failed")
	}
	p.Spec.DefaultRevision = "v2"
	if started, _ := s.Sync(ctx, p, false); !started || len(jobs()) != 3 {
		t.Errorf("a revision change: %v", jobs())
	}
}

func TestASyncWithoutAnImageOrACredentialItCanSeeIsRefused(t *testing.T) {
	ctx := context.Background()
	p := model.Project{
		ObjectMeta: model.ObjectMeta{Name: "r", Namespace: "krow-jobs", Organisation: "other"},
		Spec:       model.ProjectSpec{URL: "https://g/r.git", DefaultRevision: "main", CredentialRef: "github"},
	}
	s := RepoSyncer{Client: fake.NewClientset(), Builder: emit.New(""), Credentials: creds{"github": "x"}}
	if _, err := s.Sync(ctx, p, true); err != ErrRepoSyncOff {
		t.Errorf("no image: %v", err)
	}
	s.Image = "krow:test"
	if _, err := s.Sync(ctx, p, true); err == nil {
		t.Error("a credential outside the repository's organisation was used")
	}
	if _, err := (RepoSyncer{}).Sync(ctx, p, true); err == nil {
		t.Error("no cluster")
	}
}
