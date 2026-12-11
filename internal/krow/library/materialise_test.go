package library

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"krow/internal/krow/model"
)

// The mirror writes with the verbs the chart grants, and `update` is not one of them.
//
// PutProject called Update on the already-exists path, which the Role does not allow — so the mirror
// was written once and every repository edit afterwards was refused, logged and swallowed, leaving the
// cluster's copy frozen at first registration. Latent until repository editing shipped.
//
// The *verb* is what is asserted: the object is identical either way, and what RBAC refuses is the
// request.
func TestTheMirrorNeverIssuesAnUpdate(t *testing.T) {
	client := fake.NewClientset()
	m := &Mirror{Client: client, Namespace: "krow-jobs"}
	p := model.Project{
		ObjectMeta: model.ObjectMeta{Name: "docs-site", Namespace: "krow-jobs"},
		Spec: model.ProjectSpec{
			URL: "https://github.com/acme/docs.git", DefaultRevision: "main",
			DisplayName: "Documentation site", CredentialRef: "git-docs",
		},
	}

	if err := m.PutProject(context.Background(), p); err != nil {
		t.Fatalf("first mirror: %v", err)
	}
	// The edit. Same name, different values — which is exactly what a repository edit produces.
	p.Spec.DefaultRevision = "release-2.0"
	p.Spec.CredentialRef = ""
	if err := m.PutProject(context.Background(), p); err != nil {
		t.Fatalf("mirror after an edit: %v", err)
	}

	var verbs []string
	for _, a := range client.Actions() {
		if a.GetResource().Resource == "configmaps" {
			verbs = append(verbs, a.GetVerb())
		}
	}
	for _, v := range verbs {
		if v == "update" {
			t.Errorf("the mirror issued %v; `update` is not a verb the chart grants, so this request "+
				"is refused on every real cluster", verbs)
		}
	}
	if len(verbs) < 2 || verbs[0] != "create" {
		t.Fatalf("verbs = %v, want a create followed by a patch", verbs)
	}
	if verbs[len(verbs)-1] != "patch" {
		t.Errorf("verbs = %v, want the second write to be a patch", verbs)
	}

	// And the patch really did replace the values, including the one that was *cleared*: a repository
	// made public again must not leave the old credential in the cluster's copy of the library.
	cm, err := client.CoreV1().ConfigMaps("krow-jobs").Get(
		context.Background(), "krow-project-docs-site", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cm.Data["defaultRevision"] != "release-2.0" {
		t.Errorf("defaultRevision = %q, want the edited value", cm.Data["defaultRevision"])
	}
	if cm.Data["credentialRef"] != "" {
		t.Errorf("credentialRef = %q, want it cleared", cm.Data["credentialRef"])
	}
}
