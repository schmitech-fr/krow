package watch

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"krow/internal/archive"
	"krow/internal/krow/emit"
)

// The informer half, tested against the fake clientset — which is a real object tracker and
// serves watch, so the wiring under test is the wiring that ships.
//
// What these cover that the mapping tests cannot: that the selector matches what the emitter
// labels, that the initial list archives pods that terminated while nobody was watching, and
// that a re-delivery does not become a second row.

// recorder is the archive, narrowed and observable.
type recorder struct {
	mu       sync.Mutex
	rows     []archive.Execution
	sections [][]archive.LogSectionReader
	// notify is signalled after every write, so a test can wait for one instead of sleeping.
	notify chan struct{}
	// fail makes Put return an error, to check the watcher survives it.
	fail error
}

func newRecorder() *recorder {
	return &recorder{notify: make(chan struct{}, 64)}
}

// OnTerminated records the event. It also keeps the sections, because what the watcher resolved
// for the handler to read is part of what these tests assert.
func (r *recorder) OnTerminated(_ context.Context, ev archive.TerminationEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return r.fail
	}
	r.rows = append(r.rows, ev.Execution)
	r.sections = append(r.sections, ev.Sections)
	select {
	case r.notify <- struct{}{}:
	default:
	}
	return nil
}

func (r *recorder) all() []archive.Execution {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]archive.Execution(nil), r.rows...)
}

// waitForRows blocks until the recorder holds at least n rows.
func (r *recorder) waitForRows(t *testing.T, n int) []archive.Execution {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		if got := r.all(); len(got) >= n {
			return got
		}
		select {
		case <-r.notify:
		case <-deadline:
			t.Fatalf("timed out waiting for %d archived rows; have %d", n, len(r.all()))
		}
	}
}

const watchNS = "krow-jobs"

func succeededPod(name, uid string) *corev1.Pod {
	now := time.Now().UTC()
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: watchNS, UID: types.UID(uid),
			CreationTimestamp: metav1.Time{Time: now.Add(-time.Minute)},
			Labels: map[string]string{
				emit.LabelManagedBy:    emit.ManagedByValue,
				emit.LabelDefinition:   "nightly-report",
				emit.LabelDefinitionID: "01DEF",
			},
			Annotations: map[string]string{emit.AnnotationTrigger: "manual"},
			OwnerReferences: []metav1.OwnerReference{{
				Kind: "Job", Name: "krow-nightly-report-abc12345", UID: "job-1",
			}},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: emit.ContainerMain, Image: "python@sha256:aaa"}},
		},
		Status: corev1.PodStatus{
			Phase:     corev1.PodSucceeded,
			StartTime: &metav1.Time{Time: now.Add(-time.Minute)},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: emit.ContainerMain,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode:   0,
					FinishedAt: metav1.Time{Time: now},
				}},
			}},
		},
	}
}

func startWatcher(t *testing.T, client *fake.Clientset, sink Sink) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	w := New(client, sink, watchNS, slog.New(slog.DiscardHandler))
	// Short resync so the retry-on-resync behaviour is observable within a test.
	w.Resync = time.Second

	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := w.Run(ctx); err != nil && ctx.Err() == nil {
			t.Errorf("watcher stopped with an error: %v", err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// TestAPodThatTerminatesIsArchived is the loop the product exists for, end to end.
func TestAPodThatTerminatesIsArchived(t *testing.T) {
	client := fake.NewClientset()
	rec := newRecorder()
	startWatcher(t, client, rec)

	pod := succeededPod("krow-nightly-report-abc12345-x7k9p", "pod-1")
	if _, err := client.CoreV1().Pods(watchNS).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create pod: %v", err)
	}

	rows := rec.waitForRows(t, 1)
	got := rows[0]
	if got.PodUID != "pod-1" {
		t.Errorf("podUID = %q", got.PodUID)
	}
	if got.SourceKey != "01DEF" {
		t.Errorf("sourceKey = %q, so the row could not be attributed to its definition", got.SourceKey)
	}
	if got.Phase != archive.PhaseSucceeded {
		t.Errorf("phase = %q", got.Phase)
	}
	if got.JobName != "krow-nightly-report-abc12345" {
		t.Errorf("jobName = %q", got.JobName)
	}
}

// TestPodsThatTerminatedWhileNobodyWatchedAreArchivedOnStart: an informer's initial list is what
// recovers a restart, and it is the only recovery mechanism the watcher has. The residual gap —
// a pod the TTL controller deleted first — is failure mode 1 and cannot be closed from here.
func TestPodsThatTerminatedWhileNobodyWatchedAreArchivedOnStart(t *testing.T) {
	// Already terminal before the watcher exists.
	client := fake.NewClientset(
		succeededPod("krow-nightly-report-aaa-1", "pod-a"),
		succeededPod("krow-nightly-report-bbb-2", "pod-b"),
	)
	rec := newRecorder()
	startWatcher(t, client, rec)

	rows := rec.waitForRows(t, 2)
	seen := map[string]bool{}
	for _, r := range rows {
		seen[r.PodUID] = true
	}
	if !seen["pod-a"] || !seen["pod-b"] {
		t.Errorf("the initial list did not archive both pods: %v", seen)
	}
}

// TestARedeliveryProducesTheSameRow: at-least-once delivery is the informer's contract, so the
// row must be identical every time or the archive's upsert cannot make the duplicate harmless.
func TestARedeliveryProducesTheSameRow(t *testing.T) {
	client := fake.NewClientset()
	rec := newRecorder()
	startWatcher(t, client, rec)

	ctx := context.Background()
	pod := succeededPod("krow-nightly-report-abc12345-x7k9p", "pod-1")
	if _, err := client.CoreV1().Pods(watchNS).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create: %v", err)
	}
	first := rec.waitForRows(t, 1)[0]

	// An update that changes nothing the archive reads — the shape a resync or a status touch
	// takes.
	live, err := client.CoreV1().Pods(watchNS).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	live.Labels["unrelated"] = "change"
	if _, err := client.CoreV1().Pods(watchNS).Update(ctx, live, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update: %v", err)
	}

	rows := rec.waitForRows(t, 2)
	second := rows[len(rows)-1]
	if second.ID != first.ID {
		t.Errorf("a re-delivery produced a different row id (%s then %s); the archive would "+
			"keep the first row and file this one's parameters under an id nothing reads",
			first.ID, second.ID)
	}
	if second.PodUID != first.PodUID {
		t.Error("pod UID differed between deliveries, which would defeat the upsert")
	}
}

// TestForeignPodsAreNeverArchived: krow shares the namespace, and the selector is what keeps
// other people's pods out of someone's job history.
func TestForeignPodsAreNeverArchived(t *testing.T) {
	foreign := succeededPod("someone-elses-pod", "pod-foreign")
	foreign.Labels = map[string]string{"app": "not-krow"}

	client := fake.NewClientset(foreign, succeededPod("krow-nightly-report-x-1", "pod-ours"))
	rec := newRecorder()
	startWatcher(t, client, rec)

	rows := rec.waitForRows(t, 1)
	// Give the informer a moment to deliver anything else it was going to.
	time.Sleep(300 * time.Millisecond)
	for _, r := range rec.all() {
		if r.PodUID == "pod-foreign" {
			t.Error("archived a pod krow did not create")
		}
	}
	if rows[0].PodUID != "pod-ours" {
		t.Errorf("archived %q, expected our own pod", rows[0].PodUID)
	}
}

// TestAFailedWriteDoesNotStopTheWatcher: the archive can be unavailable — a full disk, a
// migration — and the watcher must keep observing rather than die, because the resync is what
// retries the write.
func TestAFailedWriteDoesNotStopTheWatcher(t *testing.T) {
	client := fake.NewClientset()
	rec := newRecorder()
	rec.fail = context.DeadlineExceeded
	startWatcher(t, client, rec)

	ctx := context.Background()
	if _, err := client.CoreV1().Pods(watchNS).Create(ctx,
		succeededPod("krow-a-1", "pod-fails"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("create: %v", err)
	}
	// Nothing recorded, by construction. What matters is that the watcher is still alive to
	// handle the next pod once the archive recovers.
	time.Sleep(300 * time.Millisecond)
	rec.mu.Lock()
	rec.fail = nil
	rec.mu.Unlock()

	if _, err := client.CoreV1().Pods(watchNS).Create(ctx,
		succeededPod("krow-b-2", "pod-works"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("create: %v", err)
	}
	rows := rec.waitForRows(t, 1)
	if rows[0].PodUID != "pod-works" {
		t.Errorf("archived %q after recovery", rows[0].PodUID)
	}
}

// TestRunRefusesAnIncompleteConfiguration: the composition root wires this, and a nil dependency
// should fail loudly at startup rather than silently archive nothing forever.
func TestRunRefusesAnIncompleteConfiguration(t *testing.T) {
	ctx := context.Background()
	for name, w := range map[string]*Watcher{
		"no client":    {Archive: newRecorder(), Namespace: watchNS, Logger: slog.New(slog.DiscardHandler)},
		"no archive":   {Client: fake.NewClientset(), Namespace: watchNS, Logger: slog.New(slog.DiscardHandler)},
		"no namespace": {Client: fake.NewClientset(), Archive: newRecorder(), Logger: slog.New(slog.DiscardHandler)},
	} {
		if err := w.Run(ctx); err == nil {
			t.Errorf("%s: Run returned no error", name)
		}
	}
}

// The informer's cache is one day of job volume held in memory, so what it keeps per pod matters.
//
// Measured on a real krow job pod: 18.5 KB of JSON, of which 8 KB is managedFields — 43% of the
// object, for a field nothing in this package reads. At the ten thousand jobs a day this product is
// designed to compile, dropping it is a few hundred megabytes of resident memory.
//
// The other half of the assertion is the one that matters more: the transform must not take
// anything Execution reads. A pod stripped of its containers or its annotations would archive rows
// with no image and no parameters, and nothing would fail — the rows would just be wrong.
func TestTheInformerDropsBookkeepingAndKeepsEverythingRead(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "run-x", Namespace: "krow-jobs", UID: "u-1",
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl", Operation: "Apply"}},
			Annotations: map[string]string{
				corev1.LastAppliedConfigAnnotation: strings.Repeat("{}", 4096),
				"krow.dev/parameters":              `{"report_date":"2026-08-01"}`,
			},
			Labels: map[string]string{"app.kubernetes.io/managed-by": "krow"},
		},
		Spec: corev1.PodSpec{
			NodeName:   "node-1",
			Containers: []corev1.Container{{Name: "main", Image: "python@sha256:abc"}},
		},
	}

	out, err := stripPodBookkeeping(pod)
	if err != nil {
		t.Fatalf("transform: %v", err)
	}
	got, ok := out.(*corev1.Pod)
	if !ok {
		t.Fatalf("the transform returned %T, not a pod", out)
	}
	if got.ManagedFields != nil {
		t.Error("managedFields survived the transform")
	}
	if _, still := got.Annotations[corev1.LastAppliedConfigAnnotation]; still {
		t.Error("kubectl's last-applied-configuration survived the transform")
	}

	// Everything the archiver reads.
	if got.Annotations["krow.dev/parameters"] == "" {
		t.Error("a krow annotation was dropped: the archive would record a run with no parameters")
	}
	if got.Labels["app.kubernetes.io/managed-by"] != "krow" {
		t.Error("the managed-by label was dropped")
	}
	if got.Spec.NodeName != "node-1" || len(got.Spec.Containers) != 1 {
		t.Errorf("the spec was trimmed: %+v", got.Spec)
	}
	if got.UID != "u-1" {
		t.Error("the UID was dropped, and it is the archive's idempotency key")
	}
}

// A transform is handed tombstones too, and returning an error for one stops the informer — which
// would take archiving down for the life of the process, with no supervisor to restart it.
func TestTheTransformPassesThroughWhatItDoesNotRecognise(t *testing.T) {
	tomb := cache.DeletedFinalStateUnknown{Key: "krow-jobs/run-x"}
	out, err := stripPodBookkeeping(tomb)
	if err != nil {
		t.Fatalf("a tombstone made the transform fail, which stops the informer: %v", err)
	}
	if _, same := out.(cache.DeletedFinalStateUnknown); !same {
		t.Errorf("the tombstone was rewritten into %T", out)
	}
}

// TestARefusedObservedNamespaceDoesNotBlockTheRestOfTheWatcher is the readiness half of the ARC
// work, and it is here rather than beside the mapping tests because what it is about is the
// informer plumbing.
//
// The failure it pins is one a first install produces by default. An observed namespace belongs to
// another controller, so the Role that reads it is granted in a namespace krow's chart does not
// own; forget it and the apiserver refuses every LIST. An informer refused a LIST does not fail —
// it retries, for ever, in silence. Waiting for that cache to sync therefore leaves the whole
// watcher in Starting permanently, which /readyz reports as not ready, which at `replicas: 1`
// removes the only pod from the Service — taking away the Runners screen that would have named the
// namespace and the verb to grant. A missing RoleBinding next door becomes an outage here.
//
// So: krow's own namespaces gate readiness and an observed one does not, while the refusal stays
// visible through Health rather than being swallowed. Before that split this test hangs at
// waitForRows, because the pod in krow's own namespace is never delivered either.
func TestARefusedObservedNamespaceDoesNotBlockTheRestOfTheWatcher(t *testing.T) {
	const arcNS = "krow-arc"

	client := fake.NewClientset()
	// Every LIST against the observed namespace is refused, exactly as an apiserver refuses one
	// for a ServiceAccount with no `list pods` there. Scoped to that namespace so the krow
	// namespace's own informer is untouched, which is the whole point of the assertion.
	client.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == arcNS {
			return true, nil, apierrors.NewForbidden(
				schema.GroupResource{Resource: "pods"}, "", errors.New("RBAC: no list on pods"))
		}
		return false, nil, nil
	})

	rec := newRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	w := New(client, rec, watchNS, slog.New(slog.DiscardHandler))
	w.ObservedNamespaces = []string{arcNS}
	w.Resync = time.Second

	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := w.Run(ctx); err != nil && ctx.Err() == nil {
			t.Errorf("watcher stopped with an error: %v", err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	// The product's own archiving still works. This is the assertion that hangs without the split.
	pod := succeededPod("krow-nightly-report-abc12345-x7k9p", "pod-1")
	if _, err := client.CoreV1().Pods(watchNS).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create pod: %v", err)
	}
	if rows := rec.waitForRows(t, 1); rows[0].PodUID != "pod-1" {
		t.Fatalf("podUID = %q", rows[0].PodUID)
	}

	// Polled rather than asserted outright: WaitForCacheSync checks its predicates on a timer, so
	// a pod delivered by the watch can legitimately reach the archive a moment before the flag is
	// set. What is being tested is that it becomes true *at all* — with the observed namespace
	// gating readiness it never does, and this deadline expires rather than flaking.
	deadline := time.Now().Add(5 * time.Second)
	for !w.HasSynced() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !w.HasSynced() {
		t.Error("HasSynced stayed false, so a namespace krow only observes is still gating " +
			"readiness — which is what removes the Service over somebody else's missing RoleBinding")
	}

	// Visible, though. Reported and not swallowed: the alternative to a readiness failure is not
	// silence, it is a screen that would otherwise read as "no runner has ever run".
	h := w.Health()
	if len(h.Unsynced) != 0 {
		t.Errorf("Unsynced = %v, but krow's own namespaces listed fine", h.Unsynced)
	}
	found := false
	for _, ns := range h.UnsyncedObserved {
		if ns == arcNS {
			found = true
		}
	}
	if !found {
		t.Errorf("UnsyncedObserved = %v, so a namespace krow cannot read is invisible to /readyz",
			h.UnsyncedObserved)
	}
}
