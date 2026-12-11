package crd_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"krow/internal/krow/crd"
)

// The example manifests, checked against the schemas that decide what survives an apply.
//
// This test exists because the same trap has now been sprung three times, and the third time was in
// the documentation. A structural schema **prunes a field it does not declare, silently**: the
// object applies, `kubectl` says `configured`, and the value is gone. There is no warning, no
// deprecation window, and no way to notice by reading the result.
//
// The first time it cost a fleet: a Definition CR carrying the pre-2026-08-10 `spec.inventory` block
// applied cleanly and left an Ansible job naming no hosts, which ansible reports as a success having
// touched nothing. The second was a Runtime CRD enum still listing credential types that no longer
// exist. The third is what this file guards — `examples/` still *taught* the inline inventory, so
// anyone copying the file krow ships would have reproduced the first failure exactly.
//
// An example is documentation that executes. Nothing else in the repository reads these files, so
// they drifted the moment the schema moved, and the only reader who would have found out is somebody
// following the instructions.
func TestEveryExampleManifestSurvivesItsSchema(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "examples")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read examples: %v", err)
	}

	// The plural for each kind krow ships a CRD for. A kind that is not here is one this test cannot
	// check, so an example using it fails rather than passing quietly — the failure mode being
	// guarded against is precisely "nothing looked at it".
	plurals := map[string]string{
		"Inventory": "inventories",
		"Project":   "projects",
	}

	checked := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") && !strings.HasSuffix(e.Name(), ".yml") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		for i, doc := range bytes.Split(body, []byte("\n---")) {
			var head struct {
				APIVersion string         `json:"apiVersion"`
				Kind       string         `json:"kind"`
				Spec       map[string]any `json:"spec"`
			}
			if err := yaml.Unmarshal(doc, &head); err != nil {
				// A document this test cannot parse is not necessarily broken — examples/ also holds
				// playbooks and python. Only krow's own kinds are its business.
				continue
			}
			if !strings.HasPrefix(head.APIVersion, crd.Group+"/") {
				continue
			}
			plural, known := plurals[head.Kind]
			if !known {
				t.Errorf("%s document %d declares kind %q, which this test does not know how to "+
					"check. Add it to `plurals` — an example nothing validates is an example that "+
					"drifts the next time a schema moves.", e.Name(), i, head.Kind)
				continue
			}
			checked++
			assertDeclared(t, e.Name(), head.Kind, head.Spec, specProperties(t, plural))
		}
	}
	if checked == 0 {
		t.Fatal("no example manifest was checked; this test is looking at the wrong directory")
	}
}

// assertDeclared walks a manifest's spec against the schema's properties, recursively.
//
// Recursive rather than one level deep, because pruning is: a nested field the schema does not
// declare is dropped exactly as a top-level one is, and `spec.code.git.knownHosts` is precisely the
// kind of place a rename lands.
func assertDeclared(t *testing.T, file, kind string, value map[string]any, props map[string]any) {
	t.Helper()
	for name, v := range value {
		declared, ok := props[name].(map[string]any)
		if !ok {
			t.Errorf("%s: %s spec sets %q, which its CRD schema does not declare.\n"+
				"  The apiserver prunes it silently — the object applies, kubectl says `configured`,\n"+
				"  and the value is gone. Either add it to the schema or stop teaching it.",
				file, kind, name)
			continue
		}
		// Recurse only where both sides are objects. A schema with x-kubernetes-preserve-unknown-fields
		// keeps what it is given, so anything under it is out of scope for this check.
		child, isMap := v.(map[string]any)
		if !isMap {
			continue
		}
		if preserve, _ := declared["x-kubernetes-preserve-unknown-fields"].(bool); preserve {
			continue
		}
		grand, hasProps := declared["properties"].(map[string]any)
		if !hasProps {
			continue
		}
		assertDeclared(t, file, kind, child, grand)
	}
}
