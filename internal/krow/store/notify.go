package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"krow/internal/krow/model"
)

// The notification record: what was decided about each run, never what to do next.
//
// See schema/krow/0006_notifications.sql for why this is a record rather than a queue. The one
// property worth restating at the code: `Claim` is what makes a resync idempotent. It returns false
// when a decision has already been made and must not be revisited, so the watcher's retry story is
// "ask again on the next delivery" with no queue, no attempt budget and no timer.

// NotifyState is the recorded outcome of a notification decision.
type NotifyState string

const (
	// NotifySent means delivered and acknowledged with a 2xx. Never retried.
	NotifySent NotifyState = "sent"
	// NotifyFailed means the attempt broke. The next resync tries again.
	NotifyFailed NotifyState = "failed"
	// NotifySkipped means the policy said no. Recorded rather than left absent, because "no row"
	// and "decided not to" are different: the first is retried and the second must not be
	// re-evaluated for ever.
	NotifySkipped NotifyState = "skipped"
	// NotifyNoTarget means the definition names a target this instance does not configure. Its
	// own state because it is the operator's mistake and retrying it would fail identically
	// every resync.
	NotifyNoTarget NotifyState = "no-target"
)

// Claim reports whether the caller should act on this execution's notification.
//
// True means "no decision has been recorded, or the last one was a failure worth retrying". False
// means "already handled; say nothing". It does not write anything: the caller records the outcome
// afterwards with RecordNotification, so a crash between the two leaves the row absent and the next
// resync tries again — which is the safe direction, because a duplicate notification is an
// annoyance and a missing one is the failure this feature exists to prevent.
func (s *Store) Claim(ctx context.Context, executionID string) (bool, error) {
	var state string
	err := s.db.QueryRowContext(ctx,
		`SELECT state FROM execution_notification WHERE execution_id = ?`, executionID).Scan(&state)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("read notification state for %s: %w", executionID, err)
	}
	// Only a previous failure is retried. sent, skipped and no-target are all final: the first
	// because it worked, the second because the policy already answered, the third because the
	// answer will not change until an operator edits configuration — and when they do, the pod is
	// usually long gone from the namespace anyway.
	return NotifyState(state) == NotifyFailed, nil
}

// RecordNotification writes the decision, incrementing the attempt count.
func (s *Store) RecordNotification(ctx context.Context, executionID, target string,
	state NotifyState, cause string) error {

	_, err := s.db.ExecContext(ctx,
		`INSERT INTO execution_notification (execution_id, target, state, error, attempts, updated_at)
		 VALUES (?,?,?,?,1,?)
		 ON CONFLICT (execution_id) DO UPDATE SET
		   target = excluded.target,
		   state = excluded.state,
		   error = excluded.error,
		   attempts = execution_notification.attempts + 1,
		   updated_at = excluded.updated_at`,
		executionID, target, string(state), truncate(cause, 500), s.now().UnixMilli())
	if err != nil {
		return fmt.Errorf("record notification for %s: %w", executionID, err)
	}
	return nil
}

// NotifyHealth is the aggregate the overview and /readyz can report.
type NotifyHealth struct {
	Sent     int64
	Failed   int64
	NoTarget int64
}

// NotificationHealth counts the states that are not "sent".
//
// Aggregated in SQL, on the partial index. The two failure counts are separate because they need
// different actions: Failed is a receiver that is down, NoTarget is a definition naming something
// this instance does not have — one is somebody else's outage and the other is a typo.
func (s *Store) NotificationHealth(ctx context.Context) (NotifyHealth, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT state, count(*) FROM execution_notification GROUP BY state`)
	if err != nil {
		return NotifyHealth{}, fmt.Errorf("count notifications: %w", err)
	}
	defer rows.Close()
	var h NotifyHealth
	for rows.Next() {
		var state string
		var n int64
		if err := rows.Scan(&state, &n); err != nil {
			return NotifyHealth{}, fmt.Errorf("scan notification count: %w", err)
		}
		switch NotifyState(state) {
		case NotifySent:
			h.Sent = n
		case NotifyFailed:
			h.Failed = n
		case NotifyNoTarget:
			h.NoTarget = n
		}
	}
	return h, rows.Err()
}

// NotifyPolicyOf reads one definition's policy by its id.
//
// A narrow read rather than loading the whole definition, because the watcher calls it on every
// terminal pod and a definition carries eight child tables. Returns a zero policy — which means
// "notify nothing" — when the definition no longer exists: a pod can outlive the definition that
// created it, and the correct behaviour then is silence rather than an error in the watcher's log
// on every resync.
func (s *Store) NotifyPolicyOf(ctx context.Context, definitionID string) (model.NotifySpec, error) {
	var when, target string
	err := s.db.QueryRowContext(ctx,
		`SELECT notify_when, notify_target FROM definition WHERE id = ?`, definitionID).
		Scan(&when, &target)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return model.NotifySpec{}, nil
	case err != nil:
		return model.NotifySpec{}, fmt.Errorf("read notify policy of %s: %w", definitionID, err)
	}
	return model.NotifySpec{When: model.NotifyWhen(when), Target: target}, nil
}
