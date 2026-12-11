// Package demo seeds the archive with plausible fake data.
//
// It exists so the product can be started and its UI exercised with no cluster at
// all: no k3s, no kubeconfig, no API server. Everything it writes goes through the
// real Store and the real archive — the same inserts, the same schema, the same
// zstd log blobs — so what the UI renders is real data that happens to describe runs
// that never occurred.
//
// It is a development aid and refuses to run against a non-empty archive, so it can
// never scribble over a real one.
package demo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/emit"
	"krow/internal/krow/model"
	"krow/internal/krow/store"
	"krow/internal/ulid"
)

// Archive is the subset of the archive the seeder writes through.
type Archive interface {
	Put(ctx context.Context, e archive.Execution) error
	List(ctx context.Context, q archive.ExecutionQuery) (archive.ExecutionPage, error)
	Store(ctx context.Context, executionID string, createdAt time.Time, sections []archive.LogSectionReader) (archive.LogBundle, error)
	SetLogState(ctx context.Context, id string, state archive.LogState, raw, stored int64, day string) error
}

// ErrNotEmpty is returned when the archive already holds data.
var ErrNotEmpty = errors.New("demo: archive is not empty, refusing to seed")

// Seed writes the library, the fake definitions and their execution history.
//
// days controls how far back the history goes. The generator is seeded from a fixed
// value, so the same call produces the same history — a demo whose numbers move
// every restart is one nobody can screenshot or write a test against.
//
// The Secrets the seeded credentials point at are NOT written here: that needs a cluster,
// and this function must work without one. See SeedClusterSecrets, called separately by the
// composition root when there is somewhere to write them.
//
// organisation owns everything seeded — the default organisation, passed in rather than looked up so
// this package keeps knowing nothing about identity. It was empty until 2026-08-03, and that was the
// demo teaching the wrong thing twice over: no scope admits "", so signing in as anybody but an
// administrator showed an empty product, and the Library screens warned about unassigned entries that
// a real install could no longer create.
func Seed(ctx context.Context, defs *store.Store, arc Archive, days int, organisation string) error {
	existing, err := defs.List(ctx, "",
		// The seeder runs before any request exists and is the instance bootstrapping itself, so
		// there is no principal and nothing to scope against.
		model.AllOrganisations())
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		return fmt.Errorf("%d definitions already present: %w", len(existing), ErrNotEmpty)
	}

	rng := rand.New(rand.NewPCG(0x6b72756e, 0x64656d6f)) // "krow", "demo"
	now := time.Now().UTC().Truncate(time.Minute)

	// The library first, and not merely for tidiness: a definition may only reference a
	// credential registered in the library, so seeding the definitions against an empty
	// library would produce ten jobs that cannot be opened in the editor and saved again.
	// See library.go.
	if err := seedLibrary(ctx, defs, organisation); err != nil {
		return err
	}

	for _, blueprint := range blueprints() {
		// Stamped here rather than in every blueprint: the owner is not a property of the fake job, it
		// is where this install puts things, and eleven literals to keep in step is eleven chances for
		// one of them to be missed.
		blueprint.definition.Organisation = organisation
		created, err := defs.Create(ctx, blueprint.definition)
		if err != nil {
			return fmt.Errorf("seed definition %s: %w", blueprint.definition.Name, err)
		}
		if err := seedHistory(ctx, arc, created, blueprint, rng, now, days); err != nil {
			return err
		}
	}
	return nil
}

// ServiceAccounts is every account a seeded template runs under, for the demo's allow-list.
//
// Read from the blueprints rather than listed beside them, so a blueprint added with an account of its
// own cannot seed a template that the form then refuses to save.
func ServiceAccounts() []string {
	var out []string
	for _, b := range blueprints() {
		if sa := b.definition.Spec.ServiceAccountName; sa != "" && !slices.Contains(out, sa) {
			out = append(out, sa)
		}
	}
	return out
}

type blueprint struct {
	definition model.Definition
	// everyHours drives how many occurrences the history contains. Zero means none
	// at all — the "never run" case, which the list page has to render without
	// dividing by zero on the success rate.
	everyHours int
	// failureRate is the share of occurrences that fail, so the UI has something to
	// colour red without every definition looking broken.
	failureRate float64
	// logLines is the shape of the fake output.
	logLines func(seq int, failed bool) []string
	image    string
	digest   string
}

// outcome is one archived occurrence's shape.
//
// It exists because "succeeded or failed" is a small fraction of what the archive
// can record, and every other state is one the UI has to render distinctly. A run
// that succeeded but whose logs were collected before capture is not a failure; a
// run whose logs aged out of retention is not the same as one whose capture failed;
// a pod that never started has no exit code at all rather than exit 0. Conflating
// any of those is how an archive starts lying about itself, so the demo produces
// each one and the screens get exercised on it.
type outcome struct {
	phase           archive.Phase
	logState        archive.LogState
	reason, message string
	exitCode        *int32
	// attempts > 1 emits one row per attempt, sharing the Job and differing in pod
	// UID: backoffLimit retries are fresh pods, and the archive records each.
	attempts int
	// neverStarted means no container ever ran: no logs, no exit code, and no image
	// digest, because nothing was pulled.
	neverStarted bool
	// runaway makes the output large enough to hit the per-occurrence cap.
	runaway bool
	// manual marks a scheduled definition someone launched by hand.
	manual bool
	// cloneFailed fails the run in its first step: the clone exits 128, and the dependency install
	// and the code never start. The pipeline view's skipped tiles come from here.
	cloneFailed bool
}

// planOutcome decides what an occurrence looks like.
//
// The special cases are keyed on position rather than sampled, so the demo is
// reproducible and every one of them is actually present: a 1-in-200 outcome
// sampled randomly is an outcome that is missing from most seeds, which defeats the
// purpose of seeding it at all. age is 1 for the most recent occurrence.
func planOutcome(bp blueprint, d model.Definition, rng *rand.Rand, age, total int) outcome {
	o := outcome{phase: archive.PhaseSucceeded, logState: archive.LogStateStored, exitCode: new(int32(0))}
	fail := func(code int32, reason, msg string) outcome {
		o.phase, o.exitCode, o.reason, o.message = archive.PhaseFailed, new(code), reason, msg
		return o
	}
	retries := int32(0)
	if d.Spec.Execution.BackoffLimit != nil {
		retries = *d.Spec.Execution.BackoffLimit
	}

	switch {
	// Beyond retention: the day's shard file was deleted wholesale. The row
	// survives, its output does not, and the UI must say which.
	case total > 20 && age > (total*4)/5:
		o.logState = archive.LogStateExpired

	// Someone pressed Run now on a scheduled job. Same definition, different
	// trigger — worth showing because it is the one case where the two
	// availability regimes touch the same object.
	case age == 2 && d.Spec.Schedule != nil:
		o.manual = true

	// A runaway loop. Head and tail are kept, the middle is dropped, and the
	// bundle is marked truncated rather than silently shortened.
	case age == 3 && total > 6:
		o.runaway = true
		o.logState = archive.LogStateTruncated

	// The latest play failed on two hosts — one unreachable, one failing a task — so the pipeline
	// view's task tiles open on the case they exist for. Keyed on the runtime because only a runtime
	// that prints tasks has task tiles; this is the demo's data, not the product's logic.
	case age == 1 && d.Spec.Runtime.Ref == "ansible-2.21":
		return fail(2, "Error", "container main exited with code 2")

	// The clone failed — a revoked deploy key, a deleted branch. Nothing after it starts: Kubernetes
	// runs init containers in order and stops at the first failure, so the history has a run whose
	// later steps were skipped rather than failed.
	case age == 4 && total > 6 && d.Spec.Code.Kind == model.CodeSourceGit:
		o = fail(128, "Error", "container git-clone exited with code 128")
		o.cloneFailed = true
		return o

	// The TTL race (failure mode 3): the pod was collected before the watcher
	// could stream its output. A success with no logs, which is neither a
	// success the UI can show output for nor a failure.
	case age == 5 && total > 8:
		o.logState = archive.LogStateMissing

	// The wall-clock kill switch fired. Enforced by the Job controller, not by
	// krow — which has no timer.
	case age == 7 && total > 10 && d.Spec.Execution.ActiveDeadlineSeconds != nil:
		return fail(137, "DeadlineExceeded", "Job was active longer than specified deadline")

	// A referenced Secret was deleted (failure mode 6). The pod never leaves
	// Pending, so it never terminates — which is exactly why the watcher also
	// observes Jobs, and why this row exists at all.
	case age == 9 && total > 12 && len(d.Spec.SecretRefs) > 0:
		o.neverStarted = true
		o.phase = archive.PhaseFailed
		o.exitCode = nil
		o.logState = archive.LogStateNone
		o.reason = "CreateContainerConfigError"
		o.message = fmt.Sprintf("secret %q not found", d.Spec.SecretRefs[0].SecretName)
		return o

	// The node went away mid-run. Neither succeeded nor failed: nobody knows.
	case age == 11 && total > 14:
		o.phase = archive.PhaseUnknown
		o.exitCode = nil
		o.logState = archive.LogStateMissing
		o.reason = "NodeLost"
		o.message = "Pod was terminated in response to imminent node shutdown"
		return o

	// The archive volume filled (failure mode 9). Metadata inserts continue
	// because they are tiny; log capture is what degrades.
	case age == 13 && total > 16:
		o.logState = archive.LogStateFailed
		o.message = "no space left on device while writing the log shard"

	case rng.Float64() < bp.failureRate:
		o = fail(1, "Error", "container main exited with code 1")
		// Each retry is a fresh pod and gets its own row. This is why the archive
		// keys on pod UID rather than Job: with backoffLimit 3, one failed
		// occurrence is four rows, and collapsing them would hide the retries.
		if retries > 0 {
			o.attempts = int(retries) + 1
		}
	}
	return o
}

func seedHistory(ctx context.Context, arc Archive, d model.Definition, bp blueprint, rng *rand.Rand, now time.Time, days int) error {
	if bp.everyHours == 0 {
		return nil // never run, on purpose
	}
	occurrences := (days * 24) / bp.everyHours
	for i := occurrences; i > 0; i-- {
		start := now.Add(-time.Duration(i*bp.everyHours) * time.Hour).
			Add(time.Duration(rng.IntN(120)-60) * time.Second)
		o := planOutcome(bp, d, rng, i, occurrences)

		attempts := max(o.attempts, 1)
		jobName := fmt.Sprintf("krow-%s-%d", d.Name, start.Unix()/60)
		jobUID := ulid.New(start)

		for attempt := range attempts {
			// Retries are spaced by the Job controller's exponential backoff: 10s,
			// 20s, 40s. Showing them at the same instant would make the history
			// unreadable and misrepresent how long a retried failure actually takes.
			attemptStart := start.Add(time.Duration(attempt*attempt*10+attempt*10) * time.Second)
			if err := seedOccurrence(ctx, arc, d, bp, rng, o, occurrences-i,
				attemptStart, jobName, jobUID, attempt, attempts); err != nil {
				return err
			}
		}
	}
	return nil
}

// seedOccurrence writes one pod's row plus its logs.
//
// One row per pod, not per Job: that is the archive's key, and it is what makes a
// retried failure four visible attempts rather than one summarised outcome.
func seedOccurrence(ctx context.Context, arc Archive, d model.Definition, bp blueprint,
	rng *rand.Rand, o outcome, seq int, start time.Time,
	jobName, jobUID string, attempt, attempts int,
) error {
	duration := time.Duration(20+rng.IntN(600)) * time.Second
	if o.neverStarted {
		// Nothing ran, so nothing took time. The pod sat in Pending until the Job
		// controller gave up.
		duration = 0
	}
	finished := start.Add(duration)
	id := ulid.New(start)

	// Only the final attempt carries the occurrence's outcome; the ones before it
	// failed, which is why there was another attempt.
	final := attempt == attempts-1
	phase, exitCode, reason, message := o.phase, o.exitCode, o.reason, o.message
	if !final {
		phase, exitCode = archive.PhaseFailed, new(int32(1))
		reason, message = "Error", "container main exited with code 1"
	}

	e := archive.Execution{
		ID:               id,
		SourceKind:       archive.SourceKindDefinition,
		SourceKey:        d.UID,
		SourceName:       d.Name,
		SourceGeneration: d.Generation,
		Namespace:        d.Namespace,
		WorkloadKind:     "CronJob",
		WorkloadName:     "krow-" + d.Name,
		JobName:          jobName,
		JobUID:           jobUID,
		PodName:          fmt.Sprintf("%s-%s", jobName, suffix(rng)),
		PodUID:           ulid.New(start),
		NodeName:         fmt.Sprintf("node-%d", 1+rng.IntN(3)),
		Trigger:          archive.TriggerScheduled,
		ScheduledFor:     new(start.Truncate(time.Minute)),
		CreatedAt:        start,
		StartedAt:        new(start.Add(3 * time.Second)),
		FinishedAt:       new(finished),
		DurationMS:       duration.Milliseconds(),
		ImageRequested:   bp.image + "@" + bp.digest,
		ImageDigest:      bp.digest,
		SpecHash:         mustHash(d.Spec),
		RestartCount:     int32(attempt),
		Phase:            phase,
		ExitCode:         exitCode,
		Reason:           reason,
		Message:          message,
		LogState:         archive.LogStateNone,
		ArchivedAt:       finished.Add(2 * time.Second),
	}
	if phase == archive.PhaseFailed && !o.neverStarted {
		e.FailedContainer = emit.ContainerMain
	}
	if final && o.cloneFailed {
		e.FailedContainer = emit.ContainerClone
	}
	e.Steps = seedSteps(d, o, final, e)
	// A definition with no schedule emits a Job directly, so there is no CronJob to
	// point at and the trigger is manual by construction. A scheduled definition can
	// also be launched by hand, which is the o.manual case.
	if d.Spec.Schedule == nil || o.manual {
		e.WorkloadKind = "Job"
		e.Trigger = archive.TriggerManual
		e.ScheduledFor = nil
	}
	if o.neverStarted {
		// Nothing was pulled and nothing started, so recording a digest or a start
		// time would be a fabrication — and the execution page would imply the image
		// was fine when the pull never happened.
		e.StartedAt = nil
		e.ImageDigest = ""
		e.NodeName = ""
	}
	for _, p := range d.Spec.Parameters {
		e.Parameters = append(e.Parameters, archive.ExecutionParameter{
			Name: p.Name, Value: paramValue(p, seq),
		})
	}

	if err := arc.Put(ctx, e); err != nil {
		return fmt.Errorf("seed execution %s of %s: %w", id, d.Name, err)
	}

	// The states where there is nothing to store: the bytes were never captured, or
	// were captured and then deleted. Both are recorded on the row, not inferred
	// from an empty log blob — "no logs" and "logs we lost" are different facts.
	switch o.logState {
	case archive.LogStateMissing, archive.LogStateExpired,
		archive.LogStateFailed, archive.LogStateNone:
		day := ""
		if o.logState == archive.LogStateExpired {
			// Expired keeps the day: the UI can say which shard went, and the row
			// still points at a date rather than at nothing.
			day = dayOf(start)
		}
		if err := arc.SetLogState(ctx, id, o.logState, 0, 0, day); err != nil {
			return fmt.Errorf("seed %s log state for %s: %w", o.logState, id, err)
		}
		return nil
	}

	failed := phase == archive.PhaseFailed
	// In the order the emitted pod runs them — the clone, then the install, then the code — which is
	// the order the watcher archives them in and the pipeline view draws them. A clone that failed is
	// the only section: nothing after it started.
	var sections []archive.LogSectionReader
	if final && o.cloneFailed {
		sections = append(sections, section(emit.ContainerClone, true, gitFailedLog(d.Spec.Code.Git)))
	} else {
		if d.Spec.Code.Kind == model.CodeSourceGit {
			sections = append(sections, section(emit.ContainerClone, true, gitLog(d.Spec.Code.Git)))
		}
		if d.Spec.Dependencies.Manager != model.DependencyManagerNone {
			sections = append(sections, section(emit.ContainerDeps, true,
				depsLog(d.Spec.Dependencies.Manager, d.Spec.Dependencies.Requirements)))
		}
		body := bp.logLines(seq, failed)
		if o.runaway {
			body = runawayLog(body, seq)
		}
		sections = append(sections, section(emit.ContainerMain, false, body))
	}

	bundle, err := arc.Store(ctx, id, start, sections)
	if err != nil {
		return fmt.Errorf("seed logs for execution %s: %w", id, err)
	}
	if err := arc.SetLogState(ctx, id, o.logState,
		bundle.SizeRaw, bundle.SizeStored, dayOf(start)); err != nil {
		return fmt.Errorf("seed log state for execution %s: %w", id, err)
	}
	return nil
}

// paramValue varies the recorded values across occurrences, because a history where
// every run used the identical inputs makes the "parameters used" panel look like
// decoration rather than a record.
func paramValue(p model.ParameterSpec, seq int) string {
	switch p.Type {
	case model.ParameterTypeChoice:
		if len(p.Options) > 0 {
			return p.Options[seq%len(p.Options)]
		}
	case model.ParameterTypeBool:
		if seq%7 == 0 {
			return "true"
		}
		return "false"
	}
	if p.Default != "" {
		return p.Default
	}
	// A required parameter has no default by construction, so a run must have been
	// given one — this is what the launch prompt collected.
	return fmt.Sprintf("2026-07-%02d", 1+seq%28)
}

func section(container string, isInit bool, lines []string) archive.LogSectionReader {
	body := strings.Join(lines, "\n") + "\n"
	return archive.LogSectionReader{
		Container: container,
		IsInit:    isInit,
		Open: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(body)), nil
		},
	}
}

// depsLog imitates the init container's output, per manager, because the three do
// not look alike and a demo where they do teaches nothing about reading them.
func depsLog(manager model.DependencyManager, requirements []string) []string {
	switch manager {
	case model.DependencyManagerNpm:
		out := []string{"npm warn config omit Use `--omit=dev` instead."}
		for _, r := range requirements {
			out = append(out, "added 1 package for "+r)
		}
		return append(out, fmt.Sprintf("added %d packages in 4s", len(requirements)))
	case model.DependencyManagerGo:
		out := []string{}
		for _, r := range requirements {
			out = append(out, "# get "+r, "# get "+r+": 200 OK")
		}
		return append(out, "go: downloading complete")
	default:
		out := []string{"Collecting dependencies into /deps"}
		for _, r := range requirements {
			out = append(out, "  Downloading "+r)
		}
		return append(out, fmt.Sprintf("Successfully installed %d package(s)", len(requirements)))
	}
}

// gitLog imitates the clone init container. It exists mostly so the execution page
// shows more than one init section for a git definition — the pinned revision is
// the thing worth seeing in the output, since it is what makes the run reproducible.
func gitLog(g *model.GitSource) []string {
	if g == nil {
		return nil
	}
	short := g.Revision
	if len(short) > 7 {
		short = short[:7]
	}
	out := []string{
		"Cloning into '/krow/code'...",
		fmt.Sprintf("remote: Enumerating objects: %d, done.", 400+len(g.URL)),
	}
	if g.CredentialsSecret != "" {
		// The value never passes through krow: the kubelet mounts it and git reads
		// the file. This line is the visible evidence of that.
		out = append(out, "using credentials mounted from secret "+g.CredentialsSecret)
	}
	return append(out,
		fmt.Sprintf("HEAD is now at %s (detached)", short),
		"checked out "+g.Revision)
}

// gitFailedLog is a clone that could not authenticate: what git prints when a deploy key was revoked.
func gitFailedLog(g *model.GitSource) []string {
	url := ""
	if g != nil {
		url = g.URL
	}
	return []string{
		"Cloning into '/krow/code'...",
		"ERROR: Permission to " + url + " denied to deploy key",
		"fatal: Could not read from remote repository.",
		"",
		"Please make sure you have the correct access rights",
		"and the repository exists.",
	}
}

// seedSteps is what each container of the pod did, in the order the emitted pod runs them: what the
// real watcher reads from the container statuses (watch.Steps), written here from the outcome the
// seeder chose. The times divide the run between the steps; the arithmetic only has to be plausible.
func seedSteps(d model.Definition, o outcome, final bool, e archive.Execution) []archive.Step {
	var steps []archive.Step
	if d.Spec.Code.Kind == model.CodeSourceGit {
		steps = append(steps, archive.Step{Container: emit.ContainerClone, IsInit: true})
	}
	if d.Spec.Dependencies.Manager != model.DependencyManagerNone {
		steps = append(steps, archive.Step{Container: emit.ContainerDeps, IsInit: true})
	}
	steps = append(steps, archive.Step{Container: emit.ContainerMain})

	if o.neverStarted {
		// The kubelet could not create the first container, so nothing ran at all: no times, no exit
		// codes, and the steps behind it skipped.
		steps[0].State, steps[0].Reason = archive.StepFailed, e.Reason
		for i := 1; i < len(steps); i++ {
			steps[i].State = archive.StepSkipped
		}
		return steps
	}

	at := e.CreatedAt.Add(3 * time.Second)
	if e.StartedAt != nil {
		at = *e.StartedAt
	}
	end := at
	if e.FinishedAt != nil {
		end = *e.FinishedAt
	}
	zero := int32(0)
	for i := range steps {
		st := &steps[i]
		span := 4 * time.Second
		switch st.Container {
		case emit.ContainerDeps:
			span = 14 * time.Second
		case emit.ContainerMain:
			span = max(end.Sub(at), time.Second)
		}
		from, to := at, at.Add(span)
		st.StartedAt, st.FinishedAt = &from, &to
		st.State, st.ExitCode, st.Reason = archive.StepSucceeded, &zero, "Completed"
		at = to
	}

	failAt := -1
	switch {
	case final && o.cloneFailed:
		failAt = 0
	case e.Phase == archive.PhaseFailed || e.Phase == archive.PhaseUnknown:
		failAt = len(steps) - 1
	}
	if failAt < 0 {
		return steps
	}
	st := &steps[failAt]
	st.State, st.ExitCode, st.Reason = archive.StepFailed, e.ExitCode, e.Reason
	if failAt == 0 && len(steps) > 1 {
		end := st.StartedAt.Add(2 * time.Second)
		st.FinishedAt = &end
	}
	if e.ExitCode == nil {
		// Lost with its node: no container status survived to say how it ended.
		st.FinishedAt = nil
	}
	for i := failAt + 1; i < len(steps); i++ {
		steps[i] = archive.Step{Container: steps[i].Container, IsInit: steps[i].IsInit, State: archive.StepSkipped}
	}
	return steps
}

// runawayLog pads the output past the per-occurrence cap, so the archive has a
// genuinely truncated bundle to show rather than a flag set by hand.
func runawayLog(body []string, seq int) []string {
	out := make([]string, 0, len(body)+2000)
	out = append(out, body[0])
	for i := range 2000 {
		out = append(out, fmt.Sprintf(
			"retrying batch %d/%d: upstream returned 429, backing off %dms",
			i, 2000, 50+(i*seq)%450))
	}
	return append(out, body[len(body)-1])
}

func dayOf(t time.Time) string { return t.UTC().Format("2006-01-02") }

func suffix(rng *rand.Rand) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 5)
	for i := range b {
		b[i] = alphabet[rng.IntN(len(alphabet))]
	}
	return string(b)
}

func mustHash(spec model.DefinitionSpec) string {
	h, err := model.SpecHash(spec)
	if err != nil {
		return ""
	}
	return h
}
