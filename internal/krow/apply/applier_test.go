package apply

import (
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"krow/internal/krow/emit"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
	"krow/internal/krow/resolve"
)

// The apply path is the only thing in krow that writes to a cluster, so these tests are
// about what it sends and in what order — not about whether the manifests are right,
// which the emitter's golden tests already cover.

const digest = "sha256:57cd7c3a7a273101a6485ba99423ee568157882804b1124b4dd04266317710de"

func runtimeDescriptor() model.RuntimeDescriptor {
	return model.RuntimeDescriptor{
		APIVersion: "krow.dev/v1alpha1", Kind: "Runtime",
		Metadata: model.RuntimeMetadata{Name: "python-3.12", Language: "python", Version: "3.12"},
		Spec: model.RuntimeSpec{
			Image:         model.ImageRef{Repository: "docker.io/library/python", Digest: digest},
			WorkingDir:    "/workspace",
			CodeMountPath: "/krow/code",
			FileExtension: ".py",
			Command:       []string{"python"},
			ArgsTemplate:  []string{"{{ .CodePath }}"},
			Parameters:    model.ParameterMapping{Style: model.ParameterStyleEnv, EnvPrefix: "KROW_PARAM_"},
			Security:      model.SecurityDefaults{WritableDirs: []string{"/tmp"}},
		},
	}
}

func definition(scheduled bool) model.Definition {
	d := model.Definition{
		ObjectMeta: model.ObjectMeta{
			Name: "nightly-report", Namespace: "krow-jobs",
			UID: "01K1V8QW3RXG7Y2M4N6P8T0AB2", Generation: 3,
		},
		Spec: model.DefinitionSpec{
			Code: model.CodeSource{
				Kind:    model.CodeSourceSnippet,
				Snippet: &model.SnippetSource{Filename: "main.py", Content: "print(1)\n"},
			},
			Runtime:            model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"},
			Parameters:         []model.ParameterSpec{{Name: "day", Type: model.ParameterTypeString, Default: "today"}},
			ServiceAccountName: "krow-job-nightly-report",
		},
	}
	if scheduled {
		d.Spec.Schedule = &model.ScheduleSpec{Cron: "0 3 * * *"}
	}
	d.Spec.Defaults()
	return d
}

func applier(t *testing.T, client *fake.Clientset) *Cluster {
	t.Helper()
	lookup := func(name string) (model.RuntimeDescriptor, bool) {
		if name == "python-3.12" {
			return runtimeDescriptor(), true
		}
		return model.RuntimeDescriptor{}, false
	}
	// Network policies on, because these tests are about what the applier does with a *full* set of
	// manifests: the apply ordering, and which object a forbidden error names. The emitter's default
	// is off (see emit.Builder.NetworkPolicies) and the nil case is covered where it belongs, in
	// emit — an applier handed no policy simply skips it, which applier.go has always guarded.
	builder := emit.New("")
	builder.NetworkPolicies = true
	return New(client, resolve.New(lookup), builder, lookup,
		slog.New(slog.DiscardHandler))
}

// TestApplyOrderIsPrerequisitesThenWorkload: a partial apply must leave ConfigMaps
// without a workload — harmless and re-appliable — rather than a workload referencing
// objects that do not exist, which surfaces as a pod stuck in ContainerCreating with a
// message nobody connects back to the save.
func TestApplyOrderIsPrerequisitesThenWorkload(t *testing.T) {
	client := fake.NewClientset()
	var order []string
	// Both verbs, because the prerequisites are not all written the same way: everything is
	// server-side applied except the job ServiceAccount, which is created only if absent so that
	// krow never contends for an object the chart or a platform team owns. See
	// ensureServiceAccount. Watching only "patch" would have made this test blind to it.
	record := func(a k8stesting.Action) (bool, runtime.Object, error) {
		order = append(order, a.GetResource().Resource)
		return false, nil, nil
	}
	client.PrependReactor("patch", "*", record)
	client.PrependReactor("create", "*", record)

	got, err := applier(t, client).Apply(t.Context(), definition(true))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got.CronJobName != "krow-nightly-report" {
		t.Errorf("CronJobName = %q", got.CronJobName)
	}
	if got.SpecHash == "" {
		t.Error("SpecHash must be reported: it is what drift detection compares against")
	}

	if len(order) == 0 {
		t.Fatal("nothing was applied")
	}
	if last := order[len(order)-1]; last != "cronjobs" {
		t.Errorf("apply order was %v; the workload must be last", order)
	}
	// The ServiceAccount must come from a create, never a patch: a patch is what conflicted with
	// the Helm chart on a real cluster, and it is a verb the documented RBAC does not grant.
	for _, a := range client.Actions() {
		if a.GetResource().Resource == "serviceaccounts" &&
			(a.GetVerb() == "patch" || a.GetVerb() == "update") {
			t.Errorf("the ServiceAccount was %sd; it may only be created", a.GetVerb())
		}
	}
	for _, want := range []string{"configmaps", "serviceaccounts", "networkpolicies"} {
		if !contains(order, want) {
			t.Errorf("apply order %v is missing %s", order, want)
		}
	}
}

// TestApplyOfAnOnDemandDefinitionInstallsNoWorkload: nothing is scheduled until someone
// launches it, so saving must not create a Job. Creating one would make "on demand"
// mean "once now, plus whenever you press the button".
func TestApplyOfAnOnDemandDefinitionInstallsNoWorkload(t *testing.T) {
	client := fake.NewClientset()
	got, err := applier(t, client).Apply(t.Context(), definition(false))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got.CronJobName != "" {
		t.Errorf("CronJobName = %q, want empty for an on-demand definition", got.CronJobName)
	}
	jobs, err := client.BatchV1().Jobs("krow-jobs").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	if len(jobs.Items) != 0 {
		t.Errorf("saving an on-demand definition created %d Job(s)", len(jobs.Items))
	}
	if len(got.ConfigMaps) == 0 {
		t.Error("the prerequisites should still be applied, so a later launch is one create")
	}
}

// TestLaunchCreatesOneJobWithTheSuppliedValues: a manual run carries what the user just
// typed, which is the whole difference from a scheduled occurrence.
func TestLaunchCreatesOneJobWithTheSuppliedValues(t *testing.T) {
	client := fake.NewClientset()
	got, err := applier(t, client).Launch(t.Context(), definition(true),
		port.LaunchRequest{Parameters: port.ParameterValues{"day": "2026-07-01"}})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	if got.JobName == "" {
		t.Fatal("no Job name was reported")
	}
	if len(got.JobName) > 63 {
		t.Errorf("Job name is %d characters; a DNS label is 63", len(got.JobName))
	}

	jobs, err := client.BatchV1().Jobs("krow-jobs").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	if len(jobs.Items) != 1 {
		t.Fatalf("expected exactly one Job, got %d", len(jobs.Items))
	}
	job := jobs.Items[0]
	if got := job.Spec.Template.Annotations["krow.dev/parameters"]; !strings.Contains(got, "2026-07-01") {
		t.Errorf("the launch values did not reach the pod annotation: %s", got)
	}
	if got := job.Spec.Template.Annotations["krow.dev/trigger"]; got != "manual" {
		t.Errorf("trigger = %q, want manual", got)
	}
	// The archive keys on pod UID and needs one row per attempt.
	if job.Spec.Template.Spec.RestartPolicy != "Never" {
		t.Errorf("restartPolicy = %q, want Never", job.Spec.Template.Spec.RestartPolicy)
	}
}

// TestTwoLaunchesDoNotCollide: the run ID is what makes a second launch a second object
// rather than a conflict.
func TestTwoLaunchesDoNotCollide(t *testing.T) {
	client := fake.NewClientset()
	a := applier(t, client)
	first, err := a.Launch(t.Context(), definition(true), port.LaunchRequest{})
	if err != nil {
		t.Fatalf("first launch: %v", err)
	}
	second, err := a.Launch(t.Context(), definition(true), port.LaunchRequest{})
	if err != nil {
		t.Fatalf("second launch: %v", err)
	}
	if first.JobName == second.JobName {
		t.Errorf("two launches produced the same Job name %q", first.JobName)
	}
}

// TestConflictSurfacesRatherThanBeingForced: a conflict means another field manager owns
// fields krow set. Forcing is how two controllers fight forever, each looking correct in
// its own logs.
func TestConflictSurfacesRatherThanBeingForced(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("patch", "cronjobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(
			schema.GroupResource{Group: "batch", Resource: "cronjobs"},
			"krow-nightly-report", errors.New("conflict with another field manager"))
	})

	_, err := applier(t, client).Apply(t.Context(), definition(true))
	if err == nil {
		t.Fatal("expected the conflict to surface")
	}
	if !strings.Contains(err.Error(), "another controller owns fields") {
		t.Errorf("the error should explain the conflict, got: %v", err)
	}
	if !strings.Contains(err.Error(), "does not force-apply") {
		t.Errorf("the error should say krow did not override it, got: %v", err)
	}
}

// TestForbiddenNamesTheMissingPermission: "permission denied" sends someone to read
// logs; naming the verb and resource sends them to edit a Role.
func TestForbiddenNamesTheMissingPermission(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("patch", "networkpolicies", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(
			schema.GroupResource{Group: "networking.k8s.io", Resource: "networkpolicies"},
			"krow-nightly-report", errors.New("forbidden"))
	})
	_, err := applier(t, client).Apply(t.Context(), definition(true))
	if err == nil {
		t.Fatal("expected a forbidden error")
	}
	if !strings.Contains(err.Error(), "missing the permission") {
		t.Errorf("the error should name the missing permission, got: %v", err)
	}
	if !strings.Contains(err.Error(), "rbac.yaml") {
		t.Errorf("the error should point at where to fix it, got: %v", err)
	}
}

func TestUnknownRuntimeIsReportedNotGuessed(t *testing.T) {
	client := fake.NewClientset()
	d := definition(true)
	d.Spec.Runtime.Ref = "cobol-85"
	_, err := applier(t, client).Apply(t.Context(), d)
	if !errors.Is(err, port.ErrRuntimeUnknown) {
		t.Fatalf("expected ErrRuntimeUnknown, got %v", err)
	}
}

// TestScheduledRunsUseFrozenDefaults: a CronJob occurrence has nobody to prompt, so
// whatever is frozen in at save time is what runs. Worth pinning, because the
// alternative — an empty value — fails inside the container for a reason nobody
// connects back to the form.
func TestScheduledRunsUseFrozenDefaults(t *testing.T) {
	client := fake.NewClientset()
	if _, err := applier(t, client).Apply(t.Context(), definition(true)); err != nil {
		t.Fatalf("apply: %v", err)
	}
	cjs, err := client.BatchV1().CronJobs("krow-jobs").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list cronjobs: %v", err)
	}
	if len(cjs.Items) != 1 {
		t.Fatalf("expected one CronJob, got %d", len(cjs.Items))
	}
	assertFrozen(t, cjs.Items[0])
}

func assertFrozen(t *testing.T, cj batchv1.CronJob) {
	t.Helper()
	got := cj.Spec.JobTemplate.Spec.Template.Annotations["krow.dev/parameters"]
	if !strings.Contains(got, `"day":"today"`) {
		t.Errorf("parameter annotation = %s, want the declared default frozen in", got)
	}
}

func contains(haystack []string, needle string) bool {
	return slices.Contains(haystack, needle)
}

// TestASuppliedRunIDMakesASecondLaunchCollide is the idempotency a webhook needs.
//
// A redelivered hook must not start a second run, and krow keeps no record of what it has already
// launched — a table of seen deliveries would be state on the critical path of a launch. So the
// deduplication is Kubernetes': the run id goes into the Job name, the Job is *created* rather than
// applied, and the duplicate create is refused by the apiserver.
func TestASuppliedRunIDMakesASecondLaunchCollide(t *testing.T) {
	a := applier(t, fake.NewClientset())
	id := DeriveRunID("delivery-uuid-1")

	first, err := a.Launch(t.Context(), definition(true), port.LaunchRequest{RunID: id})
	if err != nil {
		t.Fatalf("first launch: %v", err)
	}
	second, err := a.Launch(t.Context(), definition(true), port.LaunchRequest{RunID: id})
	if err == nil {
		t.Fatalf("the redelivery created a second Job %q", second.JobName)
	}
	// Typed both ways (audit MAINT-9): port.ErrAlreadyExists is what the webhook asks, and the
	// apiserver's own error must still be reachable underneath it.
	if !errors.Is(err, port.ErrAlreadyExists) {
		t.Errorf("err = %v, want port.ErrAlreadyExists", err)
	}
	if !apierrors.IsAlreadyExists(err) {
		t.Errorf("err = %v, want the apiserver's AlreadyExists still reachable", err)
	}
	// And the name must actually carry the id, or the collision above was luck.
	if !strings.Contains(first.JobName, id) {
		t.Errorf("job name %q does not carry the run id %q", first.JobName, id)
	}
}

// TestADerivedRunIDDependsOnTheSeedAlone is what makes the collision above reliable.
//
// ulid.Derive puts the time in the leading bytes and the seed hash in the trailing ten, and the run
// id is taken from the tail — so two calls at different moments must agree. If someone later
// switches the truncation to the head, this fails rather than the idempotency quietly disappearing.
func TestADerivedRunIDDependsOnTheSeedAlone(t *testing.T) {
	if a, b := DeriveRunID("same-delivery"), DeriveRunID("same-delivery"); a != b {
		t.Errorf("same seed gave %q then %q", a, b)
	}
	if a, b := DeriveRunID("one"), DeriveRunID("two"); a == b {
		t.Errorf("different seeds gave the same id %q", a)
	}
	if got := DeriveRunID("x"); len(got) != RunIDLength {
		t.Errorf("length = %d, want %d — the Job name budget depends on it", len(got), RunIDLength)
	}
}

// Render is Apply without the apply: the objects an apply would send, and not one call to the cluster.
func TestRenderShowsWhatApplyWouldSendAndSendsNothing(t *testing.T) {
	client := fake.NewClientset()
	c := applier(t, client)
	for _, scheduled := range []bool{true, false} {
		out, err := c.Render(t.Context(), definition(scheduled))
		if err != nil {
			t.Fatalf("render (scheduled=%v): %v", scheduled, err)
		}
		want := map[bool]string{true: "kind: CronJob", false: "kind: Job"}[scheduled]
		if !strings.Contains(string(out), want) || !strings.Contains(string(out), "kind: ConfigMap") {
			t.Errorf("render (scheduled=%v) lacks %q or the ConfigMap:\n%s", scheduled, want, out)
		}
	}
	if n := len(client.Actions()); n != 0 {
		t.Errorf("render made %d calls to the cluster, want none: %v", n, client.Actions())
	}
}

// Removing the schedule removes the CronJob krow emitted — and only that. Before, "make it on-demand
// only" re-applied the prerequisites and left krow-<name> firing under a page that said on demand. A
// run already started is a separate Job and survives; a CronJob with the same name that krow did not
// emit for this definition is left alone.
func TestRemovingTheScheduleRemovesTheCronJobButNotItsRuns(t *testing.T) {
	client := fake.NewClientset()
	a := applier(t, client)
	ctx := t.Context()

	scheduled := definition(true)
	applied, err := a.Apply(ctx, scheduled)
	if err != nil || applied.CronJobName == "" {
		t.Fatalf("apply scheduled: %+v %v", applied, err)
	}
	running, err := a.Launch(ctx, scheduled, port.LaunchRequest{RunID: DeriveRunID("in-flight")})
	if err != nil {
		t.Fatalf("launch a run that is in progress: %v", err)
	}

	if _, err := a.Apply(ctx, definition(false)); err != nil {
		t.Fatalf("apply on demand: %v", err)
	}
	if _, err := client.BatchV1().CronJobs("krow-jobs").Get(ctx, applied.CronJobName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the CronJob survived its schedule being removed: err=%v", err)
	}
	if _, err := client.BatchV1().Jobs("krow-jobs").Get(ctx, running.JobName, metav1.GetOptions{}); err != nil {
		t.Errorf("the run in progress was removed with the CronJob: %v", err)
	}
}

func TestACronJobKrowDidNotEmitForThisJobIsLeftAlone(t *testing.T) {
	d := definition(false)
	foreign := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{
		Name: model.EmittedNamePrefix + d.Name, Namespace: d.Namespace,
		Labels: map[string]string{emit.LabelDefinitionID: "SOMEBODY-ELSE"},
	}}
	client := fake.NewClientset(foreign)
	if _, err := applier(t, client).Apply(t.Context(), d); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, err := client.BatchV1().CronJobs(d.Namespace).Get(t.Context(), foreign.Name, metav1.GetOptions{}); err != nil {
		t.Errorf("a CronJob emitted for another definition was deleted: %v", err)
	}
}

// Deleting a template removes its CronJob, and a run in progress survives.
func TestRemoveTakesTheCronJobAndLeavesTheRun(t *testing.T) {
	client := fake.NewClientset()
	a := applier(t, client)
	ctx := t.Context()
	d := definition(true)
	applied, err := a.Apply(ctx, d)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	running, err := a.Launch(ctx, d, port.LaunchRequest{RunID: DeriveRunID("running")})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	if err := a.Remove(ctx, d); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := client.BatchV1().CronJobs(d.Namespace).Get(ctx, applied.CronJobName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the CronJob survived the template's deletion: %v", err)
	}
	if _, err := client.BatchV1().Jobs(d.Namespace).Get(ctx, running.JobName, metav1.GetOptions{}); err != nil {
		t.Errorf("the run in progress was deleted: %v", err)
	}
}

// TestLaunchRefusesAValueTheRuntimeWouldEvaluate: Ansible templates its extra vars, so Jinja typed at
// launch would run inside the job beside the template's credentials (audit SEC-36). The author's own
// default, sent back unchanged by the launch form, still passes, and so does plain text.
func TestLaunchRefusesAValueTheRuntimeWouldEvaluate(t *testing.T) {
	rt := runtimeDescriptor()
	rt.Spec.Parameters = model.ParameterMapping{Style: model.ParameterStyleArgs,
		ArgTemplate: "--extra-vars={{ .JSON }}", RefuseAtLaunch: []string{"{{", "{%", "{#"}}
	lookup := func(name string) (model.RuntimeDescriptor, bool) { return rt, name == "python-3.12" }
	newApplier := func(client *fake.Clientset) *Cluster {
		return New(client, resolve.New(lookup), emit.New(""), lookup, slog.New(slog.DiscardHandler))
	}

	for _, v := range []string{"{{ lookup('pipe','id') }}", "{% if true %}x{% endif %}", "a {# b #}"} {
		client := fake.NewClientset()
		_, err := newApplier(client).Launch(t.Context(), definition(false),
			port.LaunchRequest{Parameters: port.ParameterValues{"day": v}})
		if !errors.Is(err, port.ErrLaunchValueRefused) {
			t.Errorf("%q: err = %v, want ErrLaunchValueRefused", v, err)
		}
		if err != nil && !strings.Contains(err.Error(), `parameter "day"`) {
			t.Errorf("%q: the refusal does not name the parameter: %v", v, err)
		}
		jobs, _ := client.BatchV1().Jobs("krow-jobs").List(t.Context(), metav1.ListOptions{})
		if len(jobs.Items) != 0 {
			t.Errorf("%q: a Job was created despite the refusal", v)
		}
	}

	d := definition(false)
	d.Spec.Parameters[0].Default = "{{ ansible_date_time.date }}"
	for _, v := range []string{"{{ ansible_date_time.date }}", "2026-07-01", "{ not jinja }"} {
		if _, err := newApplier(fake.NewClientset()).Launch(t.Context(), d,
			port.LaunchRequest{Parameters: port.ParameterValues{"day": v}}); err != nil {
			t.Errorf("%q: refused: %v", v, err)
		}
	}
}

// A fixed (hidden) parameter keeps the template's value whatever a launch sends for it; an asked one
// takes the launch value.
func TestALaunchCannotReplaceAFixedParameter(t *testing.T) {
	var d model.Definition
	d.Spec.Parameters = []model.ParameterSpec{
		{Name: "deploy_env", Type: model.ParameterTypeString, Default: "prod", Hidden: true},
		{Name: "target", Type: model.ParameterTypeString, Default: "staging"},
	}
	got := withoutFixed(d, port.ParameterValues{"deploy_env": "{{ lookup('pipe','id') }}", "target": "edge"})
	if _, ok := got["deploy_env"]; ok {
		t.Errorf("the launch value of a fixed parameter was kept: %v", got)
	}
	if got["target"] != "edge" {
		t.Errorf("an asked parameter lost its launch value: %v", got)
	}
}
