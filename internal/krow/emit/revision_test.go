package emit

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// Running a commit other than the one the definition pinned.
//
// The whole design rests on one property: the override travels *beside* the spec and never in it. A
// caller that instead rewrote spec.Code.Git.Revision would change the spec hash for one run, and the
// definition page — which compares the hash on the cluster's objects against the stored spec — would
// report drift on a definition nobody had edited. These tests pin both halves.

// gitBuildInput is a git-sourced definition with a pinned revision.
func gitBuildInput(t *testing.T) port.BuildInput {
	t.Helper()
	in := buildInput()
	in.Definition.Spec.Code = model.CodeSource{
		Kind: model.CodeSourceGit,
		Git: &model.GitSource{
			ProjectRef: "pipelines",
			URL:        "https://github.com/acme/etl.git",
			Revision:   pinnedRevision,
			Entrypoint: "run.py",
			Depth:      1,
		},
	}
	in.Definition.Spec.Defaults()
	if err := in.Definition.Spec.Validate(); err != nil {
		t.Fatalf("the fixture is not a valid definition: %v", err)
	}
	// Fixed rather than generated: the spec-hash comparison below is between two builds, and a run id
	// that varied would be one more difference to have to reason about. An on-demand build requires
	// one — the Job's name is derived from it.
	in.RunID = "01hq0000"
	return in
}

const (
	pinnedRevision  = "1111111111111111111111111111111111111111"
	deliveryCommit0 = "abcdef1234567890abcdef1234567890abcdef12"
)

// TestTheOverriddenRevisionReachesTheCloneAndNotTheSpecHash is the invariant.
func TestTheOverriddenRevisionReachesTheCloneAndNotTheSpecHash(t *testing.T) {
	b := New("docker.io/alpine/git@" + testDigest)

	in := gitBuildInput(t)
	pinned, err := b.BuildOnDemand(t.Context(), in)
	if err != nil {
		t.Fatalf("build with the pinned revision: %v", err)
	}

	in = gitBuildInput(t)
	in.Revision = deliveryCommit0
	followed, err := b.BuildOnDemand(t.Context(), in)
	if err != nil {
		t.Fatalf("build with an overridden revision: %v", err)
	}

	// The clone checks out the delivery's commit...
	if got := cloneRevision(t, followed); got != deliveryCommit0 {
		t.Errorf("the clone container checks out %q, want the delivery's commit %q", got, deliveryCommit0)
	}
	if got := cloneRevision(t, pinned); got != pinnedRevision {
		t.Errorf("without an override the clone checks out %q, want the pinned %q", got, pinnedRevision)
	}

	// ...and the spec hash does not move. This is the assertion the design exists for: a push is not
	// an edit, so the definition's identity must be byte-identical either way.
	if followed.SpecHash != pinned.SpecHash {
		t.Errorf("the spec hash changed with the revision override:\n  pinned   %s\n  followed %s\n"+
			"  A run would stamp a hash matching no stored definition, and the definition page would "+
			"report drift on a job nobody edited.", pinned.SpecHash, followed.SpecHash)
	}
}

// TestTheCommitThatRanIsRecordedOnThePod.
//
// The other side of keeping the override out of the hash: with the hash correctly unmoved, nothing
// else would answer "which commit did this build?", which is the first question anybody asks of a
// pipeline. Present only when it differs, so a run on the pinned revision does not carry an annotation
// implying an override happened.
func TestTheCommitThatRanIsRecordedOnThePod(t *testing.T) {
	b := New("docker.io/alpine/git@" + testDigest)

	in := gitBuildInput(t)
	in.Revision = deliveryCommit0
	followed, err := b.BuildOnDemand(t.Context(), in)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if got := followed.Job.Spec.Template.Annotations[AnnotationRevision]; got != deliveryCommit0 {
		t.Errorf("%s = %q, want %q", AnnotationRevision, got, deliveryCommit0)
	}

	plain, err := b.BuildOnDemand(t.Context(), gitBuildInput(t))
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if got, ok := plain.Job.Spec.Template.Annotations[AnnotationRevision]; ok {
		t.Errorf("a run on the pinned revision carries %s = %q, which claims an override that did "+
			"not happen", AnnotationRevision, got)
	}
}

// TestAnUnpinnedGitSourceIsStillRefusedWithAnOverride — an override is a per-run detail and does not
// excuse a definition that cannot run on its own. A scheduled occurrence and Run now have no delivery
// behind them and would have nothing to check out.
func TestAnUnpinnedGitSourceIsStillRefusedWithAnOverride(t *testing.T) {
	in := gitBuildInput(t)
	in.Definition.Spec.Code.Git.Revision = ""
	in.Revision = deliveryCommit0

	if _, err := New("docker.io/alpine/git@"+testDigest).BuildOnDemand(t.Context(), in); err == nil {
		t.Fatal("an unpinned git source was accepted because a revision was supplied for this run")
	}
}

// cloneRevision reads KROW_GIT_REVISION out of the clone init container.
func cloneRevision(t *testing.T, m port.Manifests) string {
	t.Helper()
	for _, c := range m.Job.Spec.Template.Spec.InitContainers {
		if v := envValue(c.Env, "KROW_GIT_REVISION"); v != "" {
			return v
		}
	}
	t.Fatalf("no clone container carrying KROW_GIT_REVISION; init containers: %v",
		containerNames(m.Job.Spec.Template.Spec.InitContainers))
	return ""
}

func envValue(env []corev1.EnvVar, name string) string {
	for _, e := range env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}

func containerNames(cs []corev1.Container) string {
	var names []string
	for _, c := range cs {
		names = append(names, c.Name)
	}
	return strings.Join(names, ", ")
}

// Who launched a run reaches the pod, where the archive reads it, and nothing else: the same template
// launched by two people is the same template, so the spec hash does not move — and a scheduled build,
// which nobody launched, carries no annotation claiming somebody did.
func TestLaunchedByIsAnAnnotationAndNotPartOfTheSpec(t *testing.T) {
	b := New("docker.io/alpine/git@" + testDigest)
	plain, err := b.BuildOnDemand(t.Context(), gitBuildInput(t))
	if err != nil {
		t.Fatal(err)
	}
	in := gitBuildInput(t)
	in.LaunchedBy = "alice"
	launched, err := b.BuildOnDemand(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	if got := launched.Job.Spec.Template.Annotations[AnnotationLaunchedBy]; got != "alice" {
		t.Errorf("%s = %q, want alice", AnnotationLaunchedBy, got)
	}
	if _, ok := plain.Job.Spec.Template.Annotations[AnnotationLaunchedBy]; ok {
		t.Error("a build nobody launched carries a launched-by annotation")
	}
	if launched.SpecHash != plain.SpecHash {
		t.Errorf("who launched a run moved the spec hash: %s, want %s", launched.SpecHash, plain.SpecHash)
	}
}
