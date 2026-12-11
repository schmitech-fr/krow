-- krow 0037: where a job's pod may run — node selector, tolerations, required node affinity.
--
-- The per-template half of AWX's pod_spec_override (model.PlacementSpec). Three child tables shaped
-- like definition_env: one row per entry, an ordinal so the emitted lists keep the author's order, and
-- ON DELETE CASCADE because Update rewrites a definition by deleting and reinserting it.
--
-- The CHECKs spell the Kubernetes enums. model.Validate refuses anything else first; these are there
-- so a row written by something other than the store cannot hold a value the emitter would pass to
-- the apiserver unchecked. Widening one later means a table rebuild (-- krow:rebuild-table).
--
-- Nothing existing is touched: a definition with no rows here has no placement, and its spec hash is
-- unchanged (the field is omitzero). No CronJob is re-applied by this migration.

CREATE TABLE IF NOT EXISTS definition_node_selector (
    definition_id TEXT    NOT NULL,
    key           TEXT    NOT NULL,
    ordinal       INTEGER NOT NULL,
    value         TEXT    NOT NULL,
    PRIMARY KEY (definition_id, key),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS definition_toleration (
    definition_id      TEXT    NOT NULL,
    ordinal            INTEGER NOT NULL,
    key                TEXT    NOT NULL,
    operator           TEXT    NOT NULL CHECK (operator IN ('Equal', 'Exists')),
    value              TEXT    NOT NULL,
    effect             TEXT    NOT NULL CHECK (effect IN ('', 'NoSchedule', 'PreferNoSchedule', 'NoExecute')),
    -- NULL is "for ever", which is not the same as 0 ("evict at once").
    toleration_seconds INTEGER,
    PRIMARY KEY (definition_id, ordinal),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS definition_node_affinity (
    definition_id TEXT    NOT NULL,
    ordinal       INTEGER NOT NULL,
    key           TEXT    NOT NULL,
    operator      TEXT    NOT NULL CHECK (operator IN ('In', 'NotIn', 'Exists', 'DoesNotExist', 'Gt', 'Lt')),
    -- The expression's values in order, joined by a newline: never queried, only read back whole.
    -- A label value cannot hold a newline (model.checkLabelValue), so the join cannot be ambiguous.
    "values"      TEXT    NOT NULL,
    PRIMARY KEY (definition_id, ordinal),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 37, unixepoch() * 1000);
