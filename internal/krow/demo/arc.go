package demo

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"krow/internal/krow/watch"
	"krow/internal/ulid"
)

// The demo's fake Actions Runner Controller.
//
// It exists for the same reason demo.Kubelet does, and it is the same kind of fake: what is
// imitated here is a *controller in the cluster*, never anything in krow. GitHub's ARC creates an
// ephemeral runner pod for one queued workflow job, the job runs, and the EphemeralRunner
// controller deletes the pod — so that pod is the only place the run ever existed, and it exists
// for about as long as the job took. krow's archiving watcher observes the namespace and writes a
// row under archive.SourceKindObserved on the way past; the Runners screen reads those rows and is
// the only place that history is ever readable.
//
// Without this the Runners screen is permanently empty in demo mode — the fake apiserver runs no
// controllers, and demo.Kubelet only gives pods to Jobs *krow itself* created, which an ARC runner
// pod is deliberately not. An empty screen reads as "this feature does nothing", which is the
// worst thing a demo can say about a feature whose whole point is being the last copy of
// something.
//
// **Everything below the pod is the real product.** These pods go into the fake cluster and
// nothing else happens to them here: the real informer lists them, watch.ExecutionFor decides
// which of its two mappings each one fits, the real archiver captures the output and records the
// log state, and the real screen groups them. So a bug in the observed mapping shows up on a
// laptop rather than only against a cluster with ARC installed — which is the whole argument for
// demo mode having a fake cluster at all.
//
// Two things it is not. It is not a scale-set controller: nothing scales, nothing asks GitHub what
// is queued and no listener pod exists, because none of that is a behaviour krow reads. And it is
// not a second archiver — it writes no rows, exactly as demo.Kubelet writes none.

// ARCNamespace is where the fake controller puts its runner pods.
//
// Exported because the composition root has to point the watcher at it. Selection is by
// *namespace* and never by ARC's labels — see watch.LabelARCScaleSetName for why — so a namespace
// nobody named in watcher.ObservedNamespaces is a namespace nothing is archived from, silently and
// with every component still reporting healthy. In demo mode that is one line in cmd/krow: this
// value has to reach cfg.arcNamespace.
const ARCNamespace = "arc-runners"

// arcHistoryDays is how far back the generated runner history goes.
//
// A constant rather than --demo-days, because NewKubelet's signature belongs to the composition
// root and this is not worth widening it for: it matches that flag's default, and the number only
// decides how far the 30-day window reaches back.
const arcHistoryDays = 7

// arcRunnerContainer is the container ARC's runner pod runs, and the detail that catches people
// out: it is called "runner" and not "main".
//
// krow's own emitter names its container emit.ContainerMain, and the observed mapping deliberately
// does not look for that name — it takes the pod's *first* container, which is what `kubectl logs`
// reads with no -c. Calling it anything else here would make the demo agree with a mapping that
// does not exist.
const arcRunnerContainer = "runner"

// The runner image. Pinned by digest because ARC's own chart pins one and because the archive
// records both what a manifest asked for and what the kubelet reports having pulled. The digest is
// illustrative and is not the digest of anything that exists.
const (
	arcRunnerImage  = "ghcr.io/actions/actions-runner"
	arcRunnerDigest = "sha256:d0a24ff5cf1c4a0d55e1e39c9f3d2a2f4c9a3b8e0f7c6d5b4a39281706f5e4d3c"
)

// annotationReaped marks a pod the fake controller has "already deleted".
//
// This is how the demo reaches archive.LogStateMissing, which is the one outcome on the Runners
// screen an operator most needs to have seen before it happens to them: ARC deletes the runner pod
// the instant its job ends, krow loses the race to read the output, and the run is recorded with
// its output gone for good. The screen has a sentence written for exactly that, and a demo that
// never produces it hides the caveat.
//
// **Why an annotation and not an actual delete.** Deleting the pod is what really happens, it is
// what this tried first, and it is non-deterministic in *both* directions: delete before the
// watcher's initial LIST and the pod is never archived at all — no row, not even one with no logs
// — while delete after it and the capture has already won, so the demo shows stored output. There
// is no second chance either way, because the informer has no delete handler (see watch.go: "Add
// and Update, not Delete"). So the pod stays — demo.Kubelet never deletes its pods either — and
// LogSource, whose entire job is to fake the cluster's log endpoint, answers for this pod with the
// NotFound a real apiserver returns for a pod that is gone. Everything downstream of that is the
// product: watch.IsGone draws the missing/failed distinction, the archiver records it, and the
// screen explains it.
const annotationReaped = "demo.krow.dev/reaped-by-arc"

// runnerSet is one fake scale set.
//
// Several, and several rather than one because the screen's summary *groups* by scale set:
// with a single set that panel is a table with one row, which demonstrates nothing about the thing
// it exists for. They differ in volume and in reliability so the "worst first" ordering has
// something to order and the success meters do not all read the same.
type runnerSet struct {
	// name is the actions.github.com/scale-set-name label, which is also what an operator typed as
	// the Helm release name of the gha-runner-scale-set chart.
	name string
	// repository is printed in the generated output and is *not* a label krow reads: ARC puts no
	// repository on the pod, which is precisely why the screen groups by scale set and not by
	// repository.
	repository string
	// orgRepositories makes the set organisation-scoped, as a real `githubConfigUrl` of
	// https://github.com/<owner> does: `repository` is then the owner, ForgeLinks has no page to link
	// to, and each run serves one of these — named only by the runner's own output.
	orgRepositories []string
	// dind gives the pods the two containers ARC's containerMode "dind" adds before the runner.
	dind bool
	// hash stands in for the pod-template-hash the EphemeralRunnerSet carries, so the generated
	// pod names have the shape a real one has.
	hash string

	// everyHours is the spacing of the generated history, so the three sets have visibly different
	// volumes in every window.
	everyHours int
	// failureRate is the share of runs that end non-zero, on top of the positional cases below.
	failureRate float64
}

func runnerSets() []runnerSet {
	return []runnerSet{
		// The busy one: a repository's ordinary CI, mostly green. Four-hourly rather than
		// six-hourly so that its first six runs — which is what the screen's default 24-hour
		// window shows — reach past the positional cases below. A default view containing
		// nothing but successes would leave the failure colour, the Unknown colour and the
		// missing-output sentence reachable only by changing the window first.
		{name: "krow-runners", repository: "acme/platform", hash: "6bd4f",
			everyHours: 4, failureRate: 0.10},
		// Fewer runs and flakier — cross-compiling on borrowed hardware.
		{name: "krow-runners-arm64", repository: "acme/edge-agent", hash: "84c17",
			everyHours: 12, failureRate: 0.22},
		// Daily, and the one whose pods are big enough for a node to lose them.
		{name: "krow-image-build", repository: "acme/base-images", hash: "b19d2",
			everyHours: 24, failureRate: 0.15},
		// Organisation-scoped, the shape of a CI shared by every repository of an owner: one scale set,
		// many repositories, and the row is named after whichever one the run served.
		{name: "acme-ci", repository: "acme", hash: "c41e0",
			orgRepositories: []string{"acme/api", "acme/web", "acme/infra"},
			dind:            true,
			everyHours:      3, failureRate: 0.12},
	}
}

// ForgeLinks is the scale-set-to-repository mapping the flag would carry on a real install.
//
// Exported for the composition root, which is where demo mode's wiring decisions belong. Without it
// every row on the Runners screen would say "no repository linked" — technically true of generated data
// and a bad tour, because the link is the screen's whole answer to "what was this runner running".
//
// The repositories are the fictional ones the generated history already names, so the screen agrees
// with itself. They lead nowhere real, which is the same contract as every other figure in demo
// mode: the page says the data is generated.
func ForgeLinks() map[string]string {
	out := map[string]string{}
	for _, set := range runnerSets() {
		out[set.name] = "https://github.com/" + set.repository
	}
	return out
}

// runnerOutcome is one generated run's shape.
//
// The states are the ones the Runners screen renders differently, which is the same reason
// seed.outcome exists: a runner that failed, a runner nobody can say anything about, a runner
// whose output was reaped and a runner whose image would not pull are four different facts, and a
// demo producing only the first two teaches that the other two do not happen.
type runnerOutcome struct {
	phase    corev1.PodPhase
	exitCode int32
	reason   string
	message  string
	// reaped means ARC deleted the pod before krow could read it: archive.LogStateMissing.
	reaped bool
	// neverStarted means the kubelet could not start the container at all, so the pod sits in
	// Pending with a waiting reason. watch.blockage turns that into a row rather than leaving the
	// run unrecorded; there is nothing to capture, so the log state is None.
	neverStarted bool
}

// planRunnerOutcome decides what one generated run looks like.
//
// Positional rather than sampled, for the reason planOutcome gives: a 1-in-50 outcome drawn at
// random is an outcome absent from most seeds, and these cases are the point of seeding at all.
// age is 1 for the most recent run.
func planRunnerOutcome(set runnerSet, rng *rand.Rand, age, total int) runnerOutcome {
	o := runnerOutcome{phase: corev1.PodSucceeded}
	switch {
	// The ARC race. At age 2 in every set, so it lands inside the 24-hour window of at least the
	// busiest one — a case only visible after switching to 30 days is a case nobody sees.
	case age == 2:
		o.reaped = true

	// A red row near the top of every busy set, placed rather than sampled for the reason the
	// rest are: a failure rate of one in ten leaves the default window all green about half the
	// time, and a demo that is green on arrival half the time is a demo of a different product on
	// those days.
	case age == 4 && total >= 8:
		o.phase = corev1.PodFailed
		o.exitCode = 1
		o.reason = "Error"
		o.message = "the workflow job failed"

	// The node went away mid-job. Neither succeeded nor failed: the kubelet stopped reporting and
	// nobody will ever know more. The screen gives Unknown its own colour and never folds it into
	// the failures, and that distinction is worth being able to look at.
	case age == 5 && total >= 6:
		//lint:ignore SA1019 a phase krow still archives, so the demo shows it
		o.phase = corev1.PodUnknown
		o.reason = "NodeLost"
		o.message = "Node stopped reporting; the runner's outcome was never reported"

	// The runner image would not pull. Nothing ran and nothing will, and the run is recorded
	// anyway — the behaviour watch.blockage exists for, and one that is invisible in a demo where
	// every pod starts.
	case age == 9 && total >= 10:
		o.neverStarted = true
		o.reason = "ImagePullBackOff"
		o.message = `Back-off pulling image "` + arcRunnerImage + "@" + arcRunnerDigest + `"`

	case rng.Float64() < set.failureRate:
		o.phase = corev1.PodFailed
		o.exitCode = 1
		o.reason = "Error"
		o.message = "the workflow job failed"
	}
	return o
}

// arcCreateInterval spaces the generated pods. See its use in seedRunners.
const arcCreateInterval = 40 * time.Millisecond

// arcSettleDelay is how long seeding waits before creating anything.
//
// Long enough for the archiving watcher to have started and listed the namespace. Pods created
// before that are not lost — the initial LIST returns them — but they then all arrive as one
// burst, which is exactly the shape the capture bound drops. Waiting is the cheapest way to turn a
// burst into a stream.
const arcSettleDelay = 2 * time.Second

// seedRunners fills the ARC namespace with the runner pods a week of CI would have left behind.
//
// Errors are logged and the pass continues: a demo that refuses to start because one fake pod
// could not be created has traded a populated screen for no product at all.
func seedRunners(ctx context.Context, client kubernetes.Interface, namespace string, logger *slog.Logger) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(arcSettleDelay):
	}

	// The namespace ARC's own chart would have created. Best effort: the fake tracker does not
	// require it to exist before a pod is put in it, but a demo that shows a namespace-scoped
	// feature over a namespace that is not there is one detail wrong for no reason.
	if _, err := client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   namespace,
			Labels: map[string]string{"app.kubernetes.io/part-of": "gha-runner-scale-set"},
		},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		logger.Warn("demo: could not create the fake ARC namespace; the runner pods are created anyway",
			"namespace", namespace, "err", err)
	}

	created, refused := 0, 0
	// **Anchored to the hour, and that is what stops the history multiplying.** This runs on every
	// start while the archive persists across them, so a run's identity has to be a function of
	// *when it happened* rather than of when the process booted: the pod UID is derived from the
	// instant, the archive upserts on pod UID, and two starts within the same hour therefore
	// rewrite the same rows instead of inventing a second history. A start an hour later adds an
	// hour's worth of new runs, which is what a cluster would have done in the meantime.
	for _, pod := range runnerHistory(namespace, time.Now().UTC().Truncate(time.Hour)) {
		_, err := client.CoreV1().Pods(namespace).Create(ctx, pod, metav1.CreateOptions{})
		switch {
		case apierrors.IsAlreadyExists(err):
			// A restart inside the same hour: the pod name derives from the same instant, so this
			// is the pod that is already there. Nothing to do — the archive row keyed on its UID
			// is already correct.
			continue
		case err != nil:
			refused++
			logger.Warn("demo: could not create a fake runner pod",
				"pod", pod.Name, "namespace", namespace, "err", err)
			continue
		}
		created++

		// Spaced out, and this is load-bearing rather than cosmetic. The watcher bounds itself to
		// a few simultaneous captures and *drops* a delivery with no free slot, on the correct
		// reasoning that the next resync re-delivers it for free — but that resync is ten minutes
		// away, which on a demo screen is indistinguishable from the rows never arriving. A few
		// tens of milliseconds between pods keeps the arrivals inside the bound without the
		// watcher having to be relaxed to suit a fake.
		select {
		case <-ctx.Done():
			return
		case <-time.After(arcCreateInterval):
		}
	}
	logger.Info("demo: a fake Actions Runner Controller left its ephemeral runner pods behind. "+
		"krow created none of them and runs none of them; the real archiving watcher will observe "+
		"them and archive them as observed runs. All of it is generated.",
		"namespace", namespace, "pods", created, "refused", refused,
		"scaleSets", len(runnerSets()))
}

// runnerHistory is the whole generated week, oldest first.
//
// A pure function of the namespace and the anchor instant, so what the demo will show can be
// asserted against the real watch.ExecutionFor without a cluster, a clientset or a wall clock —
// which is the only way to know that a change here still produces rows the Runners screen groups
// rather than pods the mapping quietly declines. See arc_test.go.
func runnerHistory(namespace string, base time.Time) []*corev1.Pod {
	// Fixed seed, like every other generator here: the same anchor produces the same history, so a
	// screen can be screenshotted and reasoned about.
	rng := rand.New(rand.NewPCG(0x61726331, 0x72756e73)) // "arc1", "runs"

	var out []*corev1.Pod
	for _, set := range runnerSets() {
		total := (arcHistoryDays * 24) / set.everyHours
		for age := total; age > 0; age-- {
			start := base.Add(-time.Duration(age*set.everyHours) * time.Hour).
				Add(time.Duration(rng.IntN(600)-300) * time.Second)
			out = append(out, runnerPod(set, namespace,
				planRunnerOutcome(set, rng, age, total), start,
				time.Duration(40+rng.IntN(440))*time.Second, nodeName(rng), suffix(rng)))
		}
	}
	return out
}

// runnerPod builds a pod as ARC produces one.
//
// **Read this before tidying a label.** Every label and reference here is what
// gha-runner-scale-set actually emits, and two of them are load-bearing for krow:
//
//   - watch.LabelARCScaleSetName and watch.LabelARCScaleSetNamespace are what the observed mapping
//     flattens into the archive's SourceKey ("namespace/name") and SourceName ("name"), which is
//     what the Runners screen groups by, filters on and aggregates over. Remove them and every row
//     is still archived — they enrich, they never select — but each pod becomes its own group and
//     the summary turns into one row per run.
//   - The namespace label is written out and is *not* left to be inferred from the pod's own
//     namespace. The mapping reads the label first for a reason: a scale set can live in a
//     different namespace from its runners, which is the case the label exists to express.
//
// The rest is ARC's bookkeeping, here so the pod looks like the object an operator would see with
// `kubectl get pod -o yaml`. krow reads none of it.
//
// What is deliberately absent is any krow label. watch.Managed keys on emit.LabelManagedBy plus a
// definition id, so a pod carrying either would be filed as one of krow's own jobs — on the
// Activity screen, attributed to a definition that does not exist, and missing from the one screen
// it belongs on.
func runnerPod(set runnerSet, namespace string, o runnerOutcome,
	start time.Time, duration time.Duration, node, sfx string,
) *corev1.Pod {
	name := fmt.Sprintf("%s-%s-runner-%s", set.name, set.hash, sfx)
	image := arcRunnerImage + "@" + arcRunnerDigest
	controller := true

	annotations := map[string]string{}
	if o.reaped {
		annotations[annotationReaped] = "true"
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			// Derived from the instant and the scale set, never random. The archive upserts on the
			// pod UID, so a restart must produce the *same* UID for the same run or the demo grows
			// a second copy of its own history every time it boots — and an empty UID is refused
			// outright by the observed mapping, for the same reason.
			UID:               types.UID(ulid.Derive(start, set.name+"/"+name)),
			CreationTimestamp: metav1.Time{Time: start},
			Annotations:       annotations,
			Labels: map[string]string{
				// The two krow reads. See the doc comment.
				watch.LabelARCScaleSetName:      set.name,
				watch.LabelARCScaleSetNamespace: namespace,
				// ARC's own, read by ARC and by nothing here.
				"app.kubernetes.io/part-of":   "gha-runner-scale-set",
				"app.kubernetes.io/component": "runner",
				"actions-ephemeral-runner":    "True",
				"pod-template-hash":           set.hash,
			},
			// The pod is named after its EphemeralRunner, so the owner's name and the pod's name
			// are the same string — which is why the archive's JobName column is not a grouping
			// for an observed row, and the scale set is.
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "actions.github.com/v1alpha1",
				Kind:       "EphemeralRunner",
				Name:       name,
				UID:        types.UID(ulid.Derive(start, "ephemeral-runner/"+name)),
				Controller: &controller,
			}},
		},
		Spec: corev1.PodSpec{
			NodeName:      node,
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:  arcRunnerContainer,
				Image: image,
			}},
		},
	}

	if set.dind {
		always := corev1.ContainerRestartPolicyAlways
		pod.Spec.InitContainers = []corev1.Container{
			{Name: "init-dind-externals", Image: image},
			// A sidecar: Kubernetes starts it before the runner and stops it after.
			{Name: "dind", Image: image, RestartPolicy: &always},
		}
	}

	if o.neverStarted {
		// Pending with a waiting reason, which is what a pod whose image will not pull looks like
		// for as long as it exists. No StartTime and no terminated state: nothing ran, so a
		// duration or an exit code here would be a fabrication, and the row the watcher writes
		// says so by carrying no end.
		pod.Spec.NodeName = ""
		pod.Status = corev1.PodStatus{
			Phase:   corev1.PodPending,
			Reason:  o.reason,
			Message: o.message,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  arcRunnerContainer,
				Image: image,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
					Reason: o.reason, Message: o.message,
				}},
			}},
		}
		return pod
	}

	started := start.Add(3 * time.Second)
	finished := started.Add(duration)
	status := corev1.ContainerStatus{
		Name:  arcRunnerContainer,
		Image: image,
		// The digest the kubelet reports having actually pulled, echoed from the request: a fake
		// that invented a different one would be inventing the very drift this field records.
		ImageID: image,
	}

	//lint:ignore SA1019 a phase krow still archives, so the demo shows it
	if o.phase == corev1.PodUnknown {
		// The node stopped reporting, so the last thing it said is still what the status holds: a
		// container that was running. That is what makes the run Unknown rather than Failed, and
		// it is also why there is still output to capture — the section reader asks for a
		// container that ran, and the archive stores what it printed before the node went away.
		status.State = corev1.ContainerState{
			Running: &corev1.ContainerStateRunning{StartedAt: metav1.Time{Time: started}},
		}
		pod.Status = corev1.PodStatus{
			//lint:ignore SA1019 a phase krow still archives, so the demo shows it
			Phase:             corev1.PodUnknown,
			Reason:            o.reason,
			Message:           o.message,
			StartTime:         &metav1.Time{Time: started},
			ContainerStatuses: []corev1.ContainerStatus{status},
		}
		addDindStatuses(pod, start, time.Time{})
		return pod
	}

	reason := "Completed"
	if o.phase == corev1.PodFailed {
		reason = o.reason
	}
	status.State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		ExitCode:   o.exitCode,
		Reason:     reason,
		Message:    o.message,
		StartedAt:  metav1.Time{Time: started},
		FinishedAt: metav1.Time{Time: finished},
	}}
	pod.Status = corev1.PodStatus{
		Phase:             o.phase,
		StartTime:         &metav1.Time{Time: started},
		ContainerStatuses: []corev1.ContainerStatus{status},
	}
	addDindStatuses(pod, start, finished)
	return pod
}

// addDindStatuses gives the dind mode's two containers their status. A zero finished is a sidecar that is
// still running.
func addDindStatuses(pod *corev1.Pod, start, finished time.Time) {
	if len(pod.Spec.InitContainers) == 0 {
		return
	}
	copied := start.Add(2 * time.Second)
	ended := func(from, to time.Time) corev1.ContainerState {
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			Reason: "Completed", StartedAt: metav1.Time{Time: from}, FinishedAt: metav1.Time{Time: to}}}
	}
	dind := corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Time{Time: copied}}}
	if !finished.IsZero() {
		dind = ended(copied, finished.Add(time.Second))
	}
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
		{Name: "init-dind-externals", State: ended(start, copied)},
		{Name: "dind", State: dind},
	}
}

// The runner in progress: how long one lasts, and the pause before the next.
const (
	liveRunnerDuration = 3 * time.Minute
	liveRunnerPause    = 30 * time.Second
)

// runLiveRunners keeps one runner pod in progress, so that a run can be watched from its first step to the
// archive. One after another until ctx is cancelled.
func runLiveRunners(ctx context.Context, client kubernetes.Interface, namespace string, logger *slog.Logger) {
	set := runnerSets()[3] // the organisation-scoped one, whose pods have every container
	wait := func(d time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d):
			return true
		}
	}
	for n := 0; ; n++ {
		start := time.Now().UTC()
		done := runnerPod(set, namespace, runnerOutcome{phase: corev1.PodSucceeded}, start, liveRunnerDuration,
			"node-1", strings.ToLower(ulid.Derive(start, fmt.Sprintf("live-%d", n))[21:]))
		pod := done.DeepCopy()
		running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: *pod.Status.StartTime}}
		pod.Status.Phase = corev1.PodRunning
		pod.Status.ContainerStatuses[0].State = running
		addDindStatuses(pod, start, time.Time{})
		if _, err := client.CoreV1().Pods(namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
			logger.Warn("demo: could not create a runner in progress", "pod", pod.Name, "err", err)
			return
		}
		if !wait(liveRunnerDuration) {
			return
		}
		if _, err := client.CoreV1().Pods(namespace).UpdateStatus(ctx, done, metav1.UpdateOptions{}); err != nil {
			logger.Warn("demo: could not finish a runner", "pod", pod.Name, "err", err)
			return
		}
		if !wait(liveRunnerPause) {
			return
		}
	}
}

// isRunnerPod reports whether a pod came from the fake controller above.
//
// Asked of the scale-set label rather than of the namespace, so the answer is a property of the
// pod: the same question the observed mapping asks, and the same answer it would get.
func isRunnerPod(pod *corev1.Pod) bool {
	return pod != nil && pod.Labels[watch.LabelARCScaleSetName] != ""
}

// runnerReaped reports whether the fake controller has "already deleted" this pod, which is what
// makes its output unreadable. See annotationReaped.
func runnerReaped(pod *corev1.Pod) bool {
	return pod != nil && pod.Annotations[annotationReaped] == "true"
}

// runnerRepository is what the run served, for the generated output only.
//
// Looked up from the set list rather than read off the pod, because ARC puts no repository on a
// runner pod. For an organisation-scoped set the pod's name picks one of its repositories, so a
// pod's output says the same thing on every read.
func runnerRepository(pod *corev1.Pod) string {
	scaleSet := pod.Labels[watch.LabelARCScaleSetName]
	for _, set := range runnerSets() {
		if set.name != scaleSet {
			continue
		}
		if n := len(set.orgRepositories); n > 0 {
			return set.orgRepositories[nameHash(pod.Name)%uint32(n)]
		}
		return set.repository
	}
	return "acme/unknown"
}

func nameHash(s string) uint32 {
	h := uint32(2166136261)
	for i := 0; i < len(s); i++ {
		h = (h ^ uint32(s[i])) * 16777619
	}
	return h
}

// workerContext is the part of the runner's diagnostic output that names the run: the worker logs
// the job message, github context included, before the first step. The real archiving watcher reads
// it (watch/forgerun.go), so the demo prints it in the same shape.
func workerContext(at, repository, podName string) []string {
	w := "[WORKER " + at + " INFO Worker]"
	h := nameHash(podName)
	out := []string{w + " Job message:", w + "  {", w + `     "github": {`, w + `       "t": 2,`, w + `       "d": [`}
	for i, kv := range [][2]string{
		{"repository", repository},
		{"run_id", fmt.Sprintf("%d", 19000000000+uint64(h%1000000000))},
		{"run_number", fmt.Sprintf("%d", 1+h%400)},
		{"workflow", "ci"},
		{"server_url", "https://github.com"},
	} {
		if i > 0 {
			out = append(out, w+"         },")
		}
		out = append(out, w+"         {", w+`           "k": "`+kv[0]+`",`, w+`           "v": "`+kv[1]+`"`)
	}
	out = append(out, w+"         }", w+"       ]", w+"     },", w+`     "steps": [`)
	for i, st := range runnerSteps {
		if st.post {
			continue
		}
		if i > 0 {
			out[len(out)-1] += ","
		}
		out = append(out, w+`       { "type": "action", "displayNameToken": "`+st.name+`" }`)
	}
	return append(out, w+"     ]", w+"  }.")
}

// runnerSteps is the workflow job every generated runner serves. share is the part of the run each step
// takes, relative to the others.
var runnerSteps = []struct {
	name  string
	share int
	post  bool
}{
	{name: "Checkout", share: 4}, {name: "Set up Go", share: 9}, {name: "Lint", share: 13},
	{name: "Unit tests", share: 34}, {name: "Build image", share: 26}, {name: "Push image", share: 8},
	{name: "Post Set up Go", share: 2, post: true}, {name: "Post Checkout", share: 1, post: true},
}

// failedRunnerStep is the step a failed run stops in.
const failedRunnerStep = 3

// stepLines is what the runner's worker logs of those steps between from and to, up to until: an
// unfinished run has said nothing of what comes after now.
func stepLines(from, to, until time.Time, failed bool) []string {
	var out []string
	say := func(at time.Time, s string) {
		if !at.After(until) {
			out = append(out, "[WORKER "+at.UTC().Format("2006-01-02 15:04:05Z")+" INFO StepsRunner] "+s)
		}
	}
	// A failed run skips steps, and the others share its time.
	total := 0
	for i, st := range runnerSteps {
		if !failed || i <= failedRunnerStep || st.post {
			total += st.share
		}
	}
	at := from
	for i, st := range runnerSteps {
		say(at, "Processing step: DisplayName='"+st.name+"'")
		switch {
		case failed && i > failedRunnerStep && !st.post:
			say(at, "No need for updating job result with current step result 'Skipped'.")
			continue
		case failed && i == failedRunnerStep:
			at = at.Add(to.Sub(from) * time.Duration(st.share) / time.Duration(total+2))
			say(at, "Update job result with current step result 'Failed'.")
		default:
			at = at.Add(to.Sub(from) * time.Duration(st.share) / time.Duration(total+2))
			say(at, "No need for updating job result with current step result 'Succeeded'.")
		}
	}
	return out
}

// runnerLines is the output the actions-runner binary writes, imitated.
//
// Shaped like the real thing rather than like krow's own job output, for the reason mainLines is
// shaped by the command it finds: the Runners screen is the only place these bytes are ever read,
// and output that looked like a krow job would teach a reader that the two are the same sort of
// row. They are not — one has a definition behind it and one has nobody.
//
// The header says so, as every generated thing in demo mode does.
func runnerLines(pod *corev1.Pod, container string, failed bool) []string {
	out := []string{
		"krow demo: this output was generated, and no runner ran. A fake Actions Runner Controller",
		"left this pod in the in-process cluster, and the real archiving watcher observed it.",
		"",
	}
	// A container ARC adds and krow does not read — the log source is asked for whichever
	// containers the pod reports, so an unexpected name must produce something rather than the
	// runner's own transcript under the wrong heading.
	if container != arcRunnerContainer {
		return append(out, "container "+container+" produced no output")
	}

	stamp := func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05Z") }
	started := pod.CreationTimestamp.Time
	if pod.Status.StartTime != nil {
		started = pod.Status.StartTime.Time
	}
	out = append(out,
		"√ Connected to GitHub",
		"",
		"Current runner version: '2.328.0'",
		stamp(started)+": Listening for Jobs",
		stamp(started.Add(4*time.Second))+": Running job: build",
	)
	out = append(out, workerContext(stamp(started.Add(5*time.Second)), runnerRepository(pod), pod.Name)...)

	setUp := started.Add(8 * time.Second)
	finished, ok := runnerFinishedAt(pod)
	if !ok && pod.Status.Phase == corev1.PodRunning {
		return append(out, stepLines(setUp, started.Add(liveRunnerDuration), time.Now(), false)...)
	}
	if !ok {
		// The node stopped reporting mid-job, so the transcript simply stops. Inventing a
		// completion line would make the output disagree with the row above it, which says Unknown
		// precisely because nobody can say how this ended.
		return append(out, stamp(started.Add(20*time.Second))+": Job build is still running")
	}
	out = append(out, stepLines(setUp, finished, finished, failed)...)
	result := "Succeeded"
	if failed {
		result = "Failed"
		out = append(out,
			"##[error]Process completed with exit code 1.",
			"##[error]The operation was canceled.")
	}
	return append(out, stamp(finished)+": Job build completed with result: "+result)
}

// runnerFinishedAt is when the runner container stopped, and whether it ever did.
func runnerFinishedAt(pod *corev1.Pod) (time.Time, bool) {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Terminated != nil {
			return cs.State.Terminated.FinishedAt.Time, true
		}
	}
	return time.Time{}, false
}
