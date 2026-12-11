package emit

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// The organisation's package cache: a claim the *owner* provides, filled in for every definition
// that names none of its own.
//
// It arrives on port.BuildInput and not in the spec, which is the property most of these assert
// around: a fact about who owns a job must not enter the spec hash, or moving a definition between
// organisations would re-emit its manifests and register as drift.

// cacheVolume returns the deps-cache volume from a pod spec, and whether it is there at all.
func cacheVolume(t *testing.T, pod corev1.PodSpec) (corev1.Volume, bool) {
	t.Helper()
	for _, v := range pod.Volumes {
		if v.Name == volumeDepsCache {
			return v, true
		}
	}
	return corev1.Volume{}, false
}

func cacheInput(t *testing.T) port.BuildInput {
	t.Helper()
	in := buildInput()
	// A runtime that declares a cache directory: without one there is nothing to mount, which is
	// its own test below.
	in.Definition.Spec.Dependencies.Manager = model.DependencyManagerPip
	in.Definition.Spec.Dependencies.Requirements = []string{"requests==2.32.3"}
	return in
}

func mustBuild(t *testing.T, in port.BuildInput) corev1.PodSpec {
	t.Helper()
	b := New("docker.io/alpine/git@" + testDigest)
	m, err := b.BuildScheduled(context.Background(), in)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return m.CronJob.Spec.JobTemplate.Spec.Template.Spec
}

// With neither, nothing is mounted — the state every definition was in before this existed.
func TestNoCacheIsMountedWhenNeitherTheJobNorItsOwnerNamesOne(t *testing.T) {
	if _, ok := cacheVolume(t, mustBuild(t, cacheInput(t))); ok {
		t.Error("a cache volume was emitted with no claim to mount")
	}
}

// A runtime that declares no cache directory mounts nothing, whatever cache the definition names.
//
// ansible is the real case: ansible-galaxy has no download cache to point at, because installing
// *is* downloading. Mounting a volume nothing writes to would be a cache in name only, and the
// screen would report one that never fills.
func TestARuntimeWithNoCacheDirectoryMountsNothing(t *testing.T) {
	in := cacheInput(t)
	in.Definition.Spec.Dependencies.CacheClaim = "krow-pip-cache"
	in.Runtime.Spec.Dependencies.CacheDir = ""

	pod := mustBuild(t, in)
	if _, ok := cacheVolume(t, pod); ok {
		t.Fatal("a cache volume was emitted for a runtime that declares no cache directory")
	}
	// And no environment variable pointing at one either, which would be the same lie in a
	// different place.
	for _, c := range pod.InitContainers {
		for _, e := range c.Env {
			if strings.Contains(e.Name, "CACHE") {
				t.Errorf("%s sets %s=%q with nothing mounted", c.Name, e.Name, e.Value)
			}
		}
	}
}
