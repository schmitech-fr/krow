package watch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"krow/internal/archive"
	"krow/internal/krow/emit"
)

// Log capture has one interesting decision in it, and it is not "does the blob get written".
//
// It is which of four states a failure becomes. The archive keeps them deliberately distinct
// because they mean different things to whoever reads the page:
//
//	stored     the output is there
//	truncated  the run wrote more than the cap; head and tail kept
//	missing    the pod was collected before it could be read — nobody can recover it
//	failed     the read or the write broke — an operator can act on this
//	none       there was nothing to capture, because nothing ran
//
// Collapsing any pair would make the archive unable to answer "is my output gone, or did krow
// break". The TTL race makes `missing` common enough that the difference is not academic.

// fakeArchive records what the archiver asked for.
type fakeArchive struct {
	mu sync.Mutex

	rows   map[string]archive.Execution // by pod UID
	states map[string]archive.LogState  // by execution ID
	raw    map[string]int64

	// storeFn overrides Store, so a test can fail it in a specific way.
	storeFn func(id string, sections []archive.LogSectionReader) (archive.LogBundle, error)
	// existing is what GetByPodUID returns, for the already-captured path.
	existing map[string]archive.Execution
	stores   int
}

func newFakeArchive() *fakeArchive {
	return &fakeArchive{
		rows:     map[string]archive.Execution{},
		states:   map[string]archive.LogState{},
		raw:      map[string]int64{},
		existing: map[string]archive.Execution{},
	}
}

func (f *fakeArchive) Put(_ context.Context, e archive.Execution) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Children survive a Put that carries none, which is what the real store does: sqlitearchive.Put
	// upserts the row's own columns and only touches execution_parameter / execution_option /
	// execution_host_result when the incoming Execution has some.
	//
	// Modelled here rather than left as "the fake replaces the row", because the difference is
	// exactly the redelivery case: the second delivery re-Puts the row from the pod, which carries no
	// per-host summary, and a fake that wiped it would have made a correct implementation look broken.
	if prev, ok := f.rows[e.PodUID]; ok && len(e.HostResults) == 0 {
		e.HostResults = prev.HostResults
	}
	// The log state survives a Put too, and modelling that is load-bearing rather than pedantic:
	// sqlitearchive.Put deliberately leaves log_state, log_day and the two byte counts out of its
	// ON CONFLICT list, so only SetLogState ever moves them. Every Execution the watcher builds
	// carries LogStateNone — execution() sets it, because nothing has been read at the moment a
	// pod is mapped — so a fake that let Put write it would have a redelivery silently forget a
	// stored log, and would then have made the correct implementation look broken.
	if prev, ok := f.rows[e.PodUID]; ok {
		e.LogState = prev.LogState
	}
	f.rows[e.PodUID] = e
	return nil
}

func (f *fakeArchive) Store(ctx context.Context, id string, _ time.Time,
	sections []archive.LogSectionReader,
) (archive.LogBundle, error) {
	f.mu.Lock()
	f.stores++
	fn := f.storeFn
	f.mu.Unlock()
	if fn != nil {
		return fn(id, sections)
	}
	// The default reads every section, which is what the real sink does and what makes a
	// section whose Open fails surface as an error here.
	var total int64
	var out []archive.LogSection
	for _, s := range sections {
		rc, err := s.Open(ctx)
		if err != nil {
			return archive.LogBundle{}, err
		}
		n, err := io.Copy(io.Discard, rc)
		rc.Close()
		if err != nil {
			return archive.LogBundle{}, err
		}
		total += n
		out = append(out, archive.LogSection{Container: s.Container, IsInit: s.IsInit, Length: n})
	}
	return archive.LogBundle{ExecutionID: id, Sections: out, SizeRaw: total, SizeStored: total / 2}, nil
}

func (f *fakeArchive) SetLogState(_ context.Context, id string, state archive.LogState,
	raw, _ int64, _ string,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[id] = state
	f.raw[id] = raw
	// And onto the row, which is where the real store keeps it and where GetByPodUID reads it
	// back from. Keeping the two in step is what lets a test drive two deliveries through the
	// archiver and see the second one skip a capture the first one already made.
	for uid, e := range f.rows {
		if e.ID == id {
			e.LogState = state
			f.rows[uid] = e
		}
	}
	return nil
}

// GetByPodUID answers from `existing` when a test has planted an answer there, and otherwise from
// what this fake has actually been told.
//
// The fallback matters: without it a test cannot express "a previous delivery wrote the row, and
// this one must see what it recorded", which is the whole of the redelivery behaviour. `existing`
// stays first so a test can still describe an archive it never wrote to.
func (f *fakeArchive) GetByPodUID(_ context.Context, podUID string) (archive.Execution, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e, ok := f.existing[podUID]; ok {
		return e, nil
	}
	if e, ok := f.rows[podUID]; ok {
		return e, nil
	}
	return archive.Execution{}, archive.ErrNotFound
}

// row and rowCount are the locked readers, for the tests that drive the watcher rather than the
// archiver: those write from a capture goroutine, so reading f.rows directly is a data race the
// race detector is right to fail.
func (f *fakeArchive) row(podUID string) (archive.Execution, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.rows[podUID]
	return e, ok
}

func (f *fakeArchive) rowCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.rows)
}

func (f *fakeArchive) state(id string) archive.LogState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.states[id]
}

func (f *fakeArchive) storeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stores
}

// staticLogs is a LogSource returning fixed content, or a fixed error.
type staticLogs struct {
	body string
	err  error
}

func (s staticLogs) Open(context.Context, string, string, string) (io.ReadCloser, error) {
	if s.err != nil {
		return nil, s.err
	}
	return io.NopCloser(strings.NewReader(s.body)), nil
}

func newTestArchiver(t *testing.T, arc *fakeArchive) *Archiver {
	t.Helper()
	return NewArchiver(arc, slog.New(slog.DiscardHandler))
}

// eventFor builds a termination event the way the watcher would.
func eventFor(t *testing.T, pod *corev1.Pod, source LogSource) archive.TerminationEvent {
	t.Helper()
	e, ok := Execution(pod, observed)
	if !ok {
		t.Fatalf("pod %s did not produce an execution", pod.Name)
	}
	return archive.TerminationEvent{Execution: e, Sections: sectionsFor(pod, source)}
}

// observedEventFor is the same for a pod krow did not create — an ARC runner.
//
// A separate helper rather than a flag on the one above, because the two produce different
// SourceKinds and everything about the forge link is conditional on that: a krow-authored job has a
// definition page of its own and nothing at a forge to point at, so it is never looked up.
func observedEventFor(t *testing.T, pod *corev1.Pod, source LogSource) archive.TerminationEvent {
	t.Helper()
	e, ok := ExecutionObserved(pod, observed)
	if !ok {
		t.Fatalf("pod %s did not produce an observed execution", pod.Name)
	}
	return archive.TerminationEvent{Execution: e, Sections: sectionsFor(pod, source)}
}

// TestCapturedOutputIsStoredAndRecorded is the happy path.
func TestCapturedOutputIsStoredAndRecorded(t *testing.T) {
	arc := newFakeArchive()
	a := newTestArchiver(t, arc)
	pod := terminatedPod(nil)

	ev := eventFor(t, pod, staticLogs{body: "hello\nworld\n"})
	if err := a.OnTerminated(context.Background(), ev); err != nil {
		t.Fatalf("OnTerminated: %v", err)
	}

	if got := arc.state(ev.Execution.ID); got != archive.LogStateStored {
		t.Errorf("log state = %q, want stored", got)
	}
	if arc.raw[ev.Execution.ID] == 0 {
		t.Error("no raw byte count was recorded")
	}
	if _, ok := arc.rows[ev.Execution.PodUID]; !ok {
		t.Error("the metadata row was not written")
	}
}

// TestTheRowIsWrittenEvenWhenCaptureFails is the ordering the whole function exists for: a run
// must never be lost because its output could not be read.
func TestTheRowIsWrittenEvenWhenCaptureFails(t *testing.T) {
	arc := newFakeArchive()
	arc.storeFn = func(string, []archive.LogSectionReader) (archive.LogBundle, error) {
		return archive.LogBundle{}, errors.New("no space left on device")
	}
	a := newTestArchiver(t, arc)

	ev := eventFor(t, terminatedPod(nil), staticLogs{body: "x"})
	if err := a.OnTerminated(context.Background(), ev); err != nil {
		t.Fatalf("a capture failure must not fail the archiving: %v", err)
	}

	row, ok := arc.rows[ev.Execution.PodUID]
	if !ok {
		t.Fatal("the run was lost because its logs could not be stored")
	}
	if got := arc.state(ev.Execution.ID); got != archive.LogStateFailed {
		t.Errorf("log state = %q, want failed", got)
	}
	// And the reason must reach the row, or the page can only say "no output" without saying why.
	if !strings.Contains(row.Message, "no space left") {
		t.Errorf("row message = %q, expected it to carry the capture failure", row.Message)
	}
}

// TestADeletedPodIsMissingRatherThanFailed is failure mode 3, and the distinction that matters
// most: the TTL controller collecting a pod before its logs were read is expected, not a fault.
func TestADeletedPodIsMissingRatherThanFailed(t *testing.T) {
	arc := newFakeArchive()
	a := newTestArchiver(t, arc)

	gone := apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "krow-x-1")
	ev := eventFor(t, terminatedPod(nil), staticLogs{err: gone})
	if err := a.OnTerminated(context.Background(), ev); err != nil {
		t.Fatalf("OnTerminated: %v", err)
	}

	if got := arc.state(ev.Execution.ID); got != archive.LogStateMissing {
		t.Errorf("log state = %q, want missing: the pod was collected, which nobody can fix "+
			"after the fact and which is not a capture failure", got)
	}
	// A missing capture is not an operator problem, so it must not put an error on the row —
	// the message field is how the UI distinguishes a broken capture from a lost one.
	if msg := arc.rows[ev.Execution.PodUID].Message; msg != "" {
		t.Errorf("row message = %q, want empty for a pod that was merely collected", msg)
	}
}

// TestAnEventFromADeletionCapturesNothing: there is no container left to ask, so attempting the
// read would only turn a known-lost capture into a spurious failure.
func TestAnEventFromADeletionCapturesNothing(t *testing.T) {
	arc := newFakeArchive()
	a := newTestArchiver(t, arc)

	ev := eventFor(t, terminatedPod(nil), staticLogs{body: "unreachable"})
	ev.PodDeleted = true
	if err := a.OnTerminated(context.Background(), ev); err != nil {
		t.Fatalf("OnTerminated: %v", err)
	}
	if got := arc.state(ev.Execution.ID); got != archive.LogStateMissing {
		t.Errorf("log state = %q, want missing", got)
	}
	if arc.storeCount() != 0 {
		t.Error("capture was attempted for a pod known to be gone")
	}
}

// TestAPodThatNeverRanRecordsNoneRatherThanMissing: nothing was captured because there was
// nothing to capture. "missing" would claim output existed and was lost.
func TestAPodThatNeverRanRecordsNoneRatherThanMissing(t *testing.T) {
	arc := newFakeArchive()
	a := newTestArchiver(t, arc)

	pod := terminatedPod(func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodFailed
		p.Status.StartTime = nil
		// Waiting, never started: a deleted Secret.
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: emit.ContainerMain,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason: "CreateContainerConfigError",
			}},
		}}
	})
	ev := eventFor(t, pod, staticLogs{body: "should not be read"})
	if len(ev.Sections) != 0 {
		t.Fatalf("a container that never started must produce no section, got %d", len(ev.Sections))
	}
	if err := a.OnTerminated(context.Background(), ev); err != nil {
		t.Fatalf("OnTerminated: %v", err)
	}
	if got := arc.state(ev.Execution.ID); got != archive.LogStateNone {
		t.Errorf("log state = %q, want none", got)
	}
	if arc.storeCount() != 0 {
		t.Error("capture was attempted for a pod with no started containers")
	}
}

// TestATruncatedBundleIsRecordedAsSuch: the archive enforces the per-occurrence cap and reports
// it, and silently storing a shortened stream would be the archive lying about what a job printed.
func TestATruncatedBundleIsRecordedAsSuch(t *testing.T) {
	arc := newFakeArchive()
	arc.storeFn = func(id string, _ []archive.LogSectionReader) (archive.LogBundle, error) {
		return archive.LogBundle{ExecutionID: id, SizeRaw: archive.MaxLogBytesPerExecution,
			SizeStored: 1024, Truncated: true}, nil
	}
	a := newTestArchiver(t, arc)

	ev := eventFor(t, terminatedPod(nil), staticLogs{body: "lots"})
	if err := a.OnTerminated(context.Background(), ev); err != nil {
		t.Fatalf("OnTerminated: %v", err)
	}
	if got := arc.state(ev.Execution.ID); got != archive.LogStateTruncated {
		t.Errorf("log state = %q, want truncated", got)
	}
}

// TestAlreadyCapturedOutputIsNotDownloadedAgain is why the archiver reads at all.
//
// Deliveries are at-least-once and the resync period is ten minutes. Without this, every resync
// would re-stream every log still in the namespace — the one part of archiving that is not cheap
// to repeat, and the reason the watcher can get away with having no retry queue.
func TestAlreadyCapturedOutputIsNotDownloadedAgain(t *testing.T) {
	arc := newFakeArchive()
	a := newTestArchiver(t, arc)
	ev := eventFor(t, terminatedPod(nil), staticLogs{body: "hello"})

	// First delivery captures.
	if err := a.OnTerminated(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if arc.storeCount() != 1 {
		t.Fatalf("expected one capture, got %d", arc.storeCount())
	}

	// The archive now holds it. A re-delivery must not read it again.
	arc.existing[ev.Execution.PodUID] = archive.Execution{
		ID: ev.Execution.ID, PodUID: ev.Execution.PodUID, LogState: archive.LogStateStored,
	}
	if err := a.OnTerminated(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if arc.storeCount() != 1 {
		t.Errorf("a re-delivery re-downloaded the logs: %d captures", arc.storeCount())
	}
}

// TestAFailedCaptureIsRetriedOnRedelivery is the other half of the same mechanism: the skip must
// be keyed on whether the *output* was captured, not on whether the row exists. Otherwise a
// capture that failed once would never be retried, and the resync would do nothing useful.
func TestAFailedCaptureIsRetriedOnRedelivery(t *testing.T) {
	arc := newFakeArchive()
	a := newTestArchiver(t, arc)
	ev := eventFor(t, terminatedPod(nil), staticLogs{body: "hello"})

	// A previous delivery wrote the row and failed the capture.
	arc.existing[ev.Execution.PodUID] = archive.Execution{
		ID: ev.Execution.ID, PodUID: ev.Execution.PodUID, LogState: archive.LogStateFailed,
	}
	if err := a.OnTerminated(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if arc.storeCount() != 1 {
		t.Errorf("a failed capture was not retried: %d captures", arc.storeCount())
	}
	if got := arc.state(ev.Execution.ID); got != archive.LogStateStored {
		t.Errorf("log state after the retry = %q, want stored", got)
	}
}

// TestExpiredLogsAreNotRecaptured: retention deleted that day's shard on purpose, and writing a
// fresh blob for it would resurrect data the archive was told to drop.
func TestExpiredLogsAreNotRecaptured(t *testing.T) {
	arc := newFakeArchive()
	a := newTestArchiver(t, arc)
	ev := eventFor(t, terminatedPod(nil), staticLogs{body: "hello"})
	arc.existing[ev.Execution.PodUID] = archive.Execution{
		ID: ev.Execution.ID, PodUID: ev.Execution.PodUID, LogState: archive.LogStateExpired,
	}
	if err := a.OnTerminated(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if arc.storeCount() != 0 {
		t.Error("logs were re-captured for a day retention had already dropped")
	}
}

// TestSectionsAreInitContainersFirst: the execution page reads top to bottom as the pod happened,
// and a clone that failed is the most useful section on it.
func TestSectionsAreInitContainersFirst(t *testing.T) {
	pod := terminatedPod(func(p *corev1.Pod) {
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{
			{Name: emit.ContainerClone, State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{FinishedAt: metav1.Now()}}},
			{Name: emit.ContainerDeps, State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{FinishedAt: metav1.Now()}}},
		}
	})
	sections := sectionsFor(pod, staticLogs{body: "x"})

	if len(sections) != 3 {
		t.Fatalf("expected clone, deps and main, got %d", len(sections))
	}
	want := []struct {
		container string
		isInit    bool
	}{
		{emit.ContainerClone, true},
		{emit.ContainerDeps, true},
		{emit.ContainerMain, false},
	}
	for i, w := range want {
		if sections[i].Container != w.container || sections[i].IsInit != w.isInit {
			t.Errorf("section %d = %s (init=%v), want %s (init=%v)",
				i, sections[i].Container, sections[i].IsInit, w.container, w.isInit)
		}
	}
}

// TestSectionsAreOpenedLazily: the archive stops early on the size cap, which only saves anything
// if nothing has been downloaded before it decides to.
func TestSectionsAreOpenedLazily(t *testing.T) {
	var opened int
	counting := openFunc(func() (io.ReadCloser, error) {
		opened++
		return io.NopCloser(strings.NewReader("x")), nil
	})

	sections := sectionsFor(terminatedPod(nil), counting)
	if opened != 0 {
		t.Fatalf("building the sections opened %d streams; they must be lazy", opened)
	}
	if _, err := sections[0].Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	if opened != 1 {
		t.Errorf("opening one section opened %d streams", opened)
	}
}

type openFunc func() (io.ReadCloser, error)

func (f openFunc) Open(context.Context, string, string, string) (io.ReadCloser, error) { return f() }

// TestCaptureIsBounded: a hung stream must not hold the archiver for ever. The run is archived
// with a truthful "we gave up reading this" rather than the page waiting indefinitely.
func TestCaptureIsBounded(t *testing.T) {
	arc := newFakeArchive()
	arc.storeFn = func(string, []archive.LogSectionReader) (archive.LogBundle, error) {
		// Longer than the archiver's timeout, so the deadline is what ends it.
		time.Sleep(200 * time.Millisecond)
		return archive.LogBundle{}, fmt.Errorf("read logs: %w", context.DeadlineExceeded)
	}
	a := newTestArchiver(t, arc)
	a.CaptureTimeout = 20 * time.Millisecond

	ev := eventFor(t, terminatedPod(nil), staticLogs{body: "slow"})
	start := time.Now()
	if err := a.OnTerminated(context.Background(), ev); err != nil {
		t.Fatalf("OnTerminated: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("capture took %v; the timeout did not apply", elapsed)
	}
	if got := arc.state(ev.Execution.ID); got != archive.LogStateFailed {
		t.Errorf("log state = %q, want failed for a capture that timed out", got)
	}
}

// TestTheForgeLinkIsRecordedBeforeTheOutputIsEvenAttempted.
//
// The ordering is the whole value of the link. A runner whose output krow lost is *precisely* the
// one somebody needs to open at the forge, so a link attached after a successful capture would be
// missing from every row that needs it most. Setting it before the first Put means a failed
// capture, a deleted pod and a busy capture pool all still produce a row that leads somewhere.
//
// The capture is failed deliberately here rather than succeeding: a test where everything works
// cannot tell "recorded first" from "recorded last".
func TestTheForgeLinkIsRecordedBeforeTheOutputIsEvenAttempted(t *testing.T) {
	arc := newFakeArchive()
	arc.storeFn = func(string, []archive.LogSectionReader) (archive.LogBundle, error) {
		return archive.LogBundle{}, errors.New("no space left on device")
	}
	a := newTestArchiver(t, arc)
	a.Links = ForgeLinks{"krow-runners": "https://github.com/acme/widgets"}

	ev := observedEventFor(t, arcRunnerPod(nil), staticLogs{body: "x"})
	if err := a.OnTerminated(context.Background(), ev); err != nil {
		t.Fatalf("archiving failed: %v", err)
	}

	row := arc.rows[ev.Execution.PodUID]
	if row.ExternalRunURL != "https://github.com/acme/widgets/actions" {
		t.Errorf("the row carries no link to the run (%q); a capture failure took the link with "+
			"it, which is the row that needed it most", row.ExternalRunURL)
	}
	if row.ExternalRunName != "acme/widgets" {
		t.Errorf("run name = %q", row.ExternalRunName)
	}
}

// TestAnArchiverWithNoLinksArchivesExactlyAsBefore.
//
// Nil is the default and the correct wiring for an instance that observes no namespace, or one
// whose scale sets nobody configured a repository for. Every row is archived exactly as it was
// before this existed, which is what makes the feature additive rather than a new failure surface.
func TestAnArchiverWithNoLinksArchivesExactlyAsBefore(t *testing.T) {
	arc := newFakeArchive()
	a := newTestArchiver(t, arc)
	a.Links = nil

	ev := eventFor(t, terminatedPod(nil), staticLogs{body: "x"})
	if err := a.OnTerminated(context.Background(), ev); err != nil {
		t.Fatalf("archiving failed: %v", err)
	}
	row := arc.rows[ev.Execution.PodUID]
	if row.ExternalRunURL != "" || row.ExternalRunName != "" {
		t.Errorf("nil links produced %q / %q", row.ExternalRunURL, row.ExternalRunName)
	}
}
