package watch

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

// Archive is the write side of the archive, as the archiver uses it.
//
// Three methods, in the order they are called: the row first, then the blob, then what happened to
// the blob. That split is not an accident of the interface — it is the reason a capture failure
// cannot lose the run. The metadata row is written the moment the pod is observed, and everything
// after it is a refinement that may fail on its own.
type Archive interface {
	Put(ctx context.Context, e archive.Execution) error
	Store(ctx context.Context, executionID string, createdAt time.Time,
		sections []archive.LogSectionReader) (archive.LogBundle, error)
	SetLogState(ctx context.Context, id string, state archive.LogState, raw, stored int64, day string) error
	// GetByPodUID answers "have we already archived this pod", which is what stops a resync
	// re-downloading every log in the namespace every ten minutes. It is the only read the
	// archiver performs, and it never changes *what* is written — only whether the work is
	// repeated. See Archiver.OnTerminated.
	GetByPodUID(ctx context.Context, podUID string) (archive.Execution, error)
}

// Archiver turns one terminal pod into a row and a log blob.
//
// It implements archive.TerminationHandler, which is where the shape comes from: the informer
// resolves everything from its caches and hands over a finished TerminationEvent, so this makes no
// API calls of its own except to stream logs. That keeps the decision about *what happened* in a
// pure function (Execution) and the decision about *what to do with it* here.
type Archiver struct {
	Archive Archive
	Logger  *slog.Logger

	// CaptureTimeout bounds one occurrence's log capture. Zero means DefaultCaptureTimeout.
	CaptureTimeout time.Duration

	// Hints says how a runtime summarises its output per host, when it does. Nil means no summary
	// is ever parsed, which is the correct behaviour for an instance whose catalog declares none —
	// and the default, so a caller that forgets it archives exactly as before.
	Hints RecapHints
	// Packages says how a runtime's installer reports what it installed. Same rule: nil is a
	// supported wiring and archives exactly as before.
	Packages PackageHints
	// Links says where an *observed* run can be read at the forge. Nil means no links, which is the
	// correct wiring for an instance that observes no namespace, and the default.
	//
	// Configuration rather than a cluster read, and ForgeLinks says at length why: the object that
	// would give a precise link also carries a registration credential, and there is no narrower
	// grant than "the whole object".
	Links ForgeLinks

	now func() time.Time
}

// DefaultCaptureTimeout bounds how long one occurrence's logs may take to stream.
//
// Generous, because 32 MiB over a slow link is not a fault, and bounded, because a hung stream
// would otherwise hold a capture slot until the process restarted. Exceeding it records
// LogStateFailed with the reason: the run is archived either way, and a truthful "we gave up
// reading this" beats an execution page that waits forever.
const DefaultCaptureTimeout = 2 * time.Minute

var _ archive.TerminationHandler = (*Archiver)(nil)

// NewArchiver returns an Archiver writing to arc.
func NewArchiver(arc Archive, logger *slog.Logger) *Archiver {
	return &Archiver{
		Archive: arc, Logger: logger,
		CaptureTimeout: DefaultCaptureTimeout,
		now:            func() time.Time { return time.Now().UTC() },
	}
}

// OnTerminated archives one occurrence: the row, then its output.
//
// The order is the whole design of this function. The row goes in first and unconditionally, so a
// run is never lost because its logs could not be read — and log capture then has its own outcome,
// recorded on the row, distinguishing five states the UI renders differently:
//
//	stored     the bytes are in the day shard
//	truncated  the stream exceeded the per-occurrence cap; head and tail kept
//	none       nobody has read it: nothing ran, or the watcher had no capture slot free
//	missing    the pod was gone before it could be read — the TTL race, failure mode 3
//	failed     the read or the write errored; Message says why
//
// An event carrying no sections asks for the row and nothing else, and that is a supported call
// rather than a degenerate one: it is how the watcher records a run while every capture slot is
// busy. `none` is the honest answer to it, because a later delivery can still capture the output —
// which is the difference between this and `missing`, and the reason the two are not one state.
//
// Idempotent, because delivery is at-least-once. Put upserts on pod UID, and a pod whose logs are
// already accounted for skips capture entirely: without that, every ten-minute resync would
// re-stream every log still in the namespace, which is the one part of archiving that is not cheap
// to repeat.
func (a *Archiver) OnTerminated(ctx context.Context, ev archive.TerminationEvent) error {
	e := ev.Execution

	// Where this run can be read at the forge, BEFORE the row is written.
	//
	// The ordering is the value of it, not an accident of where the line sits. A runner whose
	// output krow lost is precisely the one somebody needs to open at the forge, so a link
	// attached after a successful capture would be missing from every row that needs it most.
	//
	// Recorded on the row rather than derived when the screen renders, which is the other half of
	// the same argument: the archive is a record of what happened, and a URL computed from today's
	// configuration is not a fact about a run from March. A scale set repointed at another
	// repository must not silently relabel the history of the one it used to serve.
	if run, ok := a.Links.For(e); ok {
		e.ExternalRunURL, e.ExternalRunName = run.URL, run.Name
	}

	// The row first. Everything below may fail; this may not be skipped.
	if err := a.Archive.Put(ctx, e); err != nil {
		return err
	}

	// Then, before any of the three writes below, the question of whether this run's output is
	// already accounted for — because every one of them would make an accounted-for row *worse*.
	// A delivery from a deletion would call stored output missing; a delivery that could not take
	// a capture slot would call it unread; and a re-capture would re-download it. The check moved
	// above the first two on 2026-09-03, when those two deliveries started happening to pods that
	// had already been captured. SetLogState overwrites unconditionally, so ordering is the only
	// thing standing between an at-least-once delivery and an archive that forgets a log it holds.
	if a.alreadyCaptured(ctx, e) {
		return nil
	}

	// A pod observed only through its deletion has no logs to read — there is no container left
	// to ask. Recorded as missing rather than attempted, which is the honest description: the run
	// happened and its output is gone.
	if ev.PodDeleted {
		return a.setState(ctx, e, archive.LogStateMissing, 0, 0, "")
	}
	if len(ev.Sections) == 0 {
		// Two causes, one state. Either nothing ever started — a missing Secret, an image that
		// would not pull — or the watcher had no capture slot free and asked for the row alone.
		// LogStateNone covers both, and covers them correctly: it means "nobody has read this",
		// which is different from "we tried and it was gone" (missing) and from "we tried and it
		// broke" (failed). A later delivery may still capture it, and that is exactly why this
		// must not claim the output is lost.
		return a.setState(ctx, e, archive.LogStateNone, 0, 0, "")
	}

	timeout := a.CaptureTimeout
	if timeout <= 0 {
		timeout = DefaultCaptureTimeout
	}
	captureCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// The per-host summary, read from the same bytes on their way to the shard. Nil parser for every
	// runtime that prints no such thing, which is every runtime but Ansible — and then the sections
	// are handed to the sink untouched.
	recap := a.recapParser(ev.Runtime)
	sections := recapTee(ev.Sections, recap)
	// And what the installer actually put on disk, from the init container's own output. The archive
	// exists to answer "which code ran on 12 March", and the declaration alone cannot: a pinned
	// collection still pulls in its own requirements at whatever version they allowed.
	packages := a.packageParser(ev.Runtime)
	sections = packageTee(sections, packages)
	// And which commit was actually checked out, from the clone container's own output. Not
	// conditional on a runtime hint, unlike the two above: the marker is printed by a script this
	// package's own emitter writes, so it is the same line for every runtime, and a definition
	// with no git source simply never prints it.
	revision := &revisionParser{}
	sections = revisionTee(sections, revision)
	// And, for a runner krow only observed, which repository and run it served — from the runner's own
	// diagnostic output. forgerun.go says why this is the source and not ARC's EphemeralRunner.
	var forgeRun *forgeRunParser
	if e.SourceKind == archive.SourceKindObserved {
		forgeRun = &forgeRunParser{}
		sections = forgeRunTee(sections, forgeRun)
	}

	bundle, err := a.Archive.Store(captureCtx, e.ID, e.CreatedAt, sections)
	if err != nil {
		// The one distinction worth getting right in this function. A pod deleted between the
		// termination being observed and its logs being read is the TTL race — common, expected,
		// and not a fault anybody can fix after the fact. Anything else is a real failure an
		// operator should see.
		state := archive.LogStateFailed
		if IsGone(err) || errors.Is(err, context.DeadlineExceeded) && IsGone(context.Cause(captureCtx)) {
			state = archive.LogStateMissing
		}
		if IsGone(err) {
			a.Logger.Info("the pod was collected before its output could be read; "+
				"the run is archived without it",
				"execution", e.ID, "pod", e.PodName)
		} else {
			a.Logger.Error("could not capture logs; the run is archived without them",
				"execution", e.ID, "pod", e.PodName, "err", err)
		}
		// The reason goes on the row, so the execution page can say why rather than showing an
		// empty box. Message is only used this way when LogState is failed — see archive.Execution.
		if state == archive.LogStateFailed {
			e.Message = err.Error()
			if putErr := a.Archive.Put(ctx, e); putErr != nil {
				a.Logger.Error("could not record why capture failed", "execution", e.ID, "err", putErr)
			}
		}
		return a.setState(ctx, e, state, 0, 0, "")
	}

	// The summary goes on the row after the capture succeeded, through the same idempotent Put.
	//
	// After and not before, because it is derived from the bytes that were actually stored: a capture
	// that failed has no table to report, and writing one from a partial read would be a claim about
	// a run whose output the archive admits it does not have.
	//
	// **It does not touch the phase.** The occurrence's outcome is the pod's exit code, as it always
	// has been. A play can fail on one host out of two hundred and exit non-zero, and it can print a
	// clean recap and then fail in a handler — so a table read out of text must never be allowed to
	// overrule the kernel. The recap informs; it does not decide.
	e.HostResults = hostResults(recap)
	e.Dependencies = resolvedPackages(packages)
	e.GitRevision = revision.Revision()
	// The runner's own word beats the configured link: it names this run rather than a repository's
	// list, and it is the only answer an organisation-scoped scale set has. A URL the output did not
	// support (no https server) keeps the configured one rather than dropping to none.
	named := false
	if forgeRun != nil {
		if run, ok := forgeRun.Run(); ok {
			e.ExternalRunName = run.Name
			if run.URL != "" {
				e.ExternalRunURL = run.URL
			}
			named = true
		}
	}
	if len(e.HostResults) > 0 || len(e.Dependencies) > 0 || e.GitRevision != "" || named {
		if err := a.Archive.Put(ctx, e); err != nil {
			// Logged and swallowed: the run is archived and its output is stored, and losing the
			// summary is strictly less bad than reporting the whole archiving as failed. The next
			// resync skips capture (alreadyCaptured) and would not retry this, which is the honest
			// cost — recorded here so it is a known gap rather than a silent one.
			a.Logger.Error("captured the output but could not record what it says about the run",
				"execution", e.ID, "pod", e.PodName,
				"hosts", len(e.HostResults), "packages", len(e.Dependencies), "err", err)
		}
	}

	state := archive.LogStateStored
	if bundle.Truncated {
		state = archive.LogStateTruncated
	}
	if err := a.setState(ctx, e, state, bundle.SizeRaw, bundle.SizeStored, dayOf(e.CreatedAt)); err != nil {
		return err
	}
	a.Logger.Info("captured output",
		"execution", e.ID, "pod", e.PodName, "sections", len(bundle.Sections),
		"raw", bundle.SizeRaw, "stored", bundle.SizeStored, "truncated", bundle.Truncated)
	return nil
}

// alreadyCaptured reports whether this pod's output is already accounted for.
//
// The check is on the *log state*, not on the row's existence: a row written by a previous
// delivery whose capture had not run yet must still be captured. So a resync retries exactly the
// captures that failed and skips the ones that succeeded — which is the whole of the watcher's
// retry mechanism, and the reason it needs no queue.
//
// A read error is treated as "not captured". Re-capturing costs bandwidth; skipping on a failed
// read would lose the output for good. That direction is still right now that a deletion and a
// slot-less delivery consult this too — an unreadable archive means SetLogState is about to fail
// as well, so the wrong answer here changes nothing that the working answer would have saved.
func (a *Archiver) alreadyCaptured(ctx context.Context, e archive.Execution) bool {
	existing, err := a.Archive.GetByPodUID(ctx, e.PodUID)
	if err != nil {
		return false
	}
	switch existing.LogState {
	case archive.LogStateStored, archive.LogStateTruncated, archive.LogStateExpired:
		// Expired counts as accounted for: the shard has been deleted by retention, and
		// re-capturing would write a blob for a day the archive has deliberately dropped.
		return true
	default:
		return false
	}
}

// recapParser builds the parser for this occurrence's runtime, or nil.
//
// Nil for a runtime with no hint, for an unwired Hints, and for a hint that will not compile — the
// last of which cannot happen through the catalog loader, which refuses such a descriptor at load,
// but can through a hand-wired test. Failing soft here is right: a bad pattern must not stop a run
// being archived.
func (a *Archiver) recapParser(runtime string) *model.RecapParser {
	if a.Hints == nil || runtime == "" {
		return nil
	}
	hint, ok := a.Hints(runtime)
	if !ok {
		return nil
	}
	p, err := model.NewRecapParser(hint)
	if err != nil {
		a.Logger.Error("the runtime declares a per-host summary that will not compile; "+
			"the output is archived without one", "runtime", runtime, "err", err)
		return nil
	}
	return p
}

// packageParser builds the installer parser for this occurrence's runtime, or nil. Fails soft for the
// same reason recapParser does: a bad pattern must not stop a run being archived.
func (a *Archiver) packageParser(runtime string) *model.PackageParser {
	if a.Packages == nil || runtime == "" {
		return nil
	}
	pattern, ok := a.Packages(runtime)
	if !ok || pattern == "" {
		return nil
	}
	p, err := model.NewPackageParser(pattern)
	if err != nil {
		a.Logger.Error("the runtime declares a resolvedPattern that will not compile; "+
			"the output is archived without a dependency list", "runtime", runtime, "err", err)
		return nil
	}
	return p
}

func (a *Archiver) setState(ctx context.Context, e archive.Execution,
	state archive.LogState, raw, stored int64, day string,
) error {
	if err := a.Archive.SetLogState(ctx, e.ID, state, raw, stored, day); err != nil {
		return err
	}
	return nil
}

// dayOf is the shard key: the UTC day the occurrence was created on.
//
// UTC and from CreatedAt, not from the capture time. A run that starts at 23:59 and is archived at
// 00:01 belongs to the day it ran, or the retention job would drop a shard while rows still
// pointed into it.
func dayOf(t time.Time) string { return t.UTC().Format("2006-01-02") }
