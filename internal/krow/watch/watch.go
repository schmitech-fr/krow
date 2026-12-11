package watch

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"krow/internal/archive"
	"krow/internal/krow/emit"
)

// Sink is what the watcher hands a terminal pod to.
//
// archive.TerminationHandler, restated locally so this package's dependency is one method rather
// than the whole archive: the watcher decides *what happened* from the pod alone and knows nothing
// about rows, blobs or log states. Archiver is the implementation; a test can count calls.
type Sink = archive.TerminationHandler

// DefaultResync is how often the informer re-delivers everything it holds.
//
// Ten minutes rather than zero. A resync is the watcher's only self-healing mechanism: if a
// write failed — the disk was full, the archive was mid-migration — the row is missing, and
// nothing will retry it because the pod did not change. Resync re-delivers the pod and the
// upsert makes the retry free. The cost is re-processing every terminated pod still in the
// namespace every ten minutes, which is bounded by the TTL controller deleting them.
const DefaultResync = 10 * time.Minute

// Watcher archives terminated pods.
//
// What it deliberately is not: a controller. It has no work queue, no rate limiter, no
// exponential backoff and no state of its own. Those exist to make retries converge on a
// desired state, and there is no desired state here — a pod that has terminated is a fact, and
// the only action is to write it down. A failed write is retried by the next resync, which is
// why that is the mechanism rather than a queue.
//
// This matters beyond simplicity. A work queue would be persisted state on the path between a
// run happening and a run being recorded, and the product's own rule forbids that: if the queue
// were lost the history would be wrong, and the archive would depend on the product having
// stayed up. Reading the truth from the cluster on every resync means it never does.
type Watcher struct {
	Client    kubernetes.Interface
	Archive   Sink
	Namespace string
	// ExtraNamespaces are watched beside Namespace, with the same selector and the same
	// handler. Empty is the ordinary case.
	//
	// It exists for the runner namespace, and it is one Watcher rather than two because every
	// consumer of this type treats it as *the* archiving component: /healthz fails for a stopped
	// one, /readyz reports one that has not finished looking, the overview screen qualifies every
	// figure by its state, and Cancel captures through it. A second instance would mean four
	// places learning to aggregate two answers, and the first one forgotten would be a namespace
	// whose runs are missing from history with a green badge above them.
	ExtraNamespaces []string
	// ObservedNamespaces are watched with **no krow label selector at all**, and everything
	// terminal in them is archived under archive.SourceKindObserved.
	//
	// It exists because krow no longer runs GitHub Actions runners and ARC does. ARC schedules a
	// runner pod, the job runs, the EphemeralRunner controller deletes the pod, and no history of
	// it survives anywhere — ARC keeps none, and GitHub keeps the workflow's view rather than the
	// pod's. Pointing this at ARC's namespace gives that back for the cost of a read-only watch,
	// which is the archive doing exactly what it was designed for: port.go has documented this
	// path since the first commit and nothing implemented it.
	//
	// Two properties to keep. **The selector is empty on purpose**: ARC's pods carry no krow
	// label, so a selector would match nothing and the feature would be a silent no-op rather
	// than a visible failure. And **selection is by namespace, never by somebody else's label** —
	// the reasoning is at LabelARCScaleSetName and it is the difference between a tab that is
	// empty because nothing ran and one that is empty because a third party renamed a key.
	//
	// The cost is honest and worth stating: every pod in such a namespace is delivered and held
	// in the informer's cache, not just the runners. That is why this is a separate list an
	// operator opts into rather than a wildcard, and why it must never name a namespace krow
	// launches jobs into — Run refuses that outright.
	ObservedNamespaces []string
	// Logs opens a terminated container's output. Nil means PodLogs over Client, which is what
	// production wants; demo mode injects a generator because the fake apiserver answers every
	// GetLogs with the same three words.
	Logs LogSource
	// Report is told about each archived run, for notifications. Nil disables them.
	//
	// One method, and it is called *after* the archive write succeeds — never before and never
	// instead. A notification is a courtesy: it must not be able to stop a run being recorded,
	// which is the product's actual job. Errors are the reporter's to log; nothing here reads a
	// return value, so a notification cannot fail an archive.
	Report func(ctx context.Context, e archive.Execution)
	// Resync is the informer's period; zero means DefaultResync.
	Resync time.Duration
	Logger *slog.Logger

	// now is injectable so tests do not depend on the wall clock. It stamps ArchivedAt, which
	// is the one field that is about the observation rather than the run.
	now func() time.Time

	mu     sync.Mutex
	synced bool
	health Health
	// syncTargets is one entry per informer, so Health can name *which* namespace has not
	// finished its initial LIST.
	//
	// It used to be enough to say "synced" or "not synced", because every informer watched a
	// namespace krow owns and a failure was the same failure everywhere. With a second set of
	// namespaces that stopped being actionable: a Role missing `list pods` in one observed
	// namespace leaves that one informer retrying a forbidden LIST for ever, WaitForCacheSync
	// never returns, and the whole watcher stays Starting — correctly, since it has not seen
	// everything, but with nothing anywhere saying which namespace to grant. Naming it is the
	// difference between an RBAC fix and an afternoon.
	syncTargets []syncTarget
	// inflight is the pods being archived right now, keyed by UID. Not a queue and not state —
	// it is single-flight: the same pod delivered twice (Add racing Update) must not be captured
	// by two goroutines at once, because the capture-then-write sequence is only idempotent
	// between attempts, not during them.
	inflight map[string]bool

	// captures bounds how many pods are archived concurrently; built on first use.
	captures     chan struct{}
	capturesOnce sync.Once
}

// syncTarget is one informer's namespace and its own sync predicate.
type syncTarget struct {
	namespace string
	hasSynced cache.InformerSynced
	// observed is true for a namespace another controller owns. Such an informer is reported
	// but does not gate readiness — see Health.UnsyncedObserved.
	observed bool
}

// maxConcurrentCaptures is how many pods may have their **output** streamed at once.
//
// More than one, because capture streams logs from the apiserver and one pod with a slow kubelet
// used to stall every other pod's archiving until its timeout — the informer delivers on a single
// goroutine, and the handler ran on it (audit BUG-2). Small, because each slot is an open log
// stream against the apiserver carrying a whole job's output through this process, and raising it
// is not the answer: measured on 2026-09-03, sixteen times the slots cleared a fifty-pod burst but
// only halved the loss at two hundred, because the mean capture time rose from 1.26 s to 13 s as
// the apiserver saturated. A bound whose cost grows with itself is a bound.
//
// What it bounds is the sentence above and nothing else. Writing the execution row is one small
// local upsert and is deliberately *not* behind this — see dispatch, and the measurement that
// forced the split.
const maxConcurrentCaptures = 4

// State is how far the watcher has got.
//
// It exists for the process's own health endpoints. Before it did, a watcher that never
// synced and a watcher that had stopped were indistinguishable from one with nothing to
// archive: no rows, no error, a green pod, and a history that quietly stopped growing. The
// two need opposite responses, which is why this is a state and not a boolean.
type State int

const (
	// Starting: constructed, or still doing the initial LIST. The RBAC failure lives here —
	// a Role without `list pods` leaves the informer retrying for ever, so this state does
	// not time out on its own and being *stuck* in it is the signal.
	Starting State = iota
	// Running: synced and observing.
	Running
	// Stopped: Run returned. Nothing will be archived until the process restarts, because
	// there is deliberately no supervisor here — which is exactly why it has to be
	// reportable rather than merely logged.
	Stopped
)

func (s State) String() string {
	switch s {
	case Starting:
		return "starting"
	case Running:
		return "running"
	case Stopped:
		return "stopped"
	default:
		return "unknown"
	}
}

// Health is the watcher's own status, for /healthz, /readyz and /debug/info.
//
// The archive is half the product and the half with no user watching it: nobody notices a
// history that stopped growing until they need a run that was never recorded. See
// audit finding OBS-1.
type Health struct {
	State State
	// Since is when the watcher entered State. It is the difference between "starting" and
	// "stuck starting", and reading that off a timestamp beats inferring it from log order.
	Since time.Time
	// StopErr is why Run returned, when it returned an error.
	StopErr string

	// Archived counts successful writes since this process started; Failures counts the ones
	// that returned an error. Failures climbing while Archived does not is a full disk or an
	// unwritable archive — a state nothing else surfaces, because the informer keeps
	// delivering and every resync retries, so the logs fill with identical lines and no
	// aggregate signal exists.
	//
	// **Writes, not runs, and the screens say "archive writes" for that reason.** It always
	// over-counted — a resync re-delivers a pod and the upsert is written again — and it
	// over-counts more now that a row and its logs can be written by two separate deliveries:
	// measured at 129 writes for 50 pods on a burst that saturated the capture pool. Making it
	// count runs would mean remembering which pods have been seen, which is state on the path
	// between a run happening and being recorded, and the product refuses that. Naming it
	// honestly costs nothing and is the same answer the overview gives everywhere else.
	Archived int64
	Failures int64
	// LastFailure is the most recent write error, so the reason is one HTTP request away
	// rather than in a log nobody is tailing.
	LastFailure string

	// Unsynced names krow's own namespaces whose informer has not completed its initial LIST.
	// Empty once they have all synced, and empty before Run has built any informer.
	//
	// It exists so that "still starting" can be acted on. State says the watcher has not
	// finished looking; this says where, which for the readiness case that matters — a Role
	// without `list pods` in one namespace — is the whole diagnosis. Readiness over *these*
	// namespaces is all or nothing and deliberately so: a watcher that has seen three of four
	// would put a definition with no rows on a screen that says archiving is fine.
	Unsynced []string

	// UnsyncedObserved names the *observed* namespaces still listing, and is deliberately kept
	// apart from Unsynced rather than folded into it.
	//
	// An observed namespace belongs to another controller — ARC's runners — and krow only reads
	// it. If that read is refused, what is wrong is the Runners screen, and the screen says so.
	// Folding it into Unsynced would make readiness fail for the whole product, and with
	// `replicas: 1` a failing readiness removes the Service: a forgotten RoleBinding in somebody
	// else's namespace would take down the UI, which is the one place the missing grant could
	// have been read. That is the same mistake the archiving *write* failure already refuses to
	// make — see /readyz, which reports a full disk without failing, for the same reason.
	//
	// It is reported rather than swallowed because the failure is otherwise invisible: an
	// informer retrying a forbidden LIST does so for ever, in silence, and the tab would simply
	// stay empty — which reads as "no runners have run", not as "krow may not look".
	UnsyncedObserved []string
}

// Health returns a snapshot. Safe from any goroutine, which the HTTP handlers are.
func (w *Watcher) Health() Health {
	w.mu.Lock()
	defer w.mu.Unlock()
	h := w.health
	// Built fresh on every call rather than stored: the caller must not be handed a slice the
	// watcher goes on to write to, and the informers are the authority on their own state.
	for _, t := range w.syncTargets {
		if t.hasSynced() {
			continue
		}
		if t.observed {
			h.UnsyncedObserved = append(h.UnsyncedObserved, t.namespace)
			continue
		}
		h.Unsynced = append(h.Unsynced, t.namespace)
	}
	return h
}

// enter records a state transition. Since moves with the state and not with anything else,
// so it always answers "how long has it been like this".
func (w *Watcher) enter(s State, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.health.State = s
	// clock reads only fields fixed at construction, so calling it under mu is safe.
	w.health.Since = w.clock()
	if err != nil {
		w.health.StopErr = err.Error()
	}
}

// New returns a Watcher over the jobs namespace, reading logs from the API server.
func New(client kubernetes.Interface, sink Sink, namespace string, logger *slog.Logger) *Watcher {
	now := func() time.Time { return time.Now().UTC() }
	return &Watcher{
		Client: client, Archive: sink, Namespace: namespace,
		Logs:   PodLogs{Client: client},
		Resync: DefaultResync, Logger: logger,
		now: now,
		// Starting from construction rather than from Run, so the window between wiring the
		// watcher up and the informer syncing reports the truth instead of a zero value that
		// looks like a stopped watcher.
		health: Health{State: Starting, Since: now()},
	}
}

// HasSynced reports whether the initial LIST has completed.
//
// Part of archive.Watcher: until it is true, the absence of an execution means "not looked yet"
// rather than "did not happen", and a UI that treated the two alike would tell someone their job
// never ran while the cache was still filling.
func (w *Watcher) HasSynced() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.synced
}

// Run starts the informer and blocks until ctx is cancelled.
//
// The initial list is what recovers terminations that happened while krow was down: an informer
// begins by listing everything matching its selector and delivering each object as an add, so a
// pod that finished during a restart is archived on the next start — as long as it still exists.
// That qualifier is the residual failure mode, and it is documented rather than hidden: the TTL
// controller may have deleted it first, in which case the run is lost. See failure mode 1.
func (w *Watcher) Run(ctx context.Context) (err error) {
	// Every exit path is a stop, including the configuration errors below: they mean this
	// process will archive nothing, and reporting that is the whole point of the state. A
	// cancelled context lands here too — during shutdown that is true and harmless, since
	// the container is going away faster than a liveness probe can act on it.
	w.enter(Starting, nil)
	defer func() { w.enter(Stopped, err) }()

	if w.Client == nil {
		return fmt.Errorf("watch: no Kubernetes client")
	}
	if w.Archive == nil {
		return fmt.Errorf("watch: no archive to write to")
	}
	if w.Namespace == "" {
		return fmt.Errorf("watch: a namespace is required")
	}
	resync := w.Resync
	if resync <= 0 {
		resync = DefaultResync
	}

	// A namespace and the selector to watch it with. Two sets of namespaces means two selectors,
	// which is why this is a pair rather than a bare name.
	type target struct {
		namespace string
		// selector is empty for an observed namespace, and that is the feature rather than an
		// omission — see Watcher.ObservedNamespaces.
		selector string
		// observed marks a namespace another controller owns. It decides whether this informer
		// gates readiness — see the wait below, where the two sets stop being interchangeable.
		observed bool
	}
	targets := make([]target, 0, 1+len(w.ExtraNamespaces)+len(w.ObservedNamespaces))

	// krow's own namespaces first, unchanged: namespaced and label-filtered at the apiserver.
	// The alternative — watching the namespace and discarding in the handler — pays for every
	// other workload's pod churn in memory and bandwidth, in a namespace krow does not own.
	krowNamespaces := make(map[string]bool, 1+len(w.ExtraNamespaces))
	for _, ns := range append([]string{w.Namespace}, w.ExtraNamespaces...) {
		krowNamespaces[ns] = true
		targets = append(targets, target{namespace: ns, selector: LabelSelector()})
	}

	// One informer per namespace, and exactly one. Two informers on one namespace deliver every
	// pod twice under two different mappings, and the second copy is not a harmless duplicate:
	// the upsert keys on the pod UID, so the row an operator sees is whichever mapping wrote
	// last, and it changes between resyncs. Every figure downstream is counted from those rows.
	//
	// The check runs over the observed list and not over krow's own, which is an asymmetry worth
	// stating: a namespace repeated inside Namespace/ExtraNamespaces produces two informers with
	// the *same* selector and the same mapping, which is wasteful and has always been tolerated,
	// and turning it into a startup refusal today would be an unrelated behaviour change on a
	// path that is not what this is about.
	observedNamespaces := make(map[string]bool, len(w.ObservedNamespaces))
	for _, ns := range w.ObservedNamespaces {
		if ns == "" {
			return fmt.Errorf("watch: an observed namespace is the empty string. Name the " +
				"namespace ARC creates its runner pods in, or leave the list out entirely; an " +
				"empty name is not a request to watch every namespace and krow asks for no " +
				"cluster-wide grant that could serve one")
		}
		if krowNamespaces[ns] {
			return fmt.Errorf("watch: namespace %q is configured both as one krow launches "+
				"jobs into and as one it only observes. Name it in exactly one of the two: the "+
				"first is watched with the selector %s and the second with no selector at all, "+
				"so a namespace in both gets two informers, every pod delivered twice under two "+
				"different mappings, and every run counted twice on the overview. Observing is "+
				"for a namespace another controller owns — ARC's runners — and krow launches "+
				"nothing there", ns, LabelSelector())
		}
		if observedNamespaces[ns] {
			return fmt.Errorf("watch: namespace %q is named twice in the observed namespaces. "+
				"Name it once: a second entry is a second informer over the same pods, not a "+
				"second thing to watch", ns)
		}
		observedNamespaces[ns] = true
		targets = append(targets, target{namespace: ns, observed: true})
	}

	// One factory per namespace. A single factory cannot watch two namespaces and cannot watch
	// all of them without cluster-wide list/watch on pods, which is a grant this product does
	// not ask for — see the chart's Roles, which are namespaced on purpose.
	var factories []informers.SharedInformerFactory
	var informerList []cache.SharedIndexInformer
	for _, t := range targets {
		// Bound outside the closure. The tweak runs on every relist, long after this loop.
		selector := t.selector
		factory := informers.NewSharedInformerFactoryWithOptions(w.Client, resync,
			informers.WithNamespace(t.namespace),
			informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
				opts.LabelSelector = selector
			}),
		)
		factories = append(factories, factory)
		informerList = append(informerList, factory.Core().V1().Pods().Informer())
	}

	// Everything this watcher never reads is dropped before the cache keeps it.
	//
	// The informer holds every matching pod in memory until the TTL controller deletes it, and the
	// TTL defaults to 24 hours — so the cache is one day of job volume, held whole. Measured on a
	// real krow job pod: 18.5 KB of JSON, of which 8 KB is managedFields. At the 10 000 jobs a day
	// this product is designed to compile, that is several hundred megabytes of resident memory for
	// two fields nothing here looks at.
	//
	// Only metadata is dropped, and only the two entries that are pure bookkeeping. The spec stays:
	// Execution reads the containers, the node and the images out of it, and the annotations carry
	// the parameter and option values a run was launched with. Trimming those to save a few more
	// bytes would be trading a measured win for an unmeasured breakage.
	for _, pods := range informerList {
		if err := pods.SetTransform(stripPodBookkeeping); err != nil {
			return fmt.Errorf("watch: install the pod transform: %w", err)
		}
	}

	// Add, Update and Delete.
	//
	// **Delete used to be deliberately absent, and the reasoning is kept here because it is half
	// right and half false.** It read: "a pod being deleted tells us nothing new: either it
	// already terminated and was archived, or it never terminated and there is nothing to
	// record." The second half still holds and deleted() enforces it. The first half was a claim
	// about dispatch, and it stopped being true the moment dispatch could drop a delivery: the
	// row used to be written *behind* the capture slot, so a dropped delivery lost the whole run
	// and "terminated but not archived" — a case the old sentence has no name for — was not only
	// reachable but common. Measured against a real apiserver on 2026-09-03: fifty pods finishing
	// together with 3.6 MB of output each, an ordinary GitHub Actions log, and about three
	// quarters of the runs were never archived at all.
	//
	// dispatch no longer puts the row behind the slot, which closes that case for any pod that
	// sticks around to be re-delivered. This handler is for the pod that does not. ARC deletes a
	// runner pod the moment it finishes, so there is no later resync to retry against, and
	// without something here the run is simply absent from history — indistinguishable from one
	// that never happened. With it, it is a row that says its output is gone.
	//
	// It still does not recover the logs and is not meant to: the fix for the TTL race remains
	// the TTL floor. What it recovers is the *existence* of the run, which is the part nothing
	// else can reconstruct.
	for _, pods := range informerList {
		if _, err := pods.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj any) {
				w.dispatch(ctx, obj)
			},
			UpdateFunc: func(_, obj any) {
				w.dispatch(ctx, obj)
			},
			DeleteFunc: func(obj any) {
				w.deleted(ctx, obj)
			},
		}); err != nil {
			return fmt.Errorf("watch: add pod handler: %w", err)
		}
	}

	for _, factory := range factories {
		factory.Start(ctx.Done())
	}
	// Blocking until krow's own caches sync makes "the watcher is running" mean "everything
	// currently terminated has been seen", which is what a readiness signal needs to be able to
	// say. Every one of them and not the first: a watcher that reported ready with one namespace
	// still listing would put a definition with no rows on a screen that says archiving is fine.
	//
	// **The observed namespaces are excluded from that wait, and the asymmetry is the point.**
	// They belong to another controller, so the grant to read them is one krow's chart cannot
	// make on its own behalf — a missing RoleBinding there is an ordinary first-install mistake.
	// An informer refused a LIST retries for ever, so waiting on it would leave the watcher in
	// Starting permanently, readiness red, and with `replicas: 1` the Service removed: a
	// forgotten grant in somebody else's namespace would take the whole UI down, including the
	// Runners screen that names the namespace and the verb to grant. The failure belongs to the
	// screen it breaks, not to the process — the same reading of "which probe does this belong
	// to" that keeps an archiving write failure off /healthz.
	//
	// What must not happen is for it to become invisible instead, which is why the predicate is
	// still tracked and reported through Health.UnsyncedObserved.
	synced := make([]cache.InformerSynced, 0, len(informerList))
	tracked := make([]syncTarget, 0, len(informerList))
	for i, pods := range informerList {
		if !targets[i].observed {
			synced = append(synced, pods.HasSynced)
		}
		tracked = append(tracked, syncTarget{
			namespace: targets[i].namespace,
			hasSynced: pods.HasSynced,
			observed:  targets[i].observed,
		})
	}
	// Published *before* the wait, not after it. The whole point of naming an unsynced namespace
	// is to answer "why has this been starting for ten minutes", and a list that only appears
	// once everything has synced answers it exactly never.
	w.mu.Lock()
	w.syncTargets = tracked
	w.mu.Unlock()
	if !cache.WaitForCacheSync(ctx.Done(), synced...) {
		// Cancelled during the initial list. Not an error: it is what shutdown looks like from
		// in here.
		return ctx.Err()
	}
	w.mu.Lock()
	w.synced = true
	w.mu.Unlock()
	w.enter(Running, nil)
	w.Logger.Info("archiving watcher started",
		"namespace", w.Namespace, "alsoWatching", w.ExtraNamespaces,
		// Logged apart from the others because they are watched under a different rule, and an
		// operator reading this line needs to see which namespaces krow is archiving wholesale.
		"observing", w.ObservedNamespaces,
		"resync", resync.String(), "selector", LabelSelector())

	<-ctx.Done()
	w.Logger.Info("archiving watcher stopped", "namespace", w.Namespace)
	return nil
}

// disposition is how much of an archiving one delivery is able to do.
//
// It exists because the two halves of archiving have wildly different costs and only one of them
// needs bounding. Writing the row is a local upsert; reading the output is an open stream against
// the apiserver that can run for minutes and carries a whole job's output through this process.
type disposition int

const (
	// withOutput: this call holds a capture slot, so the row and the output are written
	// together. The ordinary path, and the only one that runs on its own goroutine.
	withOutput disposition = iota
	// rowOnly: every capture slot was busy. The run is recorded and says its output has not been
	// read; a later delivery reads it. Losing a run's logs is a strictly smaller loss than
	// losing the run.
	rowOnly
	// gone: the pod has been deleted. There is nothing left to read and no later delivery will
	// come, so the row is written with its output recorded as missing.
	gone
)

// String names the disposition for the archiving log line.
//
// Terse on purpose: it is a log field, and what an operator needs from it is whether a run with no
// output on its page was given up on, has not been tried yet, or was collected before krow could
// look.
func (d disposition) String() string {
	switch d {
	case rowOnly:
		return "deferred"
	case gone:
		return "gone"
	default:
		return "captured"
	}
}

// dispatch archives one delivery, deciding on the informer's goroutine how much of it can be done.
//
// **The row is not behind the capture slot, and that ordering is the whole of this function.**
// The bound exists for log streaming, which is the unbounded-data half; the row is one small local
// upsert. So a delivery that cannot have a slot still writes its row, here and now, and says its
// output has not been captured. A busy capture pool costs a run its logs; it must never cost a run
// its existence.
//
// It used to drop such a delivery outright, on the grounds that "the pod is a fact and the next
// resync re-delivers it". The fact was true and the conclusion was false, because handle — which
// wrote the row as well as the logs — ran *behind* the slot. Measured against a real apiserver on
// 2026-09-03, with pods deleted on completion the way ARC deletes them:
//
//	 14 KB of output per pod, 50 and 200 pods   no loss
//	360 KB per pod, 50 pods, five runs          6%, 46%, 42%, 6%, 10% never archived
//	3.6 MB per pod, 50 pods                     ~75% never archived
//
// and the dropped deliveries were exactly the missing runs. Nor did the resync rescue them: with
// the pods kept alive and four extra full re-deliveries, 34% were still absent, because a resync
// re-delivers *every* terminal pod into the same four slots and the runs already archived compete
// with the ones that never were. Under a burst it does not converge.
//
// Three rules survive unchanged, and none of them is a queue:
//
//   - **bounded**: at most maxConcurrentCaptures log streams at once, and the claim never blocks;
//   - **single-flight per pod**: the same pod delivered twice runs once, because the
//     capture-then-write sequence is idempotent between attempts, not during them;
//   - **nothing survives**: no slot and no inflight entry outlives its goroutine, so there is
//     nothing to persist and nothing to lose.
func (w *Watcher) dispatch(ctx context.Context, obj any) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		// Something that is not a pod. A DeletedFinalStateUnknown tombstone reaches deleted()
		// rather than this, and is unwrapped there.
		return
	}
	// The cheap decision happens here, on the informer goroutine: most deliveries are pods that
	// have not terminated, and spending a slot to discover that would make the bound meaningless.
	if _, terminal := ExecutionFor(pod, w.clock()); !terminal {
		return
	}
	uid := string(pod.UID)
	if !w.begin(uid) {
		return
	}
	if w.takeCapture() {
		go func() {
			defer func() {
				w.releaseCapture()
				w.release(uid)
			}()
			w.handle(ctx, pod, withOutput)
		}()
		return
	}
	// Every slot is busy. The run is recorded on this goroutine, because that is one local
	// upsert with no apiserver call in it — the informer's own delivery buffer absorbs the
	// latency, and a row written a little late is not a row that was never written. What must
	// not happen here is anything that talks to the network; see handle, which is why the
	// notification is not sent from this path.
	defer w.release(uid)
	w.handle(ctx, pod, rowOnly)
}

// deleted records a pod that has gone away, when nothing has archived it yet.
//
// The half of the old "Add and Update, not Delete" reasoning that is still true is enforced here:
// a pod deleted while it was still running produced no outcome, and inventing one would put a run
// in the history that never ended. Cancellation is the case where somebody deliberately wants a
// running pod recorded, and it has its own path — CaptureNow, which reads the output first,
// because that is the one deletion krow knows about in advance.
//
// It writes no logs and attempts none: there is no container left to ask. The archiver turns that
// into LogStateMissing, which is the honest description — the run happened and its output is gone
// — and is a different thing from LogStateNone, which means nobody has tried yet.
func (w *Watcher) deleted(ctx context.Context, obj any) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		// The informer lost track and is telling us after the fact. The last state it held is
		// inside the tombstone, and by now it is the only copy of this pod anywhere.
		tombstone, isTombstone := obj.(cache.DeletedFinalStateUnknown)
		if !isTombstone {
			return
		}
		if pod, ok = tombstone.Obj.(*corev1.Pod); !ok {
			return
		}
	}
	if _, terminal := ExecutionFor(pod, w.clock()); !terminal {
		return
	}
	uid := string(pod.UID)
	if !w.begin(uid) {
		// A capture is running for this pod right now, and it will resolve the deletion itself:
		// the stream fails with a NotFound, which the archiver already reads as "collected
		// before it could be read". Writing from here as well would race that goroutine for the
		// same row's log state, and the winner would be whichever finished last rather than
		// whichever knew more.
		return
	}
	defer w.release(uid)
	w.handle(ctx, pod, gone)
}

// begin claims a pod for the caller, or reports that somebody else already has it.
//
// Single-flight and not a queue: a caller refused here does nothing at all, rather than waiting
// for its turn. The same pod delivered twice — Add racing Update, which informers do — must be
// archived once, because the capture-then-write sequence is idempotent between attempts and not
// during them.
func (w *Watcher) begin(uid string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.inflight == nil {
		w.inflight = map[string]bool{}
	}
	if w.inflight[uid] {
		return false
	}
	w.inflight[uid] = true
	return true
}

// takeCapture claims one of the log-streaming slots, without ever waiting for one.
//
// Never blocking is what keeps the bound from becoming the work queue this component refuses to
// be: a caller that cannot have a slot does something smaller instead of standing in line.
func (w *Watcher) takeCapture() bool {
	w.capturesOnce.Do(func() { w.captures = make(chan struct{}, maxConcurrentCaptures) })
	select {
	case w.captures <- struct{}{}:
		return true
	default:
		return false
	}
}

func (w *Watcher) releaseCapture() { <-w.captures }

// stripPodBookkeeping is the informer's transform: it removes what the cache does not need to keep.
//
// A transform sees tombstones as well as objects, and returning an error for one would stop the
// informer — so anything unrecognised is passed through untouched rather than rejected. The only
// thing that can appear here besides a pod is cache.DeletedFinalStateUnknown, whose inner object has
// already been through this function once.
func stripPodBookkeeping(obj any) (any, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return obj, nil
	}
	pod.ManagedFields = nil
	// kubectl's record of the last applied object: a second full copy of the manifest, stored as a
	// string on the object it describes. Nothing in krow reads it, and it is the single largest
	// annotation a pod can carry.
	delete(pod.Annotations, corev1.LastAppliedConfigAnnotation)
	return pod, nil
}

func (w *Watcher) release(uid string) {
	w.mu.Lock()
	delete(w.inflight, uid)
	w.mu.Unlock()
}

// handle archives one pod that has terminated, as far as its disposition allows.
//
// Errors are logged and dropped rather than returned or retried here. There is nowhere useful to
// return them to, and a retry loop would be the work queue this component deliberately does not
// have. The next resync re-delivers the pod, and because the write is an upsert the retry costs
// nothing.
func (w *Watcher) handle(ctx context.Context, pod *corev1.Pod, d disposition) {
	// ExecutionFor and not Execution: which mapping a pod gets is decided by the pod, never by
	// which informer delivered it. An observed namespace that happens to hold a krow job files
	// it against its definition, and a krow namespace that holds anything else does not pretend
	// the pod was one of ours.
	e, ok := ExecutionFor(pod, w.clock())
	if !ok {
		return
	}
	ev := archive.TerminationEvent{
		Execution: e,
		// Not part of the row, and not stored: it tells the handler how to read this output. See
		// archive.TerminationEvent.Runtime.
		Runtime: pod.Annotations[emit.AnnotationRuntime],
	}
	switch d {
	case withOutput:
		// Sections are resolved here, from the informer's copy of the pod, so the handler makes
		// no API calls except to stream what it is given. The readers are lazy: nothing is
		// downloaded unless the handler decides to.
		ev.Sections = sectionsFor(pod, w.logs())
	case gone:
		ev.PodDeleted = true
	case rowOnly:
		// No sections, which is how this asks for the row and nothing else. The archiver records
		// LogStateNone for it — "nobody has read this yet" — and a later delivery still can.
	}
	if err := w.Archive.OnTerminated(ctx, ev); err != nil {
		w.record(err)
		w.Logger.Error("could not archive a terminated pod; the next resync will retry",
			"pod", pod.Name, "namespace", pod.Namespace, "phase", e.Phase, "err", err)
		return
	}
	w.record(nil)
	// After the write, and deliberately not inside it. The archive is the product's job; telling
	// somebody is a courtesy that must never be able to prevent it.
	//
	// **Only from the capture goroutine.** The other two dispositions run on the informer's own
	// goroutine, and a notification is an HTTP request to somebody else's webhook: putting one
	// there would stall every later delivery behind a Slack timeout, which is precisely the stall
	// the capture bound exists to remove (audit BUG-2). The cost is worth stating rather than
	// hiding — a run recorded without its output is notified when a later delivery captures it,
	// and a run whose pod was deleted before any capture is recorded but never notified. Both are
	// strictly better than the run being absent from history, which is what happened before.
	if d == withOutput && w.Report != nil {
		w.Report(ctx, e)
	}
	w.Logger.Info("archived an occurrence",
		// sourceKind, because "definition" is the name of a krow job for one row and the name of
		// an ARC scale set for the next, and a log line that does not say which is unreadable.
		"sourceKind", e.SourceKind, "definition", e.SourceName, "pod", e.PodName, "phase", e.Phase,
		"durationMs", e.DurationMS, "execution", e.ID,
		// What became of the output. A page showing a run with no logs has three different
		// reasons behind it, and this is the only place that says which — "deferred" repeated
		// across a burst is also the signal that the capture bound is saturated.
		"output", d.String())
}

// record counts one archiving attempt.
//
// Both totals are kept rather than only the failures: "37 failures" is alarming and
// meaningless, while "37 failures and 0 archived" is a broken archive and "37 failures and
// 4000 archived" is a disk that filled up an hour ago. The failure text is kept because the
// alternative is asking whoever is on call to correlate a log line with an HTTP status.
func (w *Watcher) record(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		w.health.Failures++
		w.health.LastFailure = err.Error()
		return
	}
	w.health.Archived++
}

// logs is the configured source, defaulting to the API server.
func (w *Watcher) logs() LogSource {
	if w.Logs != nil {
		return w.Logs
	}
	return PodLogs{Client: w.Client}
}

func (w *Watcher) clock() time.Time {
	if w.now == nil {
		return time.Now().UTC()
	}
	return w.now()
}
