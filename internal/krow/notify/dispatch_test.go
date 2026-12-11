package notify

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"krow/internal/archive"
	"krow/internal/krow/model"
	"krow/internal/krow/store"
)

// Tests for the dispatcher, which closes audit finding TEST-5.
//
// It had none, and it is the component with the most ways to be quietly wrong: every path it takes ends
// in either a message somebody receives or a decision recorded so the next resync does not take the path
// again. Both are invisible from the outside — a duplicate notification looks like two runs, and a
// missing one looks like a run that did not fail.
//
// The Notifier is real rather than stubbed, against an httptest server. It is a concrete type and not an
// interface, and that is worth keeping: the send path is where the URL redaction lives, so a stub would
// have tested the dispatcher's control flow while skipping the part that must not leak a webhook URL.

// ledger records decisions and controls whether a delivery is still open.
type ledger struct {
	open     bool
	claimErr error
	recorded []record
	recErr   error
}

type record struct {
	execution string
	target    string
	state     store.NotifyState
	cause     string
}

func (l *ledger) Claim(_ context.Context, _ string) (bool, error) { return l.open, l.claimErr }

func (l *ledger) RecordNotification(_ context.Context, id, target string, state store.NotifyState, cause string) error {
	l.recorded = append(l.recorded, record{id, target, state, cause})
	return l.recErr
}

func (l *ledger) last() record {
	if len(l.recorded) == 0 {
		return record{}
	}
	return l.recorded[len(l.recorded)-1]
}

type policy struct {
	spec model.NotifySpec
	err  error
}

func (p policy) NotifyPolicyOf(_ context.Context, _ string) (model.NotifySpec, error) {
	return p.spec, p.err
}

// history returns the previous run's phase, which is what on-change compares against.
type history struct {
	previous archive.Phase
	err      error
}

func (h history) List(_ context.Context, _ archive.ExecutionQuery) (archive.ExecutionPage, error) {
	if h.err != nil {
		return archive.ExecutionPage{}, h.err
	}
	if h.previous == "" {
		return archive.ExecutionPage{}, nil
	}
	return archive.ExecutionPage{Items: []archive.Execution{{Phase: h.previous}}}, nil
}

// fixture builds a dispatcher whose target points at a recording server.
func fixture(t *testing.T, spec model.NotifySpec, open bool, previous archive.Phase) (*Dispatcher, *ledger, *int32) {
	t.Helper()
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	l := &ledger{open: open}
	d := &Dispatcher{
		Notifier: New([]Target{{Name: "ops", URL: srv.URL}}),
		Policies: policy{spec: spec},
		Ledger:   l,
		History:  history{previous: previous},
		Logger:   slog.New(slog.DiscardHandler),
	}
	return d, l, &hits
}

func failed(id string) archive.Execution {
	return archive.Execution{
		ID: id, SourceKind: archive.SourceKindDefinition, SourceKey: "def-1",
		SourceName: "nightly-report", Phase: archive.PhaseFailed,
	}
}

// TestAFailureIsSentAndRecordedSent is the happy path, asserted on both halves: the message went out
// *and* the decision was written down. Recording is what stops the next resync from sending it again.
func TestAFailureIsSentAndRecordedSent(t *testing.T) {
	d, l, hits := fixture(t, model.NotifySpec{When: model.NotifyOnFailure, Target: "ops"}, true, "")

	d.Report(context.Background(), failed("exec-1"))

	if *hits != 1 {
		t.Errorf("hits = %d, want 1", *hits)
	}
	if got := l.last(); got.state != store.NotifySent || got.target != "ops" {
		t.Errorf("recorded %+v, want a sent record for ops", got)
	}
}

// TestAClaimedDeliveryIsNotRepeated is the idempotency, and the most valuable test here.
//
// The informer resyncs and delivery is at-least-once, so Report runs again for the same execution
// routinely. Claim returning false means somebody already decided; taking the path anyway would send a
// second message for one run — and a duplicate notification reads as two failures, which is worse than
// a missing one because it invents an incident.
func TestAClaimedDeliveryIsNotRepeated(t *testing.T) {
	d, l, hits := fixture(t, model.NotifySpec{When: model.NotifyAlways, Target: "ops"}, false, "")

	d.Report(context.Background(), failed("exec-1"))

	if *hits != 0 {
		t.Errorf("a closed delivery sent %d messages", *hits)
	}
	if len(l.recorded) != 0 {
		t.Errorf("a closed delivery recorded %+v; the first decision stands", l.recorded)
	}
}

// TestAnUnreadableLedgerSendsNothing: without knowing whether a message already went out, the safe
// answer is silence. Sending would risk a duplicate, and a duplicate invents an incident.
func TestAnUnreadableLedgerSendsNothing(t *testing.T) {
	d, l, hits := fixture(t, model.NotifySpec{When: model.NotifyAlways, Target: "ops"}, true, "")
	d.Ledger = &ledger{claimErr: errors.New("database is locked")}

	d.Report(context.Background(), failed("exec-1"))

	if *hits != 0 {
		t.Errorf("sent %d messages without being able to read the ledger", *hits)
	}
	_ = l
}

// TestADisabledPolicyIsRecordedRatherThanLeftAbsent: "never" is a decision, and recording it is what
// stops it being re-made on every resync for the rest of the pod's life in the namespace.
func TestADisabledPolicyIsRecordedRatherThanLeftAbsent(t *testing.T) {
	d, l, hits := fixture(t, model.NotifySpec{When: model.NotifyNever}, true, "")

	d.Report(context.Background(), failed("exec-1"))

	if *hits != 0 {
		t.Errorf("a disabled policy sent %d messages", *hits)
	}
	if got := l.last(); got.state != store.NotifySkipped {
		t.Errorf("recorded %+v, want skipped", got)
	}
}

// TestOnChangeIsSilentWhenNothingChanged, and the previous phase is what decides it. A job failing for
// the tenth night running must not produce a tenth message.
func TestOnChangeIsSilentWhenNothingChanged(t *testing.T) {
	spec := model.NotifySpec{When: model.NotifyOnChange, Target: "ops"}

	d, l, hits := fixture(t, spec, true, archive.PhaseFailed)
	d.Report(context.Background(), failed("exec-2"))
	if *hits != 0 {
		t.Errorf("a repeat failure sent %d messages", *hits)
	}
	if got := l.last(); got.state != store.NotifySkipped {
		t.Errorf("recorded %+v, want skipped", got)
	}

	// A change does send. Succeeded then Failed is the transition on-change exists for.
	d, _, hits = fixture(t, spec, true, archive.PhaseSucceeded)
	d.Report(context.Background(), failed("exec-3"))
	if *hits != 1 {
		t.Errorf("a changed outcome sent %d messages, want 1", *hits)
	}
}

// TestAnUnconfiguredTargetIsItsOwnState, distinct from a delivery failure.
//
// A definition naming a target this instance does not configure will fail identically on every resync,
// so retrying is pointless — the state has to say "no target" rather than "failed", or the record would
// invite a retry that cannot succeed. This is the same fault checkNotifyTarget now refuses at the form;
// this path is what catches the definitions saved before it did, and the ones whose target an operator
// removed afterwards.
func TestAnUnconfiguredTargetIsItsOwnState(t *testing.T) {
	d, l, hits := fixture(t, model.NotifySpec{When: model.NotifyAlways, Target: "gone"}, true, "")

	d.Report(context.Background(), failed("exec-1"))

	if *hits != 0 {
		t.Errorf("sent %d messages to a target that does not exist", *hits)
	}
	got := l.last()
	if got.state != store.NotifyNoTarget {
		t.Errorf("state = %q, want no-target: 'failed' would invite a retry that cannot succeed",
			got.state)
	}
	if got.cause == "" {
		t.Error("no cause recorded; the screen has nothing to explain the silence with")
	}
}

// TestADeliveryFailureIsRecordedAsFailedSoTheResyncRetries. The distinction from no-target is the whole
// point: a receiver that was down will work next time, and the informer resync is the retry — there is
// no retry loop in this product and must not be one.
func TestADeliveryFailureIsRecordedAsFailedSoTheResyncRetries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	l := &ledger{open: true}
	// A secret-looking path, because that is where a webhook's credential actually lives: a Slack URL
	// is https://hooks.slack.com/services/T00/B00/<token>, so the host is public and the path is the
	// whole secret.
	d := &Dispatcher{
		Notifier: New([]Target{{Name: "ops", URL: srv.URL + "/services/T000/B000/s3cr3t-token"}}),
		Policies: policy{spec: model.NotifySpec{When: model.NotifyAlways, Target: "ops"}},
		Ledger:   l,
		History:  history{},
		Logger:   slog.New(slog.DiscardHandler),
	}

	d.Report(context.Background(), failed("exec-1"))

	got := l.last()
	if got.state != store.NotifyFailed {
		t.Errorf("state = %q, want failed", got.state)
	}
	// The recorded cause is rendered on a screen and kept in the database, so what it may contain is a
	// real question. Target.Redacted answers it deliberately: scheme://host/… — the host stays because
	// it says *which* receiver failed, and the path goes because the path is the credential.
	//
	// This test asserted no host at all at first and failed against the real behaviour. Checking what
	// Redacted actually promises rather than what seemed prudent is the difference between testing the
	// contract and testing an assumption.
	if got.cause == "" {
		t.Error("no cause recorded")
	}
	if contains(got.cause, "s3cr3t-token") || contains(got.cause, "/services/") {
		t.Errorf("the recorded cause leaks the webhook path, which is where the credential is: %q",
			got.cause)
	}
	if !contains(got.cause, "/…") {
		t.Errorf("the cause does not look redacted at all: %q", got.cause)
	}
}

// TestAnObservedPodIsNotNotifiedAbout: a pod carrying no krow label belongs to no definition, so there
// is no policy to consult. Reaching the ledger at all would be a write about something the product does
// not own.
func TestAnObservedPodIsNotNotifiedAbout(t *testing.T) {
	d, l, hits := fixture(t, model.NotifySpec{When: model.NotifyAlways, Target: "ops"}, true, "")

	d.Report(context.Background(), archive.Execution{
		ID: "exec-1", SourceKind: archive.SourceKindObserved, Phase: archive.PhaseFailed,
	})

	if *hits != 0 || len(l.recorded) != 0 {
		t.Errorf("an observed pod produced %d sends and %d records", *hits, len(l.recorded))
	}
}

// TestANilDispatcherIsSafe: the composition root wires Report as a callback, and a build without
// notifications configured must not panic the archiving watcher — which has no supervisor and whose only
// remedy is a new process.
func TestANilDispatcherIsSafe(t *testing.T) {
	var d *Dispatcher
	d.Report(context.Background(), failed("exec-1"))

	(&Dispatcher{Logger: slog.New(slog.DiscardHandler)}).Report(context.Background(), failed("exec-1"))
}

func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
