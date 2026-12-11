package helm

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The repositories and fleets a release declares (values `projects:` and `inventories:`), rendered as
// the Project and Inventory resources krow's reconcilers read.

var servedKinds = []string{
	"--api-versions", "krow.dev/v1alpha1/Project",
	"--api-versions", "krow.dev/v1alpha1/Inventory",
}

func libraryArgs(extra ...string) []string {
	args := append([]string{"--set", "crd.enabled=true"}, servedKinds...)
	return append(args,
		append([]string{
			"--set-json", `projects=[{"name":"infra","displayName":"Infra","url":"https://github.com/acme/infra.git","defaultRefKind":"commit","defaultRevision":"0123456789abcdef0123456789abcdef01234567","credentialRef":"github-token"}]`,
			"--set-json", `inventories=[{"name":"edge","displayName":"Edge","content":"[edge]\nedge-01 ansible_host=10.42.7.11\n","knownHosts":"10.42.7.11 ssh-ed25519 AAAA\n"}]`,
		}, extra...)...)
}

// TestDeclaredLibraryRendersAsWritten: the spec is passed through as written, in the namespace krow
// reads, so the CRD schema stays the one definition of what is legal.
func TestDeclaredLibraryRendersAsWritten(t *testing.T) {
	for _, tc := range []struct {
		name, namespace string
		extra           []string
	}{
		{"release namespace", "krow", nil},
		{"crd.namespace", "krow-system", []string{"--set", "crd.namespace=krow-system"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			found := map[string]map[string]any{}
			for _, doc := range documents(helmTemplate(t, libraryArgs(tc.extra...)...)) {
				kind := kindOf(t, doc)
				if kind != "Project" && kind != "Inventory" {
					continue
				}
				var obj struct {
					APIVersion string `json:"apiVersion"`
					Metadata   struct {
						Name      string `json:"name"`
						Namespace string `json:"namespace"`
					} `json:"metadata"`
					Spec map[string]any `json:"spec"`
				}
				if err := yaml.Unmarshal(doc, &obj); err != nil {
					t.Fatalf("decode %s: %v", kind, err)
				}
				if obj.APIVersion != "krow.dev/v1alpha1" || obj.Metadata.Namespace != tc.namespace {
					t.Errorf("%s %s: apiVersion %q namespace %q", kind, obj.Metadata.Name, obj.APIVersion, obj.Metadata.Namespace)
				}
				if _, leaked := obj.Spec["name"]; leaked {
					t.Errorf("%s %s: the entry's name leaked into the spec", kind, obj.Metadata.Name)
				}
				found[kind+"/"+obj.Metadata.Name] = obj.Spec
			}
			if p := found["Project/infra"]; p == nil || p["url"] != "https://github.com/acme/infra.git" || p["credentialRef"] != "github-token" {
				t.Errorf("Project/infra rendered as %v", p)
			}
			if inv := found["Inventory/edge"]; inv == nil || !strings.Contains(inv["content"].(string), "edge-01 ansible_host=10.42.7.11") ||
				!strings.HasPrefix(inv["knownHosts"].(string), "10.42.7.11 ssh-ed25519") {
				t.Errorf("Inventory/edge rendered as %v", inv)
			}
		})
	}
}

// TestNothingIsDeclaredByDefault: an install that did not ask for GitOps renders no custom resource.
func TestNothingIsDeclaredByDefault(t *testing.T) {
	for _, doc := range documents(helmTemplate(t, "--set", "crd.enabled=true")) {
		if k := kindOf(t, doc); k == "Project" || k == "Inventory" {
			t.Errorf("the default values render a %s", k)
		}
	}
}

// TestDeclaredLibraryRefusesWhatWouldBeSilent: objects nothing reads, or a kind the cluster does not
// serve (the sync fails with "no matches for kind" — audit INFRA-16).
func TestDeclaredLibraryRefusesWhatWouldBeSilent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		contains string
	}{{
		name:     "crd.enabled off",
		args:     []string{"--set-json", `projects=[{"name":"infra","url":"https://x/y.git"}]`},
		contains: "crd.enabled is false",
	}, {
		name:     "the cluster lacks the Project CRD",
		args:     []string{"--set", "crd.enabled=true", "--set-json", `projects=[{"name":"infra","url":"https://x/y.git"}]`},
		contains: "does not serve krow.dev/v1alpha1 Project",
	}, {
		name: "the cluster lacks the Inventory CRD",
		args: []string{"--set", "crd.enabled=true", "--api-versions", "krow.dev/v1alpha1/Project",
			"--set-json", `inventories=[{"name":"edge","content":"h\n"}]`},
		contains: "does not serve krow.dev/v1alpha1 Inventory",
	}, {
		name:     "an entry with no name",
		args:     append(append([]string{"--set", "crd.enabled=true"}, servedKinds...), "--set-json", `inventories=[{"content":"h\n"}]`),
		contains: "every Inventory entry needs a name",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := helmTemplateErr(t, tc.args...)
			if err == nil {
				t.Fatal("expected the render to be refused, it succeeded")
			}
			if !strings.Contains(out, tc.contains) {
				t.Errorf("refusal should mention %q, got: %s", tc.contains, out)
			}
		})
	}
}

// TestAnUpgradeCarryingTheOldCRDValuesRenders: `helm upgrade --reuse-values` replays every crd.* key a
// release was installed with, including `authoring` (removed earlier) and a values file that never
// heard of projects/inventories. Each must still render.
func TestAnUpgradeCarryingTheOldCRDValuesRenders(t *testing.T) {
	for _, args := range [][]string{
		{"--set", "crd.enabled=true", "--set", "crd.authoring=true", "--set", "crd.namespace=krow-system", "--set", "crd.organisation=platform"},
		{"--set", "crd.enabled=true", "--set", "projects=null", "--set", "inventories=null"},
		{"--set", "crd.enabled=false", "--set", "crd.authoring=true"},
	} {
		if out, err := helmTemplateErr(t, args...); err != nil {
			t.Errorf("%v: render refused: %v\n%s", args, err, out)
		}
	}
}
