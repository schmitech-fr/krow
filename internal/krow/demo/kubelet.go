package demo

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"krow/internal/krow/emit"
)

// Kubelet is the piece the in-process fake cluster does not have.
//
// The fake clientset is a faithful object tracker and nothing else: creating a Job stores a Job,
// and no controller ever turns it into a pod. So in demo mode a launch used to lead nowhere, and
// the previous answer was SimulatingApplier — which wrote the archive row itself, bypassing the
// watcher entirely.
//
// This replaces that, and the difference is the point. What is faked here is the *cluster's*
// behaviour — a Job becomes a pod, the pod runs, the pod terminates — and nothing about the
// product's. The real watcher then observes those pods and writes the archive rows through the
// real mapping. So demo mode exercises the component that matters instead of standing in for it,
// and a bug in the watcher shows up on a laptop rather than only against a real cluster.
//
// It is emphatically not a Job controller. It does not honour backoffLimit, activeDeadline,
// concurrencyPolicy, suspend, or a CronJob's schedule — every one of those is a Kubernetes
// behaviour the product deliberately does not implement, and implementing them here to make a
// demo prettier is how a fake starts teaching people the wrong thing about what runs their jobs.
// It does exactly one thing: a Job appears, so a pod appears, and shortly afterwards it is
// finished.
//
// **It carries the demo's other cluster-side fake with it**, and the reason is that they are the
// same kind of fake rather than that this was somewhere convenient to put it. ARCNamespace holds
// the ephemeral runner pods a fake Actions Runner Controller left behind — a second controller the
// fake apiserver does not run, supplying a second cluster behaviour so the *real* archiving
// watcher has something to observe. See arc.go, which holds all of it; nothing about ARC is
// implemented in this file beyond starting it, and neither fake writes an archive row.
type Kubelet struct {
	Client    kubernetes.Interface
	Namespace string
	// ARCNamespace is where the fake Actions Runner Controller leaves its runner pods. Empty
	// produces none — and the watcher must be told to observe it, or they are created and never
	// archived. See demo.ARCNamespace.
	ARCNamespace string
	// Delay is how long a simulated pod "runs" before it terminates. Short, because a demo
	// where you have to wait to see the point is a demo nobody finishes.
	Delay  time.Duration
	Logger *slog.Logger

	mu      sync.Mutex
	rng     *rand.Rand
	handled map[string]bool
}

// DefaultDelay is the simulated run duration.
//
// Fifteen seconds: long enough that a run in progress can be seen as one — on the Jobs list, on the
// template, on the overview, which read status.active (port.ActiveRuns) — and short enough that the
// history has the row before anyone wonders where it went. It was 2 s, which made "Running" a state
// the demo could produce and nobody could ever see.
const DefaultDelay = 15 * time.Second

// NewKubelet returns a Kubelet for the fake cluster.
func NewKubelet(client kubernetes.Interface, namespace string, logger *slog.Logger) *Kubelet {
	return &Kubelet{
		Client: client, Namespace: namespace, ARCNamespace: ARCNamespace,
		Delay: DefaultDelay, Logger: logger,
		// Fixed seed, like the rest of the seeder: the same sequence of launches produces the
		// same durations, so a demo can be screenshotted and written tests against.
		rng:     rand.New(rand.NewPCG(0x6b756265, 0x6c657421)), // "kube", "let!"
		handled: map[string]bool{},
	}
}

// Run watches for Jobs and gives each one a pod. It blocks until ctx is cancelled.
func (k *Kubelet) Run(ctx context.Context) error {
	if k.Client == nil {
		return fmt.Errorf("demo kubelet: no client")
	}
	if k.ARCNamespace != "" {
		// On its own goroutine, because it deliberately spends a few seconds creating pods slowly
		// — see arcCreateInterval — and the Job informer below must not wait for it. It seeds once
		// and returns; there is nothing to supervise and nothing that outlives ctx.
		go func() {
			seedRunners(ctx, k.Client, k.ARCNamespace, k.Logger)
			runLiveRunners(ctx, k.Client, k.ARCNamespace, k.Logger)
		}()
	}

	factory := informers.NewSharedInformerFactoryWithOptions(k.Client, time.Minute,
		informers.WithNamespace(k.Namespace),
		informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
			opts.LabelSelector = emit.LabelManagedBy + "=" + emit.ManagedByValue
		}),
	)
	jobs := factory.Batch().V1().Jobs().Informer()

	if _, err := jobs.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { k.onJob(ctx, obj) },
		// No UpdateFunc: a Job we have already given a pod must not get a second one, and
		// updates arrive on every resync.
	}); err != nil {
		return fmt.Errorf("demo kubelet: add job handler: %w", err)
	}

	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), jobs.HasSynced) {
		return ctx.Err()
	}
	k.Logger.Info("demo: the fake kubelet is running. Jobs will get pods that succeed; "+
		"nothing schedules, and no code is executed.",
		"namespace", k.Namespace, "delay", k.Delay.String())

	<-ctx.Done()
	return nil
}

// onJob creates the pod a real kubelet would have been given, then finishes it.
func (k *Kubelet) onJob(ctx context.Context, obj any) {
	job, ok := obj.(*batchv1.Job)
	if !ok {
		return
	}
	// Once per Job. The informer's initial list re-delivers every Job on restart, and a second
	// pod would be a second row in someone's history for a run that happened once.
	//
	// Keyed on namespace/name rather than on the UID, because the fake clientset assigns no UID
	// to a Job either — krow does not set one, since in a real cluster the apiserver does. Every
	// Job therefore had the same empty key, so the first launch after a restart got a pod and
	// every launch after it was silently skipped as already handled. Namespace/name is unique in
	// a real cluster too, and is always set.
	key := job.Namespace + "/" + job.Name
	k.mu.Lock()
	if k.handled[key] {
		k.mu.Unlock()
		return
	}
	k.handled[key] = true
	suffix := podSuffix(k.rng)
	duration := time.Duration(4+k.rng.IntN(40)) * time.Second
	node := nodeName(k.rng)
	k.mu.Unlock()

	pod := k.podFor(job, suffix, node)
	created, err := k.Client.CoreV1().Pods(k.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		k.Logger.Error("demo: could not create the simulated pod", "job", job.Name, "err", err)
		return
	}
	k.Logger.Info("demo: created a simulated pod for a Job nothing will run",
		"job", job.Name, "pod", created.Name)
	// What the Job controller would write: one active pod. The fake cluster has no controllers, and
	// without this a run in progress could not be shown — the screens read status.active (ActiveRuns).
	k.jobStatus(ctx, job.Name, 1)

	// Finishing happens on its own goroutine so the informer's handler is not blocked. The
	// context is the process's, so a shutdown mid-delay simply leaves the pod Running — which
	// is a state the product has to render anyway, and an honest one: nothing finished it.
	go k.finish(ctx, job.Name, created.Name, duration)
}

// finish moves the pod to Succeeded after the delay.
//
// The timings written onto it are backdated so the row reads as a run that took `duration`,
// rather than one that took the two seconds the demo waited. That is a fiction about a run that
// did not happen either way; what matters is that the archive's arithmetic — durations,
// percentiles, "ran 4 minutes ago" — has plausible inputs to work on.
func (k *Kubelet) finish(ctx context.Context, jobName, name string, duration time.Duration) {
	if !k.progress(ctx, name) {
		return
	}

	pod, err := k.Client.CoreV1().Pods(k.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return
	}
	finished := time.Now().UTC().Truncate(time.Second)
	started := finished.Add(-duration)

	pod.Status.Phase = corev1.PodSucceeded
	pod.Status.StartTime = &metav1.Time{Time: started}

	// Init containers report too, and they must, or the demo would only ever exercise
	// single-section capture: a git job's clone and dependency-install output are separate
	// sections, and their ordering is what the execution page reads top to bottom. A real kubelet
	// reports them; leaving them out here would hide the watcher's sectioning entirely.
	//
	// They finish before the main container starts, which is what "init" means and what makes the
	// ordering in the archive match the ordering on the page.
	initFinished := started.Add(-time.Second)
	for _, c := range pod.Spec.InitContainers {
		pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses,
			corev1.ContainerStatus{
				Name:    c.Name,
				Image:   c.Image,
				ImageID: c.Image,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode:   0,
					Reason:     "Completed",
					StartedAt:  metav1.Time{Time: initFinished.Add(-2 * time.Second)},
					FinishedAt: metav1.Time{Time: initFinished},
				}},
			})
	}

	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  emit.ContainerMain,
		Image: mainImage(pod),
		// The digest a kubelet reports having actually pulled. Echoed from the request here,
		// because a fake that invented a different one would be inventing the very drift the
		// archive records this field to detect.
		ImageID: mainImage(pod),
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode:   0,
			Reason:     "Completed",
			StartedAt:  metav1.Time{Time: started},
			FinishedAt: metav1.Time{Time: finished},
		}},
	}}

	if _, err := k.Client.CoreV1().Pods(k.Namespace).UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		k.Logger.Error("demo: could not finish the simulated pod", "pod", name, "err", err)
		return
	}
	k.jobStatus(ctx, jobName, 0)
	k.Logger.Info("demo: a simulated pod terminated; the watcher will archive it",
		"pod", name, "phase", "Succeeded")
}

// progress walks the pod through its containers during the delay, the way a kubelet reports them:
// each init container running and then terminated, in order, and the main container running last. The
// live page's pipeline tiles read exactly these statuses, so a demo run shows a step in progress and
// the arrow moving along — and the watcher, which only archives terminal pods, sees none of it.
//
// It reports whether the delay ran out rather than the process stopping, which leaves the pod in
// whatever step it had reached: the honest state of a run nothing finished.
func (k *Kubelet) progress(ctx context.Context, name string) bool {
	pods := k.Client.CoreV1().Pods(k.Namespace)
	pod, err := pods.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false
	}
	inits := pod.Spec.InitContainers
	slice := k.Delay / time.Duration(len(inits)+1)
	running := func(at time.Time) corev1.ContainerState {
		return corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Time{Time: at}}}
	}
	waiting := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}

	// One status write per step boundary: step i running, everything before it done.
	write := func(current int) bool {
		p, err := pods.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		now := time.Now().UTC().Truncate(time.Second)
		p.Status.StartTime = &metav1.Time{Time: now}
		p.Status.InitContainerStatuses = nil
		for i, c := range inits {
			st := corev1.ContainerStatus{Name: c.Name, Image: c.Image}
			switch {
			case i < current:
				st.State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode: 0, Reason: "Completed",
					StartedAt:  metav1.Time{Time: now.Add(-slice * time.Duration(current-i))},
					FinishedAt: metav1.Time{Time: now.Add(-slice * time.Duration(current-i-1))},
				}}
			case i == current:
				st.State = running(now)
			default:
				st.State = waiting
			}
			p.Status.InitContainerStatuses = append(p.Status.InitContainerStatuses, st)
		}
		main := corev1.ContainerStatus{Name: emit.ContainerMain, Image: mainImage(p), State: waiting}
		if current >= len(inits) {
			main.State = running(now)
		}
		p.Status.ContainerStatuses = []corev1.ContainerStatus{main}
		_, err = pods.UpdateStatus(ctx, p, metav1.UpdateOptions{})
		return err == nil
	}

	for step := 0; step <= len(inits); step++ {
		if !write(step) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(slice):
		}
	}
	return true
}

// podFor builds the pod the Job would have produced.
//
// The labels and annotations are copied from the Job's pod template rather than reconstructed,
// which is what makes this a fake kubelet rather than a second emitter: everything the watcher
// reads — the definition id, the generation, the spec hash, the trigger, the parameters — comes
// from what krow actually emitted. A mistake in the emitter therefore shows up here as a wrong
// archive row, instead of being papered over by a fixture that agrees with the watcher.
func (k *Kubelet) podFor(job *batchv1.Job, suffix, node string) *corev1.Pod {
	tmpl := job.Spec.Template
	labels := map[string]string{}
	maps.Copy(labels, tmpl.Labels)
	// The label the Job controller adds, which is how a real pod is tied back to its Job.
	labels["batch.kubernetes.io/job-name"] = job.Name
	labels["job-name"] = job.Name

	annotations := map[string]string{}
	maps.Copy(annotations, tmpl.Annotations)

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      job.Name + "-" + suffix,
			Namespace: k.Namespace,
			// The apiserver assigns this; the fake clientset does not, and without it every
			// simulated pod would carry an empty UID. That is the archive's upsert key, so all of
			// them would collapse onto one row and each run would overwrite the last — which is
			// exactly what happened before this line existed.
			UID:         types.UID(uuid.NewUUID()),
			Labels:      labels,
			Annotations: annotations,
			// The ownership a real Job establishes. The watcher reads it to record which Job an
			// occurrence belonged to.
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1",
				Kind:       "Job",
				Name:       job.Name,
				UID:        job.UID,
				Controller: new(true),
			}},
			CreationTimestamp: metav1.Time{Time: time.Now().UTC()},
		},
		Spec:   withNode(tmpl.Spec, node),
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func mainImage(pod *corev1.Pod) string {
	for _, c := range pod.Spec.Containers {
		if c.Name == emit.ContainerMain {
			return c.Image
		}
	}
	return ""
}

// podSuffix is the five characters the Job controller appends.
func podSuffix(rng *rand.Rand) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 5)
	for i := range b {
		b[i] = alphabet[rng.IntN(len(alphabet))]
	}
	return string(b)
}

// nodeNames are the fake nodes pods are placed on, so the execution page has something in that
// column. Placement is not simulated — the scheduler is another thing this does not pretend to
// be — so this is a label and nothing more.
var nodeNames = []string{"node-1", "node-2", "node-3"}

func nodeName(rng *rand.Rand) string {
	return nodeNames[rng.IntN(len(nodeNames))]
}

// withNode copies the pod spec with a node assigned, rather than mutating the Job's template:
// the template belongs to the object in the informer's cache, and writing to it would corrupt
// what every other reader sees.
func withNode(spec corev1.PodSpec, node string) corev1.PodSpec {
	out := *spec.DeepCopy()
	out.NodeName = node
	return out
}

// jobStatus writes the Job's active count, standing in for the Job controller the fake cluster lacks:
// 1 while the simulated pod runs, 0 once it has terminated. Best effort — a demo whose status write
// failed shows a run as finished a little early, which is all it costs.
func (k *Kubelet) jobStatus(ctx context.Context, jobName string, active int32) {
	job, err := k.Client.BatchV1().Jobs(k.Namespace).Get(ctx, jobName, metav1.GetOptions{})
	if err != nil {
		return
	}
	job.Status.Active = active
	if active > 0 && job.Status.StartTime == nil {
		job.Status.StartTime = &metav1.Time{Time: time.Now()}
	}
	if active == 0 {
		job.Status.Succeeded = 1
		// What the Job controller sets once every pod is done, and what the run page's delete reads.
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	}
	if _, err := k.Client.BatchV1().Jobs(k.Namespace).UpdateStatus(ctx, job, metav1.UpdateOptions{}); err != nil {
		k.Logger.Debug("demo: could not write the simulated Job status", "job", jobName, "err", err)
	}
}
