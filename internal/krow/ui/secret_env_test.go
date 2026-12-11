package ui

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"krow/internal/krow/catalog"
	"krow/internal/krow/model"
)

// A secret reference may not take a variable the runtime already sets.
//
// This is the user-reachable half of the same defect that took the seeded Go definition out at
// startup: the emitter concatenates the runtime's env and the secret refs onto one container,
// and Kubernetes merges env by name, so a repeat is a refused apply rather than an override.
// The catalog loader covers the operator-authored side; nothing covered this one, because
// model.Validate cannot see the catalog by design.
//
// The distances involved are the point. Saved definition to failed apply is a different screen
// and often a different day, and the apiserver's message names a container and a key — never
// the row that was typed.
func TestASecretCannotTakeAVariableTheRuntimeSets(t *testing.T) {
	s := serverWithCatalog(t)

	spec := model.DefinitionSpec{
		Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "go-1.26"},
		SecretRefs: []model.SecretRef{{
			Name: "cache", Target: model.SecretTargetEnv, EnvName: "GOMODCACHE",
		}},
	}

	errs := s.checkSecretEnvNames(spec)
	if len(errs) != 1 {
		t.Fatalf("got %d errors, want 1: %+v", len(errs), errs)
	}
	// The path is what puts the message on the row the user filled in — attachRowErrors reads
	// exactly this key into the destination column. A correct message on the wrong field is a
	// form that highlights nothing.
	if errs[0].Field != "secretRefs[0].envName" {
		t.Errorf("error is on field %q, want secretRefs[0].envName", errs[0].Field)
	}
	if !strings.Contains(errs[0].Message, "GOMODCACHE") {
		t.Errorf("the message does not name the variable: %q", errs[0].Message)
	}
	if !strings.Contains(errs[0].Message, "go-1.26") {
		t.Errorf("the message does not name the runtime that claims it: %q", errs[0].Message)
	}
}

// The ordinary case must stay ordinary: a secret whose name nobody else uses passes.
// Without this, a check that refused everything would look just as green.
func TestAnUnclaimedVariableIsAccepted(t *testing.T) {
	s := serverWithCatalog(t)

	spec := model.DefinitionSpec{
		Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "go-1.26"},
		SecretRefs: []model.SecretRef{{
			Name: "token", Target: model.SecretTargetEnv, EnvName: "API_TOKEN",
		}},
	}
	if errs := s.checkSecretEnvNames(spec); len(errs) != 0 {
		t.Errorf("a free variable name was refused: %+v", errs)
	}
}

// injectEnv reaches the container only when the definition declares requirements to install,
// and the check has to gate on the same thing the emitter does. Gating on less would refuse a
// name that is genuinely free; gating on more would let the collision through.
func TestInjectedVariablesAreClaimedOnlyWhenPackagesAreInstalled(t *testing.T) {
	s := serverWithCatalog(t)

	ref := model.SecretRef{Name: "p", Target: model.SecretTargetEnv, EnvName: "PYTHONPATH"}

	withDeps := model.DefinitionSpec{
		Runtime:      model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
		SecretRefs:   []model.SecretRef{ref},
		Dependencies: model.DependencySpec{Manager: model.DependencyManagerPip},
	}
	if errs := s.checkSecretEnvNames(withDeps); len(errs) != 1 {
		t.Errorf("PYTHONPATH is injected when pip runs, so it is taken; got %d errors", len(errs))
	}

	noDeps := model.DefinitionSpec{
		Runtime:    model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
		SecretRefs: []model.SecretRef{ref},
	}
	if errs := s.checkSecretEnvNames(noDeps); len(errs) != 0 {
		t.Errorf("with no package manager nothing is injected, so PYTHONPATH is free: %+v", errs)
	}
}

// A custom image contributes no env krow can see, so there is nothing to check against and
// nothing may be refused. Whatever the image sets internally never appears in the manifest,
// so it cannot produce a duplicate key either.
func TestACustomImageClaimsNothing(t *testing.T) {
	s := serverWithCatalog(t)

	spec := model.DefinitionSpec{
		Runtime: model.RuntimeSelector{Kind: model.RuntimeCustomImage, Ref: ""},
		SecretRefs: []model.SecretRef{{
			Name: "cache", Target: model.SecretTargetEnv, EnvName: "GOMODCACHE",
		}},
	}
	if errs := s.checkSecretEnvNames(spec); len(errs) != 0 {
		t.Errorf("a custom image refused a variable it never declared: %+v", errs)
	}
}

// A secret mounted as a file has no variable name at all, so it cannot collide with one.
// Worth pinning: the two targets share a column in the form, and a check that ignored Target
// would read EnvName off a file reference — empty, and empty collides with nothing only by
// luck rather than by rule.
func TestAFileSecretIsNotCheckedForVariableNames(t *testing.T) {
	s := serverWithCatalog(t)

	spec := model.DefinitionSpec{
		Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "go-1.26"},
		SecretRefs: []model.SecretRef{{
			Name: "kubeconfig", Target: model.SecretTargetFile, MountPath: "/secrets/kubeconfig",
		}},
	}
	if errs := s.checkSecretEnvNames(spec); len(errs) != 0 {
		t.Errorf("a file-mounted secret was checked as a variable: %+v", errs)
	}
}

// serverWithCatalog builds a Server over a catalog written to a temp directory, loaded through
// the real loader so the descriptors these tests rely on have passed the same validation the
// shipped ones do. Two runtimes, each carrying one of the two shapes under test: a variable in
// spec.env, and a variable injected only when a manager runs.
func serverWithCatalog(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()

	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	const digest = "sha256:1ecb7edf62a0408027bd5729dfd6b1b8766e578e8df93995b225dfd0944eb651"

	write("go.yaml", `
apiVersion: krow.dev/v1alpha1
kind: Runtime
metadata:
  name: go-1.26
spec:
  image:
    repository: docker.io/library/golang
    digest: `+digest+`
  command: ["go", "run"]
  codeMountPath: /krow/code
  env:
    - name: GOMODCACHE
      value: /deps/pkg/mod
`)
	write("python.yaml", `
apiVersion: krow.dev/v1alpha1
kind: Runtime
metadata:
  name: python-3.12
spec:
  image:
    repository: docker.io/library/python
    digest: `+digest+`
  command: ["python"]
  codeMountPath: /krow/code
  dependencies:
    manager: pip
    image:
      repository: docker.io/library/python
      digest: `+digest+`
    installCommand: ["pip", "install"]
    targetDir: /deps
    injectEnv:
      - name: PYTHONPATH
        value: /deps
`)

	loader := catalog.NewLoader(dir)
	if _, err := loader.Reload(); err != nil {
		t.Fatalf("load the test catalog: %v", err)
	}
	return &Server{Logger: slog.New(slog.DiscardHandler), Catalog: loader}
}
