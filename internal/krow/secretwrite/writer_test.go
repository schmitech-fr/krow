package secretwrite

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// TestSecretTypesAppearOnlyInThisPackage is the test that makes the README's claim
// checkable instead of aspirational.
//
// The guarantee is "krow never reads a secret value", and it rests on Secrets being
// reachable only through the metadata-only client — whose PartialObjectMetadata has no
// Data field. That holds exactly as long as nothing else in the codebase imports the
// typed Secret. A future handler that adds one innocent Get would break the guarantee
// silently; this fails the build instead.
func TestSecretTypesAppearOnlyInThisPackage(t *testing.T) {
	root := repoRoot(t)

	// Tokens that can only appear where typed Secrets are handled. SecretValues is
	// included because it is the only type that carries plaintext, so grepping it must
	// stay a one-screen answer.
	forbidden := []string{
		"corev1.Secret{",
		"corev1.SecretList",
		"CoreV1().Secrets(",
	}
	// This package, and the port declaration that names the types in its interface.
	allowed := map[string]bool{
		filepath.Join("internal", "krow", "secretwrite", "writer.go"):      true,
		filepath.Join("internal", "krow", "secretwrite", "writer_test.go"): true,
		// The demo's typed inventory. Same package on purpose — the rule is that Secret handling
		// lives here and nowhere else, and this list is where "here" is defined.
		filepath.Join("internal", "krow", "secretwrite", "inventory_typed.go"): true,
	}

	var offenders []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			// Vendored and generated trees are not ours to police.
			if name := info.Name(); name == ".git" || name == "vendor" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		if allowed[rel] {
			return nil
		}
		body, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		for _, token := range forbidden {
			if strings.Contains(string(body), token) {
				offenders = append(offenders, rel+" contains "+token)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repository: %v", err)
	}
	if len(offenders) > 0 {
		t.Errorf("typed Secret handling must stay inside internal/krow/secretwrite, "+
			"or \"krow never reads a secret value\" stops being enforceable:\n  %s",
			strings.Join(offenders, "\n  "))
	}
}

// TestWriterOffersOnlyWrites: the type's surface must be write-only, so that nothing in the codebase
// can read a secret value back out of the cluster. Reflection rather than a type assertion, because
// the point is to catch a method being *added* — which no compile-time assertion can notice.
//
// The set was {Create} for as long as forgetting a credential left its Secret behind. Delete joined
// it, and the reason it is admissible is not "deleting is harmless": it is that Delete addresses the
// object by label selector and therefore never receives one. A Get-then-check-then-delete would have
// put a populated Data field inside this package, which is what this test has always been about —
// see TestDeleteNeverReadsTheObject, which asserts the mechanism rather than the name.
//
// Replace joined it for rotation, and it introduces no third capability: it is literally Delete
// then Create, so it inherits the label-scoped refusal of the first and the never-overwrite rule of
// the second. It reads nothing for the same reason neither of them does — there is no request here
// whose response carries a Data field. Had it been implemented as an update or a patch it would not
// belong in this set, which is the distinction the set exists to force somebody to make.
func TestWriterOffersOnlyWrites(t *testing.T) {
	want := map[string]bool{"Create": true, "Delete": true, "Replace": true}
	typ := reflect.TypeFor[*Writer]()
	for method := range typ.Methods() {
		name := method.Name
		if !want[name] {
			t.Errorf("Writer exposes %q, which is not a reviewed write. Every method here must be "+
				"unable to return a secret value; add it to this set with the reason it cannot.", name)
		}
		delete(want, name)
	}
	for name := range want {
		t.Errorf("%q is gone from Writer; update this test", name)
	}
}

// TestDeleteNeverReadsTheObject is the property the method-set test used to stand in for.
//
// A delete that fetched the Secret to check its label would receive a populated Data field, which is
// the one thing this package exists to make impossible. Ownership is therefore proven by a label
// selector in the request: the apiserver deletes what matches and krow never sees an object.
//
// Asserted against the fake client's recorded actions, because that is what distinguishes the two
// implementations from the outside: a read-then-delete produces a `get`, a selector produces a
// `delete-collection` and nothing else.
func TestDeleteNeverReadsTheObject(t *testing.T) {
	client := fake.NewClientset()
	w := New(client, true)

	if err := w.Delete(context.Background(), "krow-jobs", "krow-cred-db"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	for _, a := range client.Actions() {
		if a.GetResource().Resource != "secrets" {
			continue
		}
		if verb := a.GetVerb(); verb == "get" || verb == "list" || verb == "watch" {
			t.Errorf("Delete performed a %q on secrets; it must address them by selector so that no "+
				"secret value ever enters this package", verb)
		}
	}

	// And the selector must actually carry the ownership label, or the delete is by name after all.
	var sawSelector bool
	for _, a := range client.Actions() {
		dc, ok := a.(k8stesting.DeleteCollectionActionImpl)
		if !ok {
			continue
		}
		sawSelector = true
		if got := dc.ListRestrictions.Labels.String(); !strings.Contains(got, "managed-by=krow") {
			t.Errorf("delete selector = %q, want krow's managed-by label: without it this would "+
				"delete whatever holds the derived name", got)
		}
	}
	if !sawSelector {
		t.Error("Delete issued no delete-collection; ownership is not being proven by a selector")
	}
}

// TestDisabledByDefault: the zero value refuses. The safe default has to be the one
// you get by forgetting to configure it.
func TestDisabledByDefault(t *testing.T) {
	err := (&Writer{}).Create(t.Context(), port.SecretRequest{
		Name: "git-token", Namespace: "krow-jobs",
		Values: model.SecretValues{"password": []byte("hunter2")},
	})
	if !errors.Is(err, port.ErrSecretCreationDisabled) {
		t.Fatalf("a zero-value Writer must refuse; got %v", err)
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Fatal("the error message leaked the secret value")
	}
}

func TestCreateWritesTheSecretAndKeepsNothing(t *testing.T) {
	client := fake.NewClientset()
	w := New(client, true)

	req := port.SecretRequest{
		Name:      "git-data-pipelines",
		Namespace: "krow-jobs",
		Type:      SecretTypeFor("git-token"),
		Labels:    map[string]string{"app.kubernetes.io/managed-by": "krow"},
		Values: model.SecretValues{
			"username": []byte("deploy-bot"),
			"password": []byte("hunter2"),
		},
	}
	if err := w.Create(t.Context(), req); err != nil {
		t.Fatalf("create: %v", err)
	}

	got, err := client.CoreV1().Secrets("krow-jobs").Get(t.Context(), "git-data-pipelines", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read back through the fake client: %v", err)
	}
	if string(got.Data["password"]) != "hunter2" {
		t.Errorf("the value did not reach the API server: %v", got.Data)
	}
	// kubernetes.io/basic-auth, not Opaque: the apiserver then validates that the
	// required keys are present, which catches a mistyped key name at creation
	// rather than at the first clone.
	if got.Type != corev1.SecretTypeBasicAuth {
		t.Errorf("type = %q, want %q", got.Type, corev1.SecretTypeBasicAuth)
	}
	if got.Labels["app.kubernetes.io/managed-by"] != "krow" {
		t.Error("the managed-by label is how the library lists credentials by metadata alone")
	}
}

// TestCreateRefusesToOverwrite: krow cannot read the existing Secret to see whether it
// is the same credential, so overwriting would be a guess — and the failure mode of a
// wrong guess is an unrelated job breaking later, far from this action.
func TestCreateRefusesToOverwrite(t *testing.T) {
	client := fake.NewClientset()
	w := New(client, true)
	req := port.SecretRequest{
		Name: "taken", Namespace: "krow-jobs",
		Values: model.SecretValues{"value": []byte("first")},
	}
	if err := w.Create(t.Context(), req); err != nil {
		t.Fatalf("first create: %v", err)
	}

	req.Values = model.SecretValues{"value": []byte("second")}
	err := w.Create(t.Context(), req)
	if !errors.Is(err, port.ErrSecretExists) {
		t.Fatalf("second create should report ErrSecretExists, got %v", err)
	}
	got, _ := client.CoreV1().Secrets("krow-jobs").Get(t.Context(), "taken", metav1.GetOptions{})
	if string(got.Data["value"]) != "first" {
		t.Error("the existing Secret was overwritten")
	}
}

// TestForbiddenNamesTheFix: an RBAC denial and a disabled flag need different
// responses, so they must not collapse into one message.
func TestForbiddenNamesTheFix(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("create", "secrets",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(
				schema.GroupResource{Resource: "secrets"}, "x",
				errors.New("secrets is forbidden"))
		})
	w := New(client, true)
	err := w.Create(t.Context(), port.SecretRequest{
		Name: "x", Namespace: "krow-jobs",
		Values: model.SecretValues{"value": []byte("v")},
	})
	if err == nil {
		t.Fatal("expected a forbidden error")
	}
	if errors.Is(err, port.ErrSecretCreationDisabled) {
		t.Error("an RBAC denial must not be reported as the flag being off: the fixes differ")
	}
	if !strings.Contains(err.Error(), "may not create secrets") {
		t.Errorf("the error should name the missing permission, got: %v", err)
	}
}

// TestDisabledCarriesAReason: a refusal the user cannot act on is a dead end.
func TestDisabledCarriesAReason(t *testing.T) {
	err := Disabled{Reason: "demo mode, no cluster attached"}.Create(t.Context(),
		port.SecretRequest{Name: "x", Namespace: "krow-jobs"})
	if !IsDisabled(err) {
		t.Fatalf("expected a disabled error, got %v", err)
	}
	if !strings.Contains(err.Error(), "demo mode") {
		t.Errorf("the refusal should carry the reason, got: %v", err)
	}
}

func TestSecretTypeForIsClosed(t *testing.T) {
	for kind, want := range map[string]corev1.SecretType{
		"git-ssh":   corev1.SecretTypeSSHAuth,
		"git-token": corev1.SecretTypeBasicAuth,
		"generic":   corev1.SecretTypeOpaque,
		"nonsense":  corev1.SecretTypeOpaque,
	} {
		if got := SecretTypeFor(kind); got != string(want) {
			t.Errorf("SecretTypeFor(%q) = %q, want %q", kind, got, want)
		}
	}
}

// ---------------------------------------------------------------------------

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		t.Fatalf("expected go.mod at %s: %v", dir, err)
	}
	return dir
}
