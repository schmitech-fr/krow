-- execution_step: what each container of an occurrence did, in the order it ran.
--
-- The pipeline view draws one tile per container — clone, dependencies, the code — and a tile needs
-- three things the log sections cannot give: an exit code, a duration, and the difference between a
-- step that never started and one that started and printed nothing. All three are in the pod's
-- container statuses when the watcher archives it, and this table keeps them.
--
-- History, and nothing else: written once per delivery from the terminated pod, idempotent on
-- (execution_id, ordinal) like every child of `execution`, and nothing reads it on a job's path.
-- Deleting every row would cost the tiles their detail and change nothing about any run.
--
-- In the archive component rather than krow's, because nothing here is krow's vocabulary: a pod has
-- containers whoever emitted it, and KubeCron's pods have them too.
CREATE TABLE IF NOT EXISTS execution_step (
    execution_id TEXT    NOT NULL,
    -- The run order: init containers as the pod spec lists them, then the main container.
    ordinal      INTEGER NOT NULL,
    container    TEXT    NOT NULL,
    is_init      INTEGER NOT NULL DEFAULT 0,
    state        TEXT    NOT NULL
        CHECK (state IN ('succeeded', 'failed', 'running', 'waiting', 'skipped')),
    exit_code    INTEGER,
    reason       TEXT    NOT NULL DEFAULT '',
    started_at   INTEGER,
    finished_at  INTEGER,
    PRIMARY KEY (execution_id, ordinal)
) STRICT, WITHOUT ROWID;

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('archive', 6, unixepoch() * 1000);
