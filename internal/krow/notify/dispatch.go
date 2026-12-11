package notify

import (
	"context"
	"log/slog"

	"krow/internal/archive"
	"krow/internal/krow/model"
	"krow/internal/krow/store"
)

// Dispatcher is the piece that decides and records, sitting between the watcher and the webhook.
//
// It exists so the watcher's dependency stays one method. The watcher's job is to observe pods and
// hand them to the archive; it has no business knowing about policies, previous outcomes or
// notification records — and a watcher that imported the definition store would be a watcher that
// could be asked to read one while holding the informer's goroutine.
//
// Every failure here is logged and swallowed. A notification is a courtesy: it must never be the
// reason a run goes unarchived, and the archive write has already happened by the time this is
// called.

// PolicySource reads a definition's notification policy.
//
// Narrow on purpose: the dispatcher must not be able to read, still less write, a definition. One
// method also means the test can supply a policy without a database.
type PolicySource interface {
	NotifyPolicyOf(ctx context.Context, definitionID string) (model.NotifySpec, error)
}

// Ledger records what was decided, and answers whether a decision is still open.
type Ledger interface {
	Claim(ctx context.Context, executionID string) (bool, error)
	RecordNotification(ctx context.Context, executionID, target string, state store.NotifyState, cause string) error
}

// History answers "what happened the run before this one", which is what on-change needs.
type History interface {
	List(ctx context.Context, q archive.ExecutionQuery) (archive.ExecutionPage, error)
}

// Dispatcher wires the four together.
type Dispatcher struct {
	Notifier *Notifier
	Policies PolicySource
	Ledger   Ledger
	History  History
	Logger   *slog.Logger
}

// Report decides whether to notify about an archived run, does it, and records the outcome.
//
// Called by the watcher after a successful archive write, on the informer's goroutine. The order —
// claim, decide, send, record — is what makes a resync idempotent without a queue:
//
//   - claim first, so an execution already dealt with costs one indexed lookup and nothing else;
//   - record last, so a crash between sending and recording leaves the row absent and the next
//     resync tries again. That direction is chosen deliberately: a duplicate notification is an
//     annoyance, a missing one is the failure this feature exists to prevent.
func (d *Dispatcher) Report(ctx context.Context, e archive.Execution) {
	if d == nil || d.Notifier == nil {
		return
	}
	// Only runs krow owns have a policy. An observed pod — one carrying no krow label, archived
	// under SourceKindObserved — belongs to no definition, so there is nothing to consult and
	// nothing to send.
	if e.SourceKind != archive.SourceKindDefinition || e.SourceKey == "" {
		return
	}

	open, err := d.Ledger.Claim(ctx, e.ID)
	if err != nil {
		d.Logger.Warn("could not read the notification record; skipping to avoid a duplicate",
			"execution", e.ID, "err", err)
		return
	}
	if !open {
		return
	}

	policy, err := d.Policies.NotifyPolicyOf(ctx, e.SourceKey)
	if err != nil {
		d.Logger.Warn("could not read a notification policy", "definition", e.SourceKey, "err", err)
		return
	}
	if !policy.Enabled() {
		// Recorded rather than left absent, so the decision is not re-made on every resync for
		// the rest of the pod's life in the namespace.
		d.record(ctx, e, policy.TargetName(), store.NotifySkipped, "")
		return
	}

	previous := d.previousPhase(ctx, e)
	if !ShouldNotify(policy, e.Phase, previous) {
		d.record(ctx, e, policy.TargetName(), store.NotifySkipped, "")
		return
	}

	target := policy.TargetName()
	if !d.Notifier.Has(target) {
		// Its own state, because it is the operator's mistake rather than the receiver's: the
		// definition names something this instance does not configure, and retrying would fail
		// identically every ten minutes. Logged at Error because nobody is being notified and
		// somebody believes they are.
		d.Logger.Error("a definition asks for a notification target this instance does not have; "+
			"nothing was sent",
			"definition", e.SourceName, "target", target, "execution", e.ID)
		d.record(ctx, e, target, store.NotifyNoTarget, ErrNoTarget{Name: target}.Error())
		return
	}

	ev := NewEvent(e, previous)
	if err := d.Notifier.Send(ctx, target, ev); err != nil {
		// The error is already redacted of the webhook URL by the notifier — see redactURLError.
		d.Logger.Error("a notification could not be delivered; the next resync will retry",
			"definition", e.SourceName, "target", target, "execution", e.ID, "err", err)
		d.record(ctx, e, target, store.NotifyFailed, err.Error())
		return
	}
	d.Logger.Info("notified", "definition", e.SourceName, "target", target,
		"outcome", ev.Outcome, "changed", ev.Changed, "execution", e.ID)
	d.record(ctx, e, target, store.NotifySent, "")
}

func (d *Dispatcher) record(ctx context.Context, e archive.Execution, target string,
	state store.NotifyState, cause string) {

	if err := d.Ledger.RecordNotification(ctx, e.ID, target, state, cause); err != nil {
		// Not fatal, and the consequence is worth naming: without the record, the next resync
		// will make the same decision again. For a 'sent' state that means a duplicate message —
		// which is why this is logged rather than ignored.
		d.Logger.Warn("could not record a notification decision; the next resync may repeat it",
			"execution", e.ID, "state", state, "err", err)
	}
}

// previousPhase is the outcome of the run before this one, for the same definition.
//
// Empty when there was none, which on-change treats as a change — the first run of a definition is
// the one people are most likely watching, and silence there would be worse than a message.
//
// Asked with Until set to this execution's own creation time, so the answer does not depend on
// whether this row is already visible to the query. Limit 2 rather than 1 because the feed is
// ordered by (created_at, id) and a run archived in the same millisecond would otherwise be able to
// return itself.
func (d *Dispatcher) previousPhase(ctx context.Context, e archive.Execution) archive.Phase {
	if d.History == nil {
		return ""
	}
	until := e.CreatedAt
	page, err := d.History.List(ctx, archive.ExecutionQuery{
		SourceKind: e.SourceKind,
		SourceKey:  e.SourceKey,
		Until:      &until,
		Limit:      2,
	})
	if err != nil {
		// Reported as "no previous run", which makes on-change notify. Failing towards a message
		// rather than towards silence is the right direction for a feature whose whole purpose is
		// to tell somebody.
		d.Logger.Warn("could not read the previous outcome; treating this run as a change",
			"definition", e.SourceKey, "err", err)
		return ""
	}
	for _, prev := range page.Items {
		if prev.ID != e.ID {
			return prev.Phase
		}
	}
	return ""
}
