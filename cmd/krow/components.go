package main

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
)

// What every background component is doing, so that one dying is not invisible.
//
// The gap this closes is audit OBS-5. `runComponent` logged "component stopped early; it will not
// restart on its own" at Error and returned, and **nothing recorded it** — so a reconciler whose
// goroutine exited left the product reporting healthy for ever, with `/healthz` answering ok,
// `/readyz` listing no problem and `/metrics` carrying no series that had moved. The window that
// raised it had just taken the number of such components from one to four.
//
// ## Why it lives here and not on the reconcilers
//
// Four `Health()` methods on four reconcilers was the obvious shape and is the wrong one: it needs
// a change in `internal/krow/crd` for something that is not the reconcilers' business, it says
// nothing about the archiving watcher or the demo kubelet, and it would have to be repeated by
// whatever component is added next. `runComponent` is the single door every one of them already
// goes through, so a registry there is complete by construction rather than by discipline.
//
// ## What it can and cannot say, which is the whole of its correctness
//
// It knows exactly one thing: **whether the goroutine has returned.** That is deliberate, and it is
// what makes it safe to wire to a liveness probe.
//
// A component that is running but *wedged* — an informer retrying a LIST the Role forbids, for ever
// — has not returned, so it is `running` here and cannot fail liveness. That case is the one this
// repository has already paid for: a liveness probe wired to it restarts the pod every 45 seconds
// and buries a readable RBAC error behind a crash loop. See docs/DESIGN.md, "which probe a failure
// belongs to is decided by can a restart fix this". The registry is incapable of reporting it,
// which is a feature: there is no state here for a future edit to mistake for "stopped".
//
// What it does report is a goroutine that ended, which nothing supervises and no amount of waiting
// recovers. A new process is the only remedy, and that is what a liveness probe is for.
type components struct {
	mu    sync.RWMutex
	byID  map[string]componentStatus
	order []string

	now func() time.Time
}

// componentPhase is what happened to a component's goroutine.
type componentPhase int

const (
	// componentRunning: entered runComponent, has not returned.
	componentRunning componentPhase = iota
	// componentStoppedCleanly: returned nil, or the context was cancelled. That is shutdown, and
	// shutdown must not fail a probe — a pod being drained would otherwise report itself broken on
	// the way out and have its termination logged as a fault.
	componentStoppedCleanly
	// componentStoppedEarly: returned an error of its own. The liveness case.
	componentStoppedEarly
)

func (p componentPhase) String() string {
	switch p {
	case componentRunning:
		return "running"
	case componentStoppedCleanly:
		return "stopped"
	default:
		return "stopped-early"
	}
}

// componentStatus is one component, as the three endpoints read it.
type componentStatus struct {
	Name  string
	Phase componentPhase
	// Err is what Run returned, for the phase that has one. Carried rather than summarised: the
	// message is the only thing that distinguishes "the CRD is not installed" from "the Role has no
	// list verb", and both arrive here as a component that stopped.
	Err string
	// Since is when the phase was entered — start time while running, stop time once stopped. A
	// component that died four hours ago reads differently from one that died during this scrape.
	Since time.Time
}

// newComponents returns an empty registry. now is injectable so a test can assert a timestamp.
func newComponents(now func() time.Time) *components {
	if now == nil {
		now = time.Now
	}
	return &components{byID: map[string]componentStatus{}, now: now}
}

// run runs a background component and records how it ended.
//
// A method rather than the free function this replaces, and that is the point: the registry is no
// longer something a call site can forget. A component started without one would be exactly the
// invisible component OBS-5 is about, and there is now no way to spell that.
//
// Deliberately still not fatal, and the original reasoning is unchanged and worth keeping: every
// component here is off the critical path of an execution — a job runs whether or not anything is
// recording it — so taking the process down would convert "the history has a gap" into "nobody can
// author a job either". What has changed is only that the degradation is now *reported*: the
// process stays up, and the probes stop claiming everything is fine.
func (c *components) run(ctx context.Context, name string, logger *slog.Logger, fn func(context.Context) error) {
	c.start(name)
	err := fn(ctx)
	// The classification is finish's, not this function's, and that placement was a correction: it
	// began here, and a test that recorded a stop through `finish` directly then landed a
	// cancellation in the stopped-early phase and failed liveness on an ordinary SIGTERM. One
	// definition of "clean" in the one place that writes the phase is what makes that unspellable.
	c.finish(name, err)
	if cleanStop(err) {
		logger.Info("component stopped", "component", name)
		return
	}
	logger.Error("component stopped early; it will not restart on its own",
		"component", name, "err", err)
}

// cleanStop reports whether an ended component ended on purpose.
//
// A nil return is a component that finished its work; a cancelled context is shutdown, and arrives
// on every SIGTERM. Neither may fail a probe — a pod being drained would otherwise spend its last
// seconds reporting itself broken and have its own termination recorded as a fault.
func cleanStop(err error) bool { return err == nil || errors.Is(err, context.Canceled) }

// start records a component as running, keeping the order components were started in.
func (c *components) start(name string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, seen := c.byID[name]; !seen {
		c.order = append(c.order, name)
	}
	c.byID[name] = componentStatus{Name: name, Phase: componentRunning, Since: c.now()}
}

// finish records how a component ended, deciding for itself which kind of ending it was.
//
// The decision lives here rather than at the call site so that there is one definition of a clean
// stop however the registry is written — see cleanStop. A caller that classified for itself would
// be a second definition, and the first thing it got wrong was cancellation.
func (c *components) finish(name string, err error) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := componentStatus{Name: name, Phase: componentStoppedCleanly, Since: c.now()}
	if !cleanStop(err) {
		st.Phase, st.Err = componentStoppedEarly, err.Error()
	}
	c.byID[name] = st
}

// snapshot returns every component, in the order they were started.
//
// Start order rather than alphabetical, because it is the order the composition root wires them in
// and therefore the order a reader of `cmd/krow/main.go` expects. A copy, so a caller iterating it
// cannot be racing a component that is stopping.
func (c *components) snapshot() []componentStatus {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]componentStatus, 0, len(c.byID))
	for _, name := range c.order {
		if st, ok := c.byID[name]; ok {
			out = append(out, st)
		}
	}
	return out
}

// stoppedEarly returns the components a restart is the only remedy for, oldest failure first.
//
// Oldest first for the reason the refusal list is: with several, the one that has been dead longest
// is the one nobody noticed, and it is usually the cause rather than a consequence.
func (c *components) stoppedEarly() []componentStatus {
	out := make([]componentStatus, 0)
	for _, st := range c.snapshot() {
		if st.Phase == componentStoppedEarly {
			out = append(out, st)
		}
	}
	slices.SortStableFunc(out, func(a, b componentStatus) int { return a.Since.Compare(b.Since) })
	return out
}

// componentProblem is the sentence a probe reports for a component that stopped early.
//
// Shaped like watcherProblem, and saying the same two things every operator-facing failure in this
// binary says: what stopped working, and what the remedy is. "Component failed" would send somebody
// to read logs, which is where the message already was and where it went unnoticed for a month.
func componentProblem(st componentStatus) string {
	msg := "the " + st.Name + " has stopped and nothing restarts it; this process has to be " +
		"replaced (stopped " + st.Since.UTC().Format(time.RFC3339) + ")"
	if st.Err != "" {
		msg += ": " + st.Err
	}
	return msg
}

// logPrimeFailure reports a library reconciler that could not LIST its kind at startup — and tells
// the two reasons apart (audit OBS-6).
//
// The kind being unknown to the apiserver is the *expected* state of every cluster that has not applied
// a newer CRD by hand, because `crds/` is installed once and never upgraded by helm. Logged at Warn
// like a real failure, it spent the one signal that would report an RBAC denial or an unreachable
// apiserver on a state nobody needs to act on today. So the unknown kind is Info and names the file to
// apply; anything else is a Warn carrying the error.
func logPrimeFailure(logger *slog.Logger, kind, crdFile, consequence string, err error) {
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		logger.Info("the "+kind+" CRD is not installed on this cluster, so "+kind+" resources are not "+
			"read; to use them, apply deploy/helm/krow/crds/"+crdFile, "kind", kind)
		return
	}
	logger.Warn("could not read "+kind+" resources at startup; "+
		consequence, "kind", kind, "err", err)
}
