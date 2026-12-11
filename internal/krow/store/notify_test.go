package store

import (
	"testing"

	"krow/internal/krow/model"
)

// The notification record, and the one property that makes the watcher's retry story work without a
// queue: Claim answers "should I act", and only a previous *failure* is worth acting on again.

func TestClaimIsIdempotentExceptForFailures(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	const id = "01EXEC"

	// No record yet: act.
	ok, err := s.Claim(ctx, id)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if !ok {
		t.Fatal("an execution with no notification record was not claimed; nothing would ever be sent")
	}

	for _, tc := range []struct {
		state NotifyState
		again bool
		why   string
	}{
		{state: NotifySent, again: false,
			why: "a delivered notification must never be sent twice, and the informer re-delivers " +
				"every pod on every resync"},
		{state: NotifyFailed, again: true,
			why: "the resync IS the retry: this is the whole reason there is no queue"},
		{state: NotifySkipped, again: false,
			why: "the policy already answered; re-evaluating for ever would be pointless work"},
		{state: NotifyNoTarget, again: false,
			why: "the operator's mistake, and it would fail identically every resync"},
	} {
		if err := s.RecordNotification(ctx, id, "default", tc.state, ""); err != nil {
			t.Fatalf("record %s: %v", tc.state, err)
		}
		got, err := s.Claim(ctx, id)
		if err != nil {
			t.Fatalf("claim after %s: %v", tc.state, err)
		}
		if got != tc.again {
			t.Errorf("after %q, Claim = %v, want %v. %s", tc.state, got, tc.again, tc.why)
		}
	}
}

// TestAttemptsClimbSoAnOperatorCanSeeAStuckReceiver.
//
// There is no retry budget — the resync retries indefinitely, by design — so the count is the only
// signal that separates "a receiver blipped" from "a receiver has been down since Tuesday".
func TestAttemptsClimbSoAnOperatorCanSeeAStuckReceiver(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	for range 3 {
		if err := s.RecordNotification(ctx, "01EXEC", "default", NotifyFailed, "connection refused"); err != nil {
			t.Fatalf("record: %v", err)
		}
	}
	h, err := s.NotificationHealth(ctx)
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	if h.Failed != 1 {
		t.Errorf("failed count = %d, want 1 — three attempts on one execution is one failing run", h.Failed)
	}
	// And the two failure kinds are counted apart, because they need different actions: one is
	// somebody else's outage, the other is a typo in a definition.
	if err := s.RecordNotification(ctx, "01OTHER", "ghost", NotifyNoTarget, ""); err != nil {
		t.Fatalf("record: %v", err)
	}
	h, err = s.NotificationHealth(ctx)
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	if h.Failed != 1 || h.NoTarget != 1 {
		t.Errorf("health = %+v, want one of each", h)
	}
}

// TestThePolicyRoundTripsThroughStorage. NotifySpec is part of DefinitionSpec and therefore of the
// spec hash, so a policy dropped by storage would make hash(saved) differ from hash(read back) —
// permanent phantom drift on every definition that notifies. That is the bug
// schema/krow/0002_provenance.sql exists to have fixed once.
func TestThePolicyRoundTripsThroughStorage(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()

	spec := fullSpec()
	spec.Notify = model.NotifySpec{When: model.NotifyOnChange, Target: "platform-alerts"}
	created, err := s.Create(ctx, model.Definition{
		ObjectMeta: model.ObjectMeta{Name: "notifier", Namespace: "krow-jobs"}, Spec: spec,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	read, err := s.Get(ctx, created.UID, model.AllOrganisations())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if read.Spec.Notify.When != model.NotifyOnChange {
		t.Errorf("notify.when = %q after a round-trip, want on-change", read.Spec.Notify.When)
	}
	if read.Spec.Notify.Target != "platform-alerts" {
		t.Errorf("notify.target = %q after a round-trip, want platform-alerts", read.Spec.Notify.Target)
	}

	// And the narrow read the watcher uses agrees with the full one.
	policy, err := s.NotifyPolicyOf(ctx, created.UID)
	if err != nil {
		t.Fatalf("policy: %v", err)
	}
	if policy != read.Spec.Notify {
		t.Errorf("NotifyPolicyOf = %+v, want %+v", policy, read.Spec.Notify)
	}

	// A definition that no longer exists is silence, not an error: a pod can outlive the
	// definition that created it, and the watcher must not log an error on every resync for it.
	gone, err := s.NotifyPolicyOf(ctx, "01NOSUCHDEF")
	if err != nil {
		t.Errorf("a missing definition returned an error: %v", err)
	}
	if gone.Enabled() {
		t.Error("a missing definition produced an enabled policy")
	}
}
