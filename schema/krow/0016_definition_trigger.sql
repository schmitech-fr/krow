-- krow schema, component "krow", version 16: which forge deliveries may launch a definition.
--
-- A new child table plus one column on `definition`. The table declares its own CHECK, which costs
-- nothing — a CHECK is only expensive to *widen*, which is what 0003, 0005 and 0010 each paid a
-- rebuild for. Adding a fresh table with one is free.
--
-- Shaped after definition_argv deliberately: two lists that belong to one concept, one table, a `kind`
-- column separating them. Two tables would have been two migrations, two loaders and two chances for
-- the pair to disagree about ordering.
--
-- What this does NOT hold. No delivery is recorded here — no last-seen id, no attempt counter, no
-- pending row. The webhook either creates a Job now or refuses, and a redelivery collides on the Job
-- name at the apiserver; the retry belongs to GitHub, which already has a queue. A `delivery` table
-- would be state on the critical path of a launch, which is the tripwire in docs/DESIGN.md. Everything in
-- this migration is *configuration* — part of the spec, and therefore in the spec hash.
CREATE TABLE IF NOT EXISTS definition_trigger (
    definition_id TEXT    NOT NULL,
    kind          TEXT    NOT NULL,          -- 'event'|'ref'
    ordinal       INTEGER NOT NULL,
    -- An event name as the forge sends it, or a glob pattern matched against a ref.
    value         TEXT    NOT NULL,
    PRIMARY KEY (definition_id, kind, ordinal),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE,
    CHECK (kind IN ('event', 'ref'))
) STRICT, WITHOUT ROWID;

-- Run the commit the delivery carried instead of the definition's pinned revision.
--
-- 0 is the default and is what every existing row means: a push is a signal saying "go", and the code
-- that runs is the code the author pinned. Turning it on hands the choice of code to whoever can push
-- to the repository, which is what continuous integration is and is the opposite of what the rest of
-- this product guarantees — so it is a per-definition decision, in the spec, visible in the diff.
ALTER TABLE definition ADD COLUMN trigger_follow_ref INTEGER NOT NULL DEFAULT 0;

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 16, unixepoch() * 1000);
