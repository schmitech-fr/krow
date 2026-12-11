-- krow schema, component "krow", version 6: the notification record.
--
-- Why this table exists, and why it is not a queue.
--
-- The watcher notifies when it observes a pod terminate. The informer re-delivers every pod it
-- holds on each resync, so without a record of what has already been sent, a definition on a
-- ten-minute resync would notify every ten minutes for ever.
--
-- The obvious fix is a queue: enqueue on termination, dequeue on success. The product's own rule
-- forbids it — a queue is persisted state on the path between a run happening and a run being
-- reported, and if it were lost the reporting would be wrong. So this table is deliberately the
-- other shape: it records **what happened**, not what to do next. Exactly the technique the log
-- capture already uses with execution.log_state, and for the same reason: a resync then retries
-- precisely the notifications that failed and skips the ones that worked, which is the whole of
-- the retry mechanism and the reason there is still no queue anywhere in this codebase.
--
-- Why it is here and not in schema/archive.
--
-- The archive schema is SHARED with KubeCron and describes what ran. Notifications are a krow
-- product feature: KubeCron has no definitions and therefore no notification policies. Putting a
-- column on execution would oblige a second product to carry a concept it does not have — the same
-- reasoning that keeps execution_parameter in this component rather than in the archive's.
--
-- There is deliberately no foreign key to execution. The two live in the same meta.db today, and
-- a cross-component FK would couple two schemas that are migrated independently — which is
-- precisely the coupling INFRA-3 is about (an audit finding). The consequence is that a row here
-- can outlive its execution if metadata retention is ever implemented, and the sweep that would
-- clean it up belongs with that change.

CREATE TABLE IF NOT EXISTS execution_notification (
    -- The execution this is about. Primary key: one notification decision per run, which is what
    -- makes an INSERT the idempotency mechanism.
    execution_id TEXT    NOT NULL PRIMARY KEY,
    -- The target name as the definition asked for it, recorded so an operator can tell which
    -- receiver was involved. Never the URL: that is a credential and it lives in the process's
    -- environment, never in this file.
    target       TEXT    NOT NULL DEFAULT '',
    state        TEXT    NOT NULL,
    -- Why it failed, when it did. Bounded by the writer, and it carries no URL — every error
    -- leaving internal/krow/notify has the webhook redacted out of it first.
    error        TEXT    NOT NULL DEFAULT '',
    -- attempts counts deliveries tried. Not a retry budget — there is no budget, the resync
    -- retries indefinitely — but a number an operator can watch: one that keeps climbing means a
    -- receiver that is down rather than a policy that is wrong.
    attempts     INTEGER NOT NULL DEFAULT 0,
    updated_at   INTEGER NOT NULL,

    -- The states, and each one is a decision rather than a status:
    --   sent      delivered, and the receiver answered with a 2xx. Never retried.
    --   failed    the attempt broke. The next resync tries again.
    --   skipped   the policy said no. Recorded rather than left absent, because "no row" and
    --             "decided not to" are different things: the first is retried on the next resync
    --             and the second must not be re-evaluated for ever.
    --   no-target the definition names a target this instance does not configure. Its own state
    --             because it is the operator's mistake, not the receiver's, and retrying it would
    --             fail identically every ten minutes.
    CHECK (state IN ('sent', 'failed', 'skipped', 'no-target'))
) STRICT, WITHOUT ROWID;

-- "Which notifications are failing?" — the only query besides the primary-key lookup. Partial,
-- because on a healthy install almost every row is 'sent' and indexing those would be overhead
-- serving nothing.
CREATE INDEX IF NOT EXISTS ix_notification_unsent
    ON execution_notification (state)
    WHERE state <> 'sent';

-- The per-definition policy. Two columns and no URL — see internal/krow/model/notify.go for why a
-- webhook URL is instance configuration rather than a field on a definition.
--
-- Defaults are '' for both, which means "notify nothing". An upgrade therefore changes no
-- behaviour: every existing definition stays silent until somebody chooses otherwise.
ALTER TABLE definition ADD COLUMN notify_when   TEXT NOT NULL DEFAULT '';
ALTER TABLE definition ADD COLUMN notify_target TEXT NOT NULL DEFAULT '';

-- No CHECK on notify_when, and that is a considered exception to how this schema treats enums.
--
-- Every other closed set here is mirrored as a CHECK, because a bug in the writer must not persist
-- something the emitter cannot render. This one is different: notify_when does not reach a
-- manifest at all. It is read by the watcher, and an unrecognised value there is refused by
-- notify.ShouldNotify, which returns false for anything it does not know — fail-closed, meaning
-- the worst case is silence rather than a broken emit. Adding a CHECK would buy a table rebuild
-- on every new condition for no property that is not already enforced in Go.

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 6, unixepoch() * 1000);
