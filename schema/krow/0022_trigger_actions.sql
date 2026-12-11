-- krow schema, component "krow", version 22: two more filters on a forge delivery.
--
-- krow:rebuild-table
--
-- Fourth rebuild in this schema, same mechanism as 0003, 0005 and 0010 — read 0003 for the full
-- argument. In short: `definition_trigger.kind` is a closed set mirrored as a CHECK so a bug in the
-- writer cannot persist a filter the reader has no case for, and SQLite cannot alter a CHECK.
--
-- The marker matters even though this table has no children of its own. It *is* a child — of
-- `definition`, ON DELETE CASCADE — and the rebuild below drops it; sqlitex.Migrate runs a marked
-- file with foreign keys off and verifies with PRAGMA foreign_key_check afterwards, which is what
-- proves the copy did not leave orphans behind.
--
-- Why two more kinds.
--
-- Most forge events fire several times for one thing happening. A `workflow_job` arrives `queued`,
-- then `in_progress`, then `completed`; a `pull_request` arrives `opened`, then `synchronize` on
-- every push to the branch, then `closed`. A definition subscribed to the event *name* answers all of
-- them — three runs for one pull request — and every one looks like a correctly delivered hook in the
-- forge's log, which is why nobody notices until they read the history.
--
-- `runnerlabel` is narrower and is what makes a self-hosted runner possible at all. GitHub delivers
-- `workflow_job` for every job in a repository, including the ones bound for its own hosted runners,
-- so a definition that launches a runner and does not filter on labels launches one for
-- `runs-on: ubuntu-latest` too: a runner that starts, registers, receives nothing and times out.
--
-- Both are configuration and therefore part of the spec and the spec hash, like the two kinds already
-- here. Nothing about a delivery is recorded — see the note in 0016, which still holds.
--
-- The DDL below must stay a faithful copy of definition_trigger as of version 16 — every column, in
-- order, plus every constraint — with two values added to the kind CHECK.

CREATE TABLE definition_trigger_rebuilt (
    definition_id TEXT    NOT NULL,
    kind          TEXT    NOT NULL,          -- 'event'|'ref'|'action'|'runnerlabel'
    ordinal       INTEGER NOT NULL,
    -- An event name as the forge sends it, a glob pattern matched against a ref, an `action` value
    -- from the payload, or one label a workflow_job must have asked for.
    value         TEXT    NOT NULL,
    PRIMARY KEY (definition_id, kind, ordinal),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE,
    -- The one change: two values join the set.
    CHECK (kind IN ('event', 'ref', 'action', 'runnerlabel'))
) STRICT, WITHOUT ROWID;

INSERT INTO definition_trigger_rebuilt (definition_id, kind, ordinal, value)
SELECT definition_id, kind, ordinal, value FROM definition_trigger;

DROP TABLE definition_trigger;

ALTER TABLE definition_trigger_rebuilt RENAME TO definition_trigger;

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 22, unixepoch() * 1000);
