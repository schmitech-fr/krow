package catalog

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// The shipped catalog is data, and data ships unreviewed by the compiler. Every check in
// validate is therefore only as good as something that runs it over the files that are
// actually in the image — which is what was missing when catalog/go-1.26.yaml declared
// GOMODCACHE in both spec.env and injectEnv. Nothing failed; the emitter produced a
// CronJob with two entries under one key, and the first sign of it was the apiserver
// refusing the object at demo startup, naming a container rather than a file.
func TestTheShippedCatalogLoads(t *testing.T) {
	dir := shippedCatalogDir(t)

	entries, order, err := readDir(dir)
	if err != nil {
		t.Fatalf("the shipped catalog does not load: %v", err)
	}
	if len(entries) == 0 {
		t.Fatalf("no runtimes loaded from %s; the test is not looking at the catalog", dir)
	}
	if len(entries) != len(order) {
		t.Errorf("%d entries but %d ordered names", len(entries), len(order))
	}

	// Named rather than counted: a count is a number to bump, and bumping it is not
	// evidence anybody looked. These two are here because both shipped the collision.
	for _, want := range []string{"go-1.26", "ruby-3.4"} {
		if _, ok := entries[want]; !ok {
			t.Errorf("runtime %q is not in the shipped catalog", want)
		}
	}
}

// The invariant the emitter relies on, asserted directly over the shipped files rather than
// only over a constructed descriptor: no runtime may set a variable in spec.env and again in
// its dependencies.injectEnv. Kubernetes merges env by name, so the overlap is not
// redundancy — it is an object the apiserver will not accept.
//
// Both real collisions were a name repeated at an *identical* value, which is why this reads
// as pedantic and is not: same-value duplication is exactly as fatal as a contradiction, and
// far easier to write.
func TestNoShippedRuntimeDeclaresAVariableTwice(t *testing.T) {
	entries, _, err := readDir(shippedCatalogDir(t))
	if err != nil {
		t.Fatalf("read the shipped catalog: %v", err)
	}
	for name, d := range entries {
		declared := make(map[string]string, len(d.Spec.Env))
		for _, e := range d.Spec.Env {
			declared[e.Name] = e.Value
		}
		for _, e := range d.Spec.Dependencies.InjectEnv {
			if v, dup := declared[e.Name]; dup {
				t.Errorf("runtime %s declares %s in both spec.env (%q) and injectEnv (%q); "+
					"the main container would carry two entries for one key",
					name, e.Name, v, e.Value)
			}
		}
	}
}

// And the check itself, so the rule survives a catalog that happens to be clean.
func TestADescriptorCannotDeclareAVariableInBothLists(t *testing.T) {
	const body = `
apiVersion: krow.dev/v1alpha1
kind: Runtime
metadata:
  name: collide
spec:
  image:
    repository: docker.io/library/golang
    digest: sha256:1ecb7edf62a0408027bd5729dfd6b1b8766e578e8df93995b225dfd0944eb651
  command: ["go", "run"]
  codeMountPath: /krow/code
  env:
    - name: GOMODCACHE
      value: /deps/pkg/mod
  dependencies:
    manager: go
    image:
      repository: docker.io/library/golang
      digest: sha256:1ecb7edf62a0408027bd5729dfd6b1b8766e578e8df93995b225dfd0944eb651
    installCommand: ["go", "mod", "download"]
    targetDir: /deps
    injectEnv:
      - name: GOMODCACHE
        value: /deps/pkg/mod
`
	_, err := Parse([]byte(body))
	if err == nil {
		t.Fatal("a descriptor declaring GOMODCACHE in spec.env and injectEnv was accepted")
	}
	// The error has to name the variable, or it sends the reader to diff two YAML blocks.
	if !strings.Contains(err.Error(), "GOMODCACHE") {
		t.Errorf("the refusal does not name the variable: %v", err)
	}
	// And it has to say what to do about it, in a file the operator owns and edits by hand.
	if !strings.Contains(err.Error(), "injectEnv") || !strings.Contains(err.Error(), "spec.env") {
		t.Errorf("the refusal does not name both lists, so the fix is ambiguous: %v", err)
	}
}

// Removing the overlap must not be achievable by removing the *variable*: a Go runtime with
// no GOMODCACHE at all writes its module cache under a read-only root and fails inside the
// toolchain, which is the confusing failure the catalog comments exist to prevent. This
// pins the surviving declaration to spec.env, where it applies to a run with no declared
// requirements too.
func TestTheInstallDirectoryStaysDeclaredForEveryRun(t *testing.T) {
	entries, _, err := readDir(shippedCatalogDir(t))
	if err != nil {
		t.Fatalf("read the shipped catalog: %v", err)
	}
	for name, want := range map[string]map[string]string{
		"go-1.26":  {"GOMODCACHE": "/deps/pkg/mod"},
		"ruby-3.4": {"GEM_HOME": "/deps", "GEM_PATH": "/deps"},
	} {
		d, ok := entries[name]
		if !ok {
			t.Errorf("runtime %q is missing", name)
			continue
		}
		got := make(map[string]string, len(d.Spec.Env))
		for _, e := range d.Spec.Env {
			got[e.Name] = e.Value
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s: spec.env[%s] is %q, want %q — a run without declared "+
					"requirements would not find its install directory", name, k, got[k], v)
			}
		}
	}
}

// shippedCatalogDir locates catalog/ from the test's working directory, which go test sets
// to the package directory. Resolved rather than hard-coded relative so a move of this
// package fails with a clear message instead of an empty glob that passes vacuously.
func shippedCatalogDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "..", "..", "catalog"))
	if err != nil {
		t.Fatalf("resolve the catalog directory: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the shipped catalog is not at %s: %v", dir, err)
	}
	return dir
}

// TestAnsibleRefusesJinjaAtLaunch pins the shipped descriptor's half of SEC-36: the check lives in
// apply, but it only runs for a runtime whose descriptor lists what to refuse.
func TestAnsibleRefusesJinjaAtLaunch(t *testing.T) {
	entries, _, err := readDir(shippedCatalogDir(t))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	rt, ok := entries["ansible-2.21"]
	if !ok {
		t.Fatal("ansible-2.21 is not in the catalog")
	}
	got := rt.Spec.Parameters.RefuseAtLaunch
	for _, want := range []string{"{{", "{%", "{#"} {
		if !slices.Contains(got, want) {
			t.Errorf("refuseAtLaunch = %q, missing %q", got, want)
		}
	}
}

// The shipped Ansible descriptor cuts a play into tasks, and tells an unreachable host from a failed
// one. Loaded from the file, so a pattern edited in the YAML is the pattern under test.
func TestTheShippedAnsibleRuntimeCutsAPlayIntoTasks(t *testing.T) {
	l := NewLoader(shippedCatalogDir(t))
	if _, err := l.Reload(); err != nil {
		t.Fatalf("load: %v", err)
	}
	rt, ok := l.Get("ansible-2.21")
	if !ok || rt.Spec.Logs.Tasks == nil {
		t.Fatal("ansible-2.21 declares no spec.logs.tasks")
	}
	p, err := model.NewTaskParser(*rt.Spec.Logs.Tasks)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	for _, line := range []string{
		"PLAY [Nodes] *****",
		"TASK [connect] *****",
		"ok: [a]",
		`fatal: [b]: UNREACHABLE! => {"msg": "timeout"}`,
		`fatal: [c]: FAILED! => {"msg": "no"}`,
		"PLAY RECAP *****",
		"a : ok=1 changed=0 unreachable=0 failed=0",
	} {
		p.Feed(line)
	}
	tasks, _ := p.Tasks()
	if len(tasks) != 1 || tasks[0].Counts[model.TaskUnreachable] != 1 || tasks[0].Counts[model.TaskFailed] != 1 ||
		tasks[0].Counts[model.TaskOK] != 1 || tasks[0].EndLine != 5 || tasks[0].Group != 0 {
		t.Fatalf("tasks = %+v", tasks)
	}
	// Each play is a group, which the pipeline view draws as one tile: a fleet's run is not a row of
	// hundreds of task tiles.
	if g := p.Groups(); len(g) != 1 || g[0].Name != "Nodes" || g[0].EndLine != 5 {
		t.Fatalf("groups = %+v", g)
	}
}
