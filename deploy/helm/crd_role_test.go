package helm

import (
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// What the custom-resource Role grants: read the spec, write only the status, on every kind and in
// every configuration — including a release that still carries the removed `crd.authoring`, which
// used to widen it to create/update/delete. Asserted by value rather than by substring: a verb list is
// what an apiserver enforces, and `strings.Contains(out, "create")` passes over a Role that grants
// create on something else entirely.

// theKinds are the resources this Role covers. Named here so that adding one without deciding what
// krow may do with it fails a test. Definitions and runtimes were removed on 2026-11-17 (templates are
// authored on the screen, runtimes come from catalog.runtimes); TestTheRemovedKindsAreGone keeps them
// out.
var theKinds = []string{"projects", "inventories"}

func krowRole(t *testing.T, extra ...string) *rbacv1.Role {
	t.Helper()
	for _, doc := range documents(helmTemplate(t, extra...)) {
		if kindOf(t, doc) != "Role" {
			continue
		}
		role := &rbacv1.Role{}
		if err := yaml.UnmarshalStrict(doc, role); err != nil {
			t.Fatalf("decode Role: %v", err)
		}
		// The krow.dev Role, not the jobs one or ARC's. Identified by what it covers rather than by
		// its name, which is templated from the release.
		for _, rule := range role.Rules {
			if slices.Contains(rule.APIGroups, "krow.dev") {
				return role
			}
		}
	}
	t.Fatal("no Role covering krow.dev was rendered")
	return nil
}

// verbsFor returns the verbs granted on one resource, or nil when no rule names it.
func verbsFor(role *rbacv1.Role, resource string) []string {
	for _, rule := range role.Rules {
		if !slices.Contains(rule.APIGroups, "krow.dev") {
			continue
		}
		if slices.Contains(rule.Resources, resource) {
			return rule.Verbs
		}
	}
	return nil
}

// TestKrowCannotWriteItsOwnInput: krow is the compiler, something else owns the spec, krow owns nothing
// but the status — and this is what makes it a property of the grant rather than of the code's good
// manners. A compromised krow with this Role cannot author a job at all. The removed `crd.authoring`,
// still set on a release upgraded with --reuse-values, must not bring the write verbs back.
func TestKrowCannotWriteItsOwnInput(t *testing.T) {
	for _, extra := range [][]string{
		{"--set", "crd.enabled=true"},
		{"--set", "crd.enabled=true", "--set", "crd.authoring=true"},
	} {
		role := krowRole(t, extra...)
		for _, resource := range theKinds {
			if got := verbsFor(role, resource); !slices.Equal(got, []string{"get", "list", "watch"}) {
				t.Errorf("%v: %s.krow.dev is granted %v, want get/list/watch only", extra, resource, got)
			}
			if got := verbsFor(role, resource+"/status"); !slices.Equal(got, []string{"get", "update"}) {
				t.Errorf("%v: %s/status is granted %v, want get/update", extra, resource, got)
			}
		}
	}
}

// TestTheCRDRoleNeverGrantsAnythingOnSecrets, in the namespace the custom resources live in.
//
// The reason is the invariant the whole product is built on: this Role is where a `Credential` kind
// would first show up —
// a `Credential` *is* a Secret krow created, so a CR would have to name that Secret or carry its
// value, and either one needs a grant here.
func TestTheCRDRoleNeverGrantsAnythingOnSecrets(t *testing.T) {
	role := krowRole(t, "--set", "crd.enabled=true", "--set", "crd.authoring=true")

	for _, rule := range role.Rules {
		for _, resource := range rule.Resources {
			if strings.HasPrefix(resource, "secret") {
				t.Errorf("the custom-resource Role grants %v on %q. Credentials are not publishable "+
					"and this Role is where that would first become possible", rule.Verbs, resource)
			}
		}
		// And no credentials.krow.dev either, which is the shape a Credential CRD would take.
		if slices.Contains(rule.Resources, "credentials") {
			t.Error("the Role covers credentials.krow.dev; that kind is closed permanently")
		}
	}
}

// TestTheChartShipsACRDForEveryKindKrowReads.
//
// Nothing else asserts this, and the failure it prevents is silent by design. A krow that cannot
// watch one of these kinds logs an error and carries on — deliberately, because an instance whose
// repositories were all registered on a screen is a working instance — so a CRD missing from the
// chart presents as a reconciler that reconciles nothing, on an install that looks healthy.
//
// `--include-crds` is needed because `helm template` omits crds/ by default. Worth knowing on its
// own: a rendered manifest produced without it and applied with kubectl installs a krow whose
// GitOps door is not there. And Helm installs a crds/ directory **once, on first install, and never
// upgrades it** — so adding a kind here is only half the job; an existing cluster needs the file
// applied by hand, which is why every one of these carries that sentence in its own header.
func TestTheChartShipsACRDForEveryKindKrowReads(t *testing.T) {
	out := string(helmTemplate(t, "--include-crds", "--set", "crd.enabled=true"))
	for _, resource := range theKinds {
		if !strings.Contains(out, resource+".krow.dev") {
			t.Errorf("no CustomResourceDefinition for %s.krow.dev. krow logs and carries on when it "+
				"cannot watch a kind, so this installs cleanly and reconciles nothing", resource)
		}
	}
	// A credential is not among them and must never be: one *is* a Secret krow created, so a CR
	// would have to name that Secret or carry its value. GitOps over credentials belongs to
	// External Secrets or Sealed Secrets, beside krow.
	if strings.Contains(out, "credentials.krow.dev") {
		t.Error("the chart ships a Credential CRD; that kind is closed permanently")
	}
}

// TestTheRemovedKindsAreGone: no CRD, no grant, for the two kinds krow stopped reading. A grant on a
// kind nothing reads is a permission with no purpose; a CRD for one is an object Argo CD would keep
// applying and nobody would compile.
func TestTheRemovedKindsAreGone(t *testing.T) {
	role := krowRole(t, "--set", "crd.enabled=true")
	out := string(helmTemplate(t, "--include-crds", "--set", "crd.enabled=true"))
	for _, resource := range []string{"definitions", "runtimes"} {
		if got := verbsFor(role, resource); got != nil {
			t.Errorf("%s.krow.dev is still granted %v", resource, got)
		}
		if strings.Contains(out, "name: "+resource+".krow.dev") {
			t.Errorf("the chart still ships a CRD for %s.krow.dev", resource)
		}
	}
}
