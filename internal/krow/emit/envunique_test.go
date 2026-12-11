package emit

import (
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"krow/internal/krow/catalog"
	"krow/internal/krow/model"
)

// No emitted container may name an environment variable twice.
//
// Kubernetes merges a container's env list by name, so a repeat is not last-wins — the apiserver
// refuses the object outright. The failure is far from its cause: the definition saves, the
// manifest renders, and the refusal arrives at apply time naming a container and a key rather than
// the catalog file or the form field that produced it.
//
// This is asserted here, over every shipped runtime, because the goldens cannot be: they cover a
// handful of scenarios on two runtimes, so the collision that actually shipped — GOMODCACHE in
// go-1.26's spec.env and again in its injectEnv, and the same shape in ruby-3.4 — was in no
// golden's blind spot by bad luck but by construction. A golden per runtime would be a lot of
// committed YAML to assert one property; this asserts the property.
//
// The catalog loader now refuses such a descriptor and ui.checkSecretEnvNames refuses the form's
// version of it. This is the backstop for a third source nobody has thought of, and it sits in the
// emitter because the emitter is where the lists are concatenated.
func TestNoEmittedContainerNamesAVariableTwice(t *testing.T) {
	dir, err := filepath.Abs(filepath.Join("..", "..", "..", "catalog"))
	if err != nil {
		t.Fatalf("resolve the catalog directory: %v", err)
	}
	loader := catalog.NewLoader(dir)
	if _, err := loader.Reload(); err != nil {
		t.Fatalf("load the shipped catalog: %v", err)
	}
	runtimes := loader.List()
	if len(runtimes) == 0 {
		t.Fatal("no runtimes loaded; this test is asserting nothing")
	}

	for _, rt := range runtimes {
		t.Run(rt.Metadata.Name, func(t *testing.T) {
			in := buildInput()
			in.Runtime = rt
			in.Definition.Spec.Runtime = model.RuntimeSelector{
				Kind: model.RuntimeCatalog, Ref: rt.Metadata.Name,
			}
			// Declare the runtime's own manager with a requirement, so the deps container is
			// emitted and injectEnv reaches the main one. A runtime with no manager keeps none
			// of that and is still worth building: spec.env alone can collide with a secret.
			in.Definition.Spec.Dependencies = model.DependencySpec{Manager: rt.Spec.Dependencies.Manager}
			if rt.Spec.Dependencies.Manager != model.DependencyManagerNone {
				in.Definition.Spec.Dependencies.Requirements = []string{"something"}
			}
			in.Definition.Spec.Defaults()

			m, err := (New("docker.io/alpine/git@" + testDigest)).BuildScheduled(t.Context(), in)
			if err != nil {
				t.Fatalf("build against runtime %s: %v", rt.Metadata.Name, err)
			}
			pod := m.CronJob.Spec.JobTemplate.Spec.Template.Spec
			for _, c := range append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...) {
				seen := map[string]string{}
				for _, e := range c.Env {
					// Values are kept so the message can say whether the two agreed, which is the
					// difference between a redundant line and a contradiction — and neither is
					// legal, which is the part that surprises people.
					if prev, dup := seen[e.Name]; dup {
						t.Errorf("container %q sets %s twice (%q then %q); the apiserver refuses "+
							"the whole object", c.Name, e.Name, prev, e.Value)
						continue
					}
					seen[e.Name] = e.Value
				}
			}
		})
	}
}

// A secret reference may not take a variable its runtime already sets — asserted here as the
// emitted consequence, where ui.checkSecretEnvNames asserts the refusal.
//
// Both are needed and they are not the same test. The UI one says the author is told; this one
// says what would have reached the cluster if they were not, which is the sentence that explains
// why the refusal is worth its friction.
func TestASecretTakingARuntimeVariableWouldEmitADuplicate(t *testing.T) {
	in := buildInput()
	// The python runtime the fixture already uses sets PYTHONPATH via injectEnv.
	rtEnv := in.Runtime.Spec.Env
	if len(rtEnv) == 0 {
		t.Fatal("the fixture runtime declares no env, so this test cannot collide with it")
	}
	clash := rtEnv[0].Name

	in.Definition.Spec.SecretRefs = append(in.Definition.Spec.SecretRefs, model.SecretRef{
		Name: "clashing", CredentialRef: "reporting-db", SecretName: "reporting-db",
		Key: "password", Target: model.SecretTargetEnv, EnvName: clash,
	})
	in.Definition.Spec.Defaults()

	m, err := (New("docker.io/alpine/git@" + testDigest)).BuildScheduled(t.Context(), in)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	main := mainContainerOf(t, m)
	count := 0
	for _, e := range main.Env {
		if e.Name == clash {
			count++
		}
	}
	if count < 2 {
		t.Fatalf("expected %s to appear twice once a secret claims it, got %d — if the emitter "+
			"now dedupes, ui.checkSecretEnvNames is no longer load-bearing and should be revisited "+
			"rather than left as a refusal with nothing behind it", clash, count)
	}
}
