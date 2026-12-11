-- krow schema, component "krow", version 25: the self-hosted runner support is gone.
--
-- krow:rebuild-table
--
-- krow used to answer a queued GitHub Actions job with one ephemeral self-hosted runner: it minted
-- a registration token with a GitHub App, created the Job, and put the token in a Secret the Job
-- owned. That is delegated to ARC (Actions Runner Controller) now, which does it better -- scale to
-- zero, organisation-level runner groups, and `container:`/`services:` through `containerMode`, which
-- krow's containment refuses by default (docs/RUNNERS.md) -- and takes back the
-- one concession this product ever made to its own central invariant: minting the token put krow on
-- the critical path of a running job and made it read a secret value, the App's private key. krow
-- observes and archives ARC's runner pods instead, which is the side of the line it belongs on.
--
-- Two pieces of the schema were runner-only and go with it.
--
-- `definition_trigger.kind = 'runnerlabel'` held the `runs-on` labels a `workflow_job` had to have
-- asked for before a definition answered it. GitHub delivers `workflow_job` for every job in a
-- repository, including the ones bound for its own hosted runners, so that filter was what made a
-- runner definition answer only its own work. With no runner to launch there is nothing for it to
-- discriminate, and `workflow_job` has left the accepted event set with it.
--
-- `definition.trigger_poll` meant "ask the forge whether a job is queued for our runners" -- the one
-- question krow could still usefully put to an API after 0024 removed ref polling. It has no
-- question left to ask. Kept as a column it would be exactly the fossil 0024's own note warns
-- about: a boolean a screen could set and nothing would ever read.
--
-- The rows are dropped rather than migrated anywhere, for 0024's reason: there is nothing a future
-- version could restore them into. A definition that filtered on runner labels keeps its events,
-- its refs and its actions, which are the filters that still mean something.
--
-- Why the marker. Narrowing a CHECK is the same problem as widening one -- SQLite cannot alter a
-- CHECK, so the table is rebuilt -- and `definition_trigger` is a child of `definition` with
-- ON DELETE CASCADE, so the DROP below would fire that cascade with foreign keys on. sqlitex.Migrate
-- runs a marked file on a dedicated connection with foreign keys off and verifies with
-- PRAGMA foreign_key_check afterwards; read 0003 for the full argument.
--
-- The DDL must stay a faithful copy of definition_trigger as of version 22 -- every column, in
-- order, plus every constraint -- with one value removed from the kind CHECK.

DELETE FROM definition_trigger WHERE kind = 'runnerlabel';

CREATE TABLE definition_trigger_rebuilt (
    definition_id TEXT    NOT NULL,
    kind          TEXT    NOT NULL,          -- 'event'|'ref'|'action'
    ordinal       INTEGER NOT NULL,
    -- An event name as the forge sends it, a glob pattern matched against a ref, or an `action`
    -- value from the payload.
    value         TEXT    NOT NULL,
    PRIMARY KEY (definition_id, kind, ordinal),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE,
    -- The one change: 'runnerlabel' leaves the set.
    CHECK (kind IN ('event', 'ref', 'action'))
) STRICT, WITHOUT ROWID;

INSERT INTO definition_trigger_rebuilt (definition_id, kind, ordinal, value)
SELECT definition_id, kind, ordinal, value FROM definition_trigger;

DROP TABLE definition_trigger;

ALTER TABLE definition_trigger_rebuilt RENAME TO definition_trigger;

-- A plain DROP COLUMN and not a rebuild of `definition`: trigger_poll appears in no index, no
-- constraint and no foreign key, which is the whole of what SQLite requires to drop one in place.
ALTER TABLE definition DROP COLUMN trigger_poll;

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 25, unixepoch() * 1000);
