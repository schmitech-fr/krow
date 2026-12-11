package apply

import (
	"context"
	"log/slog"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"krow/internal/krow/emit"
	"krow/internal/krow/model"
)

// Pruning has one interesting failure mode and it is not "fails to delete".
//
// The dangerous direction is deleting too much: a ConfigMap unreferenced by the current
// CronJob may still be mounted by an occurrence running right now, and removing it turns a
// tidy-up into a job that dies mid-flight with a message about a missing volume. So the tests
// below spend most of their effort on what must *survive*.

const (
	pruneNS  = "krow-jobs"
	pruneUID = "01ABCDEF"
)

func pruneDefinition() model.Definition {
	d := model.Definition{Spec: model.DefinitionSpec{}}
	d.Name, d.Namespace, d.UID = "nightly-report", pruneNS, pruneUID
	return d
}

// krowConfigMap is one of ours: labelled with the definition ID and managed-by, which is what
// the prune selects on.
func krowConfigMap(name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: pruneNS,
		Labels: map[string]string{
			emit.LabelManagedBy:    emit.ManagedByValue,
			emit.LabelDefinitionID: pruneUID,
		},
	}}
}

// jobMounting is a Job whose pod reads the named ConfigMaps — one as a volume, one via
// envFrom, because the emitter uses both mechanisms and missing either would delete a live
// reference.
func jobMounting(name, volumeCM, envCM string) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: pruneNS,
			Labels: map[string]string{emit.LabelDefinitionID: pruneUID},
		},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{{
				Name: "code",
				VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: volumeCM},
				}},
			}},
			Containers: []corev1.Container{{
				Name: "main",
				EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: envCM},
				}}},
			}},
		}}},
	}
}

func newPruner(objects ...runtime.Object) *Cluster {
	return &Cluster{
		Client:       fake.NewClientset(objects...),
		FieldManager: FieldManagerName,
		Logger:       slog.New(slog.DiscardHandler),
	}
}

func configMapNames(t *testing.T, c *Cluster) map[string]bool {
	t.Helper()
	list, err := c.Client.CoreV1().ConfigMaps(pruneNS).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	out := map[string]bool{}
	for _, cm := range list.Items {
		out[cm.Name] = true
	}
	return out
}

// TestPruneKeepsWhatARunningJobMounts is the one that matters.
func TestPruneKeepsWhatARunningJobMounts(t *testing.T) {
	c := newPruner(
		krowConfigMap("krow-code-current"), // what this apply produced
		krowConfigMap("krow-params-current"),
		krowConfigMap("krow-code-inflight"), // an older one, still mounted by a running Job
		krowConfigMap("krow-params-inflight"),
		krowConfigMap("krow-code-orphan"), // nothing references this
		jobMounting("krow-nightly-report-abc12345", "krow-code-inflight", "krow-params-inflight"),
	)

	keep := []string{"krow-code-current", "krow-params-current"}
	if err := c.prune(context.Background(), pruneDefinition(), keep); err != nil {
		t.Fatalf("prune: %v", err)
	}

	got := configMapNames(t, c)
	for _, name := range []string{
		"krow-code-current", "krow-params-current",
		"krow-code-inflight", "krow-params-inflight",
	} {
		if !got[name] {
			t.Errorf("%s was deleted; a running occurrence still mounts it", name)
		}
	}
	if got["krow-code-orphan"] {
		t.Error("krow-code-orphan survived; nothing references it")
	}
}

// TestPruneKeepsWhatTheCronJobWillMount: the next occurrence does not exist yet, so its
// references live only in the CronJob's job template.
func TestPruneKeepsWhatTheCronJobWillMount(t *testing.T) {
	cronJob := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{
			Name: "krow-nightly-report", Namespace: pruneNS,
			Labels: map[string]string{emit.LabelDefinitionID: pruneUID},
		},
		Spec: batchv1.CronJobSpec{JobTemplate: batchv1.JobTemplateSpec{
			Spec: jobMounting("t", "krow-code-next", "krow-params-next").Spec,
		}},
	}
	c := newPruner(
		krowConfigMap("krow-code-next"),
		krowConfigMap("krow-params-next"),
		krowConfigMap("krow-code-ancient"),
		cronJob,
	)

	// Deliberately passing no keep list: everything reachable must come from the cluster, so
	// a caller that forgot to pass its own names still cannot destroy a live reference.
	if err := c.prune(context.Background(), pruneDefinition(), nil); err != nil {
		t.Fatalf("prune: %v", err)
	}

	got := configMapNames(t, c)
	if !got["krow-code-next"] || !got["krow-params-next"] {
		t.Error("the CronJob's next occurrence lost a ConfigMap it will mount")
	}
	if got["krow-code-ancient"] {
		t.Error("an unreachable ConfigMap survived")
	}
}

// TestPruneLeavesOtherPeoplesObjectsAlone: krow shares the namespace, and a label is not
// grounds for deleting something it did not make.
func TestPruneLeavesOtherPeoplesObjectsAlone(t *testing.T) {
	foreign := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: "someone-elses-config", Namespace: pruneNS,
		// Labelled with our definition ID — by hand, or by a controller copying labels — but
		// not managed by krow.
		Labels: map[string]string{emit.LabelDefinitionID: pruneUID},
	}}
	otherDefinition := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: "krow-code-of-another-job", Namespace: pruneNS,
		Labels: map[string]string{
			emit.LabelManagedBy:    emit.ManagedByValue,
			emit.LabelDefinitionID: "01ZZZZZZ",
		},
	}}
	c := newPruner(foreign, otherDefinition, krowConfigMap("krow-code-orphan"))

	if err := c.prune(context.Background(), pruneDefinition(), nil); err != nil {
		t.Fatalf("prune: %v", err)
	}

	got := configMapNames(t, c)
	if !got["someone-elses-config"] {
		t.Error("deleted a ConfigMap krow does not manage, on the strength of a label")
	}
	if !got["krow-code-of-another-job"] {
		t.Error("deleted another definition's ConfigMap")
	}
	if got["krow-code-orphan"] {
		t.Error("failed to delete its own orphan")
	}
}

// TestPruneIsBestEffort: a failure leaves objects behind and must not be reported as a failed
// save, because the save is what the user asked for and it succeeded.
func TestPruneIsBestEffort(t *testing.T) {
	c := newPruner(krowConfigMap("krow-code-orphan"))
	// No panic, no error escaping: pruneAfterApply swallows and logs.
	c.pruneAfterApply(context.Background(), pruneDefinition(), nil)
	if configMapNames(t, c)["krow-code-orphan"] {
		t.Error("the orphan survived a successful prune")
	}
}

// TestTheJobServiceAccountIsCreatedNotApplied is a regression test for a bug that only appeared
// on a real cluster.
//
// The Helm chart creates the default job ServiceAccount. The apply path used to server-side apply
// its own copy over it, so two field managers claimed the same object and every save and every
// launch failed with "another controller owns fields on this object" — krow refusing, correctly,
// to force-apply over what it took to be a competing controller. It was the chart.
//
// It also could never have worked under the documented RBAC, which grants `create` on
// serviceaccounts and not `patch`.
func TestTheJobServiceAccountIsCreatedNotApplied(t *testing.T) {
	ctx := context.Background()

	// Someone else's account, with fields krow must not touch.
	existing := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name: "krow-job-default", Namespace: pruneNS,
			Labels:      map[string]string{"app.kubernetes.io/managed-by": "Helm"},
			Annotations: map[string]string{"platform.example/owner": "infra"},
		},
	}
	c := newPruner(existing)

	// Record every write the applier attempts, so "did not patch" is asserted rather than
	// inferred from the object looking unchanged.
	var verbs []string
	c.Client.(*fake.Clientset).PrependReactor("*", "serviceaccounts",
		func(a k8stesting.Action) (bool, runtime.Object, error) {
			verbs = append(verbs, a.GetVerb())
			return false, nil, nil
		})

	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: "krow-job-default", Namespace: pruneNS},
	}
	if err := c.ensureServiceAccount(ctx, pruneNS, sa); err != nil {
		t.Fatalf("an existing ServiceAccount must not be an error: %v", err)
	}
	for _, v := range verbs {
		if v == "patch" || v == "update" {
			t.Errorf("the applier %sd an existing ServiceAccount; it may only create one", v)
		}
	}

	// The other owner's fields survive untouched.
	after, err := c.Client.CoreV1().ServiceAccounts(pruneNS).Get(ctx, "krow-job-default", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if after.Annotations["platform.example/owner"] != "infra" {
		t.Error("krow modified a ServiceAccount it did not create")
	}

	// And an absent one is created, or the job has no identity to run as.
	missing := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: "krow-job-etl", Namespace: pruneNS},
	}
	if err := c.ensureServiceAccount(ctx, pruneNS, missing); err != nil {
		t.Fatalf("a missing ServiceAccount must be created: %v", err)
	}
	if _, err := c.Client.CoreV1().ServiceAccounts(pruneNS).Get(ctx, "krow-job-etl", metav1.GetOptions{}); err != nil {
		t.Errorf("krow-job-etl was not created: %v", err)
	}
}

// TestPruneKeepsAMapAnotherTemplateStillMounts is BUG-37's transition. A code ConfigMap shared by two
// templates before its name carried the template is labelled with whichever applied last; deleting
// that one must not remove it while the other's CronJob still mounts it.
func TestPruneKeepsAMapAnotherTemplateStillMounts(t *testing.T) {
	shared := krowConfigMap("krow-code-9f3c2a7b41d0e85c")
	original := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{
			Name: "krow-original", Namespace: pruneNS,
			Labels: map[string]string{emit.LabelDefinitionID: "01ORIGINAL"},
		},
		Spec: batchv1.CronJobSpec{JobTemplate: batchv1.JobTemplateSpec{
			Spec: jobMounting("t", shared.Name, "krow-params-original").Spec,
		}},
	}
	c := newPruner(shared, original)

	if err := c.prune(context.Background(), pruneDefinition(), nil); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if !configMapNames(t, c)[shared.Name] {
		t.Error("deleted a code ConfigMap another template's CronJob still mounts")
	}
}
