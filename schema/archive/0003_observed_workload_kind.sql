-- Archive schema, component "archive", version 3: an observed pod may have any workload kind.
--
-- krow:rebuild-table
--
-- What was wrong.
--
-- `source_kind` has admitted 'observed' since 0001 — "nobody in this product created it, it was
-- found by watching the cluster" — but `workload_kind` never left the two kinds krow itself emits:
--
--     CHECK (workload_kind IN ('CronJob', 'Job'))
--
-- So the moment krow started archiving pods it had not created, every one of those inserts was
-- refused by the very row that was supposed to record it. A pod owned by an ARC EphemeralRunner
-- writes 'EphemeralRunner'; an unowned pod writes 'Pod'; both fail with
--
--     put execution …: constraint failed: CHECK constraint failed:
--     workload_kind IN ('CronJob', 'Job') (275)
--
-- which on a real cluster presented as "0 archived · 49 write failures". The suite stayed green
-- because nothing put an *observed* row through the real store: half the concept was added to the
-- schema and the other half was not.
--
-- Why conditional rather than widened, and why not simply dropped.
--
-- Widening the list means guessing which kinds a cluster contains, and nobody can: an owner may be
-- any custom resource anyone has installed. Dropping the CHECK outright would give up something
-- worth keeping in the other direction — a `krow.definition` row whose workload is neither a
-- CronJob nor a Job is a bug in the emitter or in the watcher's mapping, and this table is the last
-- place it could still be caught. The rule the two halves share is conditional, and it is exactly
-- what the two source kinds mean:
--
--     krow's own rows are constrained; observed rows record whatever the cluster said.
--
-- The rule is deliberately not tightened further with `workload_kind <> ''` for observed rows.
-- This table's stated convention — written out at git_revision in 0002 — is that a text column's
-- empty string means "not known", and the archive is shared with KubeCron, which observes clusters
-- krow never sees. Refusing '' would be this component telling another product that it must always
-- know, and the failure mode of getting that wrong is precisely the one being fixed here: a row
-- lost at the boundary rather than an imperfect row kept.
--
-- Why a rebuild, and what the marker is doing here.
--
-- SQLite cannot alter a CHECK. The only way to change one is to create the table afresh, copy the
-- rows, drop the old table and rename — the procedure versions 3 and 25 of the krow component
-- describe at length. The marker puts this file on sqlitex.applyRebuild: a dedicated connection,
-- foreign keys off for the duration, restored afterwards on every path, and PRAGMA
-- foreign_key_check to prove nothing was left pointing at nothing.
--
-- The cascade that procedure exists for is NOT in play here, and it is worth stating rather than
-- leaving the next reader to check: no table in meta.db declares a foreign key to `execution`. Its
-- five children in the krow component — execution_parameter, execution_option,
-- execution_host_result, execution_dependency, execution_notification — are keyed on execution_id
-- and deliberately carry no FOREIGN KEY, because `execution` belongs to the shared archive
-- component and a second product must not inherit krow's tables (0001 and 0006 of that component
-- both say so). `log_shard` references nothing, and the one REFERENCES execution_log in the tree
-- lives in a per-day shard file, a different database entirely. So DROP TABLE below deletes no
-- child row.
--
-- The marker is kept regardless. It is the tested path for a table rebuild; the absence of a
-- declared foreign key is a property a later migration — or KubeCron's own schema, in a meta.db
-- this component does not own — could change without anyone touching this file; and the
-- foreign_key_check afterwards costs one pragma to turn "somebody checked once" into "it is
-- verified on every install".
--
-- The DDL below must stay a faithful copy of `execution` as of version 2 — every column, in order,
-- with its type and default, STRICT, and every other CHECK unchanged — plus git_revision, which
-- 0002 appended with ALTER TABLE and which therefore sits last. One CHECK changes; nothing else is
-- reordered or tidied.

CREATE TABLE execution_rebuilt (
    id                TEXT    NOT NULL PRIMARY KEY,     -- ULID: k-sortable
    source_kind       TEXT    NOT NULL,                 -- 'krow.definition' | 'observed'
    source_key        TEXT,                             -- definition id; NULL when observed
    source_name       TEXT    NOT NULL DEFAULT '',      -- denormalised: survives deletion
    source_generation INTEGER NOT NULL DEFAULT 0,

    cluster           TEXT    NOT NULL DEFAULT '',      -- '' = in-cluster (krow)
    namespace         TEXT    NOT NULL,
    -- 'CronJob' | 'Job' for a krow.definition row. For an observed one, the kind of whatever owns
    -- the pod — 'EphemeralRunner', 'StatefulSet', 'Pod' for an unowned pod, '' for not known.
    workload_kind     TEXT    NOT NULL,
    workload_name     TEXT    NOT NULL,
    job_name          TEXT    NOT NULL,
    job_uid           TEXT    NOT NULL DEFAULT '',
    pod_name          TEXT    NOT NULL,
    pod_uid           TEXT    NOT NULL,
    node_name         TEXT    NOT NULL DEFAULT '',

    trigger_kind      TEXT    NOT NULL,                 -- 'scheduled'|'manual'|'unknown'
    scheduled_for     INTEGER,                          -- unix ms, from the CronJob annotation

    -- created_at is the timeline column everywhere in the UI. Unlike started_at it
    -- is always known, including for pods that never ran (ImagePullBackOff,
    -- CreateContainerConfigError). A nullable sort key would put those rows in an
    -- arbitrary place in the feed.
    created_at        INTEGER NOT NULL,                 -- unix ms
    started_at        INTEGER,
    finished_at       INTEGER,
    duration_ms       INTEGER NOT NULL DEFAULT 0,

    phase             TEXT    NOT NULL,                 -- 'Succeeded'|'Failed'|'Unknown'
    reason            TEXT    NOT NULL DEFAULT '',
    message           TEXT    NOT NULL DEFAULT '',
    exit_code         INTEGER,
    failed_container  TEXT    NOT NULL DEFAULT '',
    restart_count     INTEGER NOT NULL DEFAULT 0,

    image_requested   TEXT    NOT NULL DEFAULT '',
    image_digest      TEXT    NOT NULL DEFAULT '',      -- effective, from containerStatuses[].imageID
    spec_hash         TEXT    NOT NULL DEFAULT '',

    log_day           TEXT,                             -- 'YYYY-MM-DD' UTC shard; NULL = no blob
    log_state         TEXT    NOT NULL DEFAULT 'none',
    log_bytes_raw     INTEGER NOT NULL DEFAULT 0,
    log_bytes_stored  INTEGER NOT NULL DEFAULT 0,

    archived_at       INTEGER NOT NULL,

    -- Added by version 2: the commit the clone container reported checking out.
    git_revision      TEXT    NOT NULL DEFAULT '',

    CHECK (source_kind IN ('krow.definition', 'observed')),
    -- The one change. krow's own rows keep the constraint; an observed row records what the
    -- cluster said, which this product cannot enumerate.
    CHECK (source_kind <> 'krow.definition' OR workload_kind IN ('CronJob', 'Job')),
    CHECK (trigger_kind IN ('scheduled', 'manual', 'unknown')),
    CHECK (phase IN ('Succeeded', 'Failed', 'Unknown')),
    CHECK (log_state IN ('none', 'stored', 'truncated', 'missing', 'failed', 'expired'))
) STRICT;

-- Named columns on both sides rather than SELECT *: a column added in a later version must be
-- carried across explicitly, and a mismatch should fail here rather than shift values silently
-- into the wrong columns.
INSERT INTO execution_rebuilt (
    id, source_kind, source_key, source_name, source_generation,
    cluster, namespace, workload_kind, workload_name, job_name, job_uid,
    pod_name, pod_uid, node_name,
    trigger_kind, scheduled_for,
    created_at, started_at, finished_at, duration_ms,
    phase, reason, message, exit_code, failed_container, restart_count,
    image_requested, image_digest, spec_hash,
    log_day, log_state, log_bytes_raw, log_bytes_stored,
    archived_at, git_revision
)
SELECT
    id, source_kind, source_key, source_name, source_generation,
    cluster, namespace, workload_kind, workload_name, job_name, job_uid,
    pod_name, pod_uid, node_name,
    trigger_kind, scheduled_for,
    created_at, started_at, finished_at, duration_ms,
    phase, reason, message, exit_code, failed_container, restart_count,
    image_requested, image_digest, spec_hash,
    log_day, log_state, log_bytes_raw, log_bytes_stored,
    archived_at, git_revision
FROM execution;

DROP TABLE execution;

ALTER TABLE execution_rebuilt RENAME TO execution;

-- The six indexes went with the table and are recreated here, identically: same columns, same
-- directions, same partial predicates. IF NOT EXISTS because the names were freed by the DROP
-- above and this must stay re-runnable if it ever fails halfway. The full reasoning for each is in
-- 0001 and is not repeated; what matters here is that not one of them changes.

-- Q5, hot write path, and the idempotency key: Put upserts ON CONFLICT(pod_uid), so a rebuild that
-- lost this index or made it non-unique would turn every redelivery into a second row in somebody's
-- history that no later code could tell from a real second attempt.
CREATE UNIQUE INDEX IF NOT EXISTS ux_execution_pod_uid
    ON execution (pod_uid);

-- Q1, Q2, Q9: the equality prefix, the range and the sort in one composite, with id as the keyset
-- paging tie-break.
CREATE INDEX IF NOT EXISTS ix_execution_source_created
    ON execution (source_kind, source_key, created_at DESC, id DESC);

-- Q3, the global activity feed: no filter, so the composite above cannot serve it.
CREATE INDEX IF NOT EXISTS ix_execution_created
    ON execution (created_at DESC, id DESC);

-- Q4, "failures only". Partial, and the predicate stays <> 'Succeeded' so 'Unknown' rows — the
-- archive's own admitted gaps — cannot hide from the operator.
CREATE INDEX IF NOT EXISTS ix_execution_not_succeeded
    ON execution (created_at DESC, id DESC)
    WHERE phase <> 'Succeeded';

-- Q6, the live-to-archive handoff.
CREATE INDEX IF NOT EXISTS ix_execution_job
    ON execution (namespace, job_name);

-- Q7, retention: mark a dropped day's rows expired in one statement.
CREATE INDEX IF NOT EXISTS ix_execution_log_day
    ON execution (log_day)
    WHERE log_day IS NOT NULL;

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('archive', 3, unixepoch() * 1000);
