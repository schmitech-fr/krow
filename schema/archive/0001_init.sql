-- Archive metadata schema, component "archive", version 1.
--
-- Lives in meta.db and is SHARED with KubeCron: nothing here mentions a krow
-- definition. The link to whatever produced a workload is the opaque pair
-- (source_kind, source_key); krow's own tables reference it, KubeCron's would not.
--
-- Connection pragmas (set in the DSN, not here, because all but journal_mode are
-- per-connection and would be silently lost on a new pool connection):
--   _pragma=journal_mode(WAL)      readers never block the archiving writer
--   _pragma=busy_timeout(5000)     the retention job and the watcher do collide
--   _pragma=foreign_keys(ON)
--   _pragma=synchronous(NORMAL)    WAL + NORMAL: a crash can lose the last commits,
--                                  which for an archive of the past is acceptable
--                                  and buys an order of magnitude on write latency.

CREATE TABLE IF NOT EXISTS schema_migration (
    component  TEXT    NOT NULL,
    version    INTEGER NOT NULL,
    applied_at INTEGER NOT NULL,
    PRIMARY KEY (component, version)
) STRICT, WITHOUT ROWID;

-- ---------------------------------------------------------------------------
-- execution: one row per pod, written once, never updated except by SetLogState.
--
-- The unit is the pod, not the Job: a Job with backoffLimit > 0 produces several
-- pods, each with its own exit code and its own logs. Keying on the Job would
-- discard every attempt but the last.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS execution (
    id                TEXT    NOT NULL PRIMARY KEY,     -- ULID: k-sortable
    source_kind       TEXT    NOT NULL,                 -- 'krow.definition' | 'observed'
    source_key        TEXT,                             -- definition id; NULL when observed
    source_name       TEXT    NOT NULL DEFAULT '',      -- denormalised: survives deletion
    source_generation INTEGER NOT NULL DEFAULT 0,

    cluster           TEXT    NOT NULL DEFAULT '',      -- '' = in-cluster (krow)
    namespace         TEXT    NOT NULL,
    workload_kind     TEXT    NOT NULL,                 -- 'CronJob' | 'Job'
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

    CHECK (source_kind IN ('krow.definition', 'observed')),
    CHECK (workload_kind IN ('CronJob', 'Job')),
    CHECK (trigger_kind IN ('scheduled', 'manual', 'unknown')),
    CHECK (phase IN ('Succeeded', 'Failed', 'Unknown')),
    CHECK (log_state IN ('none', 'stored', 'truncated', 'missing', 'failed', 'expired'))
) STRICT;

-- Q5, hot write path. The watcher asks "have I already archived this pod?" on every
-- terminal event, every informer resync and every restart. Unique, not just indexed:
-- it is the idempotency key, and a duplicate row here is a duplicate line in the
-- user's history that no later code can distinguish from a real second attempt.
CREATE UNIQUE INDEX IF NOT EXISTS ux_execution_pod_uid
    ON execution (pod_uid);

-- Q1 (definition list, last-run badge), Q2 (definition history page) and Q9 (24h
-- success rate). All three are
--   WHERE source_kind = ? AND source_key = ? [AND created_at > ?] ORDER BY created_at DESC
-- so one composite covers the equality prefix, the range and the sort. Without it,
-- Q1 degenerates to one full scan per definition on a page that lists all of them.
--
-- id is the fourth column, not decoration: paging is keyset-based on
-- (created_at, id) — OFFSET skips rows on a feed that grows while you read it — and
-- without id in the index SQLite adds a temp b-tree for the last ORDER BY term.
-- Verified with EXPLAIN QUERY PLAN; see docs/step0/01-sql-schema.md.
CREATE INDEX IF NOT EXISTS ix_execution_source_created
    ON execution (source_kind, source_key, created_at DESC, id DESC);

-- Q3, the global activity feed: ORDER BY created_at DESC, id DESC LIMIT n, no
-- filter. The composite above cannot serve it — its leading column is not
-- created_at — and the feed is the landing page, so it gets its own index.
CREATE INDEX IF NOT EXISTS ix_execution_created
    ON execution (created_at DESC, id DESC);

-- Q4, "failures only". Partial rather than a (phase, created_at) composite: in a
-- healthy cluster >95% of rows are Succeeded, so the partial index is a twentieth of
-- the size and stays in page cache. The predicate is <> rather than = 'Failed' so
-- 'Unknown' rows — the archive's own admitted gaps — cannot hide from the operator.
CREATE INDEX IF NOT EXISTS ix_execution_not_succeeded
    ON execution (created_at DESC, id DESC)
    WHERE phase <> 'Succeeded';

-- Q6, the live-to-archive handoff: the user is watching a running job, the pod ends
-- and the page reloads against namespace + job name. Also used by the Job-level
-- fallback path, which must find whether a pod row already exists for a Job it just
-- saw fail.
CREATE INDEX IF NOT EXISTS ix_execution_job
    ON execution (namespace, job_name);

-- Q7, retention: after the day file is unlinked, mark its rows expired in one
-- statement. Partial, because the majority of rows outside the retention window
-- have log_day NULL already and indexing them would be pure overhead.
CREATE INDEX IF NOT EXISTS ix_execution_log_day
    ON execution (log_day)
    WHERE log_day IS NOT NULL;

-- Deliberately NOT indexed, and why:
--   duration_ms      "slowest runs" is always scoped to a definition or a time
--                    window, so it rides ix_execution_source_created / _created and
--                    sorts a bounded set in memory. An index on a column with this
--                    write rate would cost every insert to serve one rare screen.
--   image_digest     only read on a single execution's detail page, by primary key.
--   spec_hash        drift is detected against the live object via the informer
--                    cache, never by querying history.
--   node_name        no screen filters on it. If one appears, add the index then.

-- ---------------------------------------------------------------------------
-- log_shard: the index of day files. Retention unlinks a file; this table is what
-- lets the UI distinguish "expired on 2026-06-01" from "we lost your logs".
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS log_shard (
    day        TEXT    NOT NULL PRIMARY KEY,   -- 'YYYY-MM-DD', UTC
    path       TEXT    NOT NULL,
    state      TEXT    NOT NULL DEFAULT 'open',
    bytes      INTEGER NOT NULL DEFAULT 0,
    entries    INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    sealed_at  INTEGER,
    dropped_at INTEGER,
    CHECK (state IN ('open', 'sealed', 'dropped'))
) STRICT, WITHOUT ROWID;

-- No secondary index: the table holds one row per retained day (tens), and every
-- access is either by primary key or a full scan of those tens of rows.

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('archive', 1, unixepoch() * 1000);
