package crd_test

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"krow/internal/krow/model"
)

// The CRD schema is hand-written, and these are what make that safe.
//
// Hand-written because it is the review surface for what an operator may declare — the same reason
// the emitter's manifests are goldens rather than assertions. A generated 900-line file is one
// nobody reads, and the interesting content here is the *absences*.
//
// The cost of hand-writing is drift, and drift in exactly the direction that hurts: a field added to
// a spec and forgotten in the schema is a field the apiserver prunes, so a CR that declares it
// applies cleanly and does nothing. The *SchemaCoversTheModel tests walk the Go type by reflection
// and fail the build for that.

func specProperties(t *testing.T, plural string) map[string]any {
	t.Helper()
	path := filepath.Join("..", "..", "..", "deploy", "helm", "krow", "crds", "krow.dev_"+plural+".yaml")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the CRD: %v", err)
	}
	var doc struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema map[string]any `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatalf("parse the CRD: %v", err)
	}
	if len(doc.Spec.Versions) != 1 {
		t.Fatalf("the CRD declares %d versions; this test assumes one", len(doc.Spec.Versions))
	}
	props, _ := doc.Spec.Versions[0].Schema.OpenAPIV3Schema["properties"].(map[string]any)
	spec, _ := props["spec"].(map[string]any)
	out, _ := spec["properties"].(map[string]any)
	if len(out) == 0 {
		t.Fatal("the CRD has no spec properties")
	}
	return out
}

// TestTheInventorySchemaCoversTheModel is the same walk over the Inventory CRD, and it is the one whose
// absence has already cost something.
//
// The Inventory CR exists because a *pruned* field went unnoticed: a Definition carrying the
// pre-2026-08-10 `spec.inventory` block applied cleanly against a schema that no longer declared it,
// and the job it produced named no hosts. Silence is what a structural schema does with a field it
// does not know, so the only defence is a test that walks the model and the schema together.
func TestTheInventorySchemaCoversTheModel(t *testing.T) {
	props := specProperties(t, "inventories")
	var missing []string
	walk(reflect.TypeFor[model.InventorySpec](), "spec", props, &missing, nil)
	slices.Sort(missing)
	for _, path := range missing {
		t.Errorf("%s is in model.InventorySpec and not in the Inventory CRD schema.\n"+
			"  The apiserver prunes what the schema does not declare, silently — which is exactly how\n"+
			"  a fleet of twelve hosts became a job that ran against none.\n"+
			"  Add it to deploy/helm/krow/crds/krow.dev_inventories.yaml.", path)
	}
}

// TestTheInventoryCRCarriesNoSecret. The two fields here are a host list and a set of host keys, and
// the second is admissible *because* a host key is public by construction — every client is handed
// one on connect. The credential this replaced could never have been a CR for the opposite reason,
// and the natural next request ("let an inventory carry the key it logs in with") is the one this
// test exists to fail.
func TestTheInventoryCRCarriesNoSecret(t *testing.T) {
	props := specProperties(t, "inventories")
	for name := range props {
		switch name {
		// source names a repository and a path in it: where the host list is, never a credential. The
		// repository's own credential stays on the Project, resolved by the library.
		case "displayName", "description", "content", "knownHosts", "source":
		default:
			t.Errorf("the Inventory schema declares %q. An inventory is a list of doors and never a "+
				"key: anything confidential here would be readable by everyone who can read the "+
				"resource, which is not how krow holds a secret.", name)
		}
	}
}

// TestTheProjectSchemaCoversTheModel is the same walk over the Project CRD.
//
// Same failure, and one field of this spec makes it sharper than most: a pruned `knownHosts` leaves
// a repository whose every ssh clone fails host key verification, against a forge that is up, with
// the file sitting correctly in git and `kubectl apply` having said `configured`.
func TestTheProjectSchemaCoversTheModel(t *testing.T) {
	props := specProperties(t, "projects")
	var missing []string
	walk(reflect.TypeFor[model.ProjectSpec](), "spec", props, &missing, nil)
	slices.Sort(missing)
	for _, path := range missing {
		t.Errorf("%s is in model.ProjectSpec and not in the Project CRD schema.\n"+
			"  The apiserver prunes what the schema does not declare, silently.\n"+
			"  Add it to deploy/helm/krow/crds/krow.dev_projects.yaml.", path)
	}
}

// TestTheProjectCRCannotNameASecret.
//
// `credentialRef` is a name and belongs here; a *resolved Secret name* does not, and the two are one
// careless field apart. A repository is where a clone's credential is chosen,
// so "let it name the Secret directly" is the shortcut somebody will reach for the first time a
// credential lives outside krow's library.
func TestTheProjectCRCannotNameASecret(t *testing.T) {
	props := specProperties(t, "projects")
	for name := range props {
		switch name {
		case "displayName", "description", "url", "defaultRefKind", "defaultRevision",
			"defaultPath", "defaultEntrypoint", "credentialRef", "knownHosts":
		default:
			t.Errorf("the Project schema declares %q. Everything in this spec is readable by anyone "+
				"who can read the resource, and a credential is a Secret krow created whose name is "+
				"derived and never submitted — see model.CredentialSecretName.", name)
		}
	}
}

// walk compares a Go struct against a schema's properties map.
//
// Only the shape is checked — field presence and nesting — and deliberately not the types. A type
// mismatch is caught by the apiserver at apply time with a legible message; a *missing* field is
// caught by nothing at all, which is why that is the one this looks for.
func walk(t reflect.Type, path string, props map[string]any, missing *[]string, skip map[string]bool) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return
	}
	for f := range t.Fields() {
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		child := path + "." + name
		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		isList := ft.Kind() == reflect.Slice && ft.Elem().Kind() != reflect.Uint8
		lookupPath := child
		if isList {
			lookupPath = child + "[]"
		}
		if skip[lookupPath] || skip[child] {
			continue
		}

		entry, ok := props[name].(map[string]any)
		if !ok {
			*missing = append(*missing, lookupPath)
			continue
		}
		switch {
		case isList:
			elem := ft.Elem()
			for elem.Kind() == reflect.Pointer {
				elem = elem.Elem()
			}
			if elem.Kind() != reflect.Struct {
				continue
			}
			items, _ := entry["items"].(map[string]any)
			sub, _ := items["properties"].(map[string]any)
			walkChildren(elem, child+"[]", sub, missing, skip)
		case ft.Kind() == reflect.Struct:
			sub, _ := entry["properties"].(map[string]any)
			walkChildren(ft, child, sub, missing, skip)
		}
	}
}

func walkChildren(t reflect.Type, path string, props map[string]any, missing *[]string, skip map[string]bool) {
	if props == nil {
		// A struct the schema declared without properties. Every field under it is unreachable.
		*missing = append(*missing, path+".*")
		return
	}
	walk(t, path, props, missing, skip)
}
