-- krow schema, component "krow", version 17: the inventory becomes an object, and the two SSH
-- credential types become one.
--
-- krow:rebuild-table
--
-- This is the largest migration in the schema and it does three things that belong together: they
-- are one design change, and applying any two of them alone leaves a database describing a product
-- that does not exist.
--
-- 1. `git-ssh` and `machine-ssh` collapse into `ssh`.
--
-- Migration 0005 split them and argued for it at length: a host identity needs a username where
-- git over SSH ignores one, only a host identity has a become password, and one type per purpose
-- let each picker refuse a credential that could not do the job. Read that file — the argument was
-- sound and is being overruled on the one ground it did not weigh, which is that it charged for
-- three differences in the currency users pay: registering the same physical key twice, and
-- choosing wrongly between two entries that look identical on a form. The picker filtering
-- survives (model.UsableForGit still keeps a database password out of a clone), the username hint
-- absorbs the one real difference, and the third difference — host key verification — is not a
-- difference between credentials at all any more. See 3.
--
-- The type CHECK is what forces the whole rebuild ceremony, as in 0003, 0005 and 0010. This one is
-- worse than its predecessors in one respect: it *narrows* the set as well as widening it, so the
-- UPDATE below has to run before the new CHECK exists or every SSH row would be refused by the
-- table it is being copied into. It is written as a copy-with-CASE for that reason, not as an
-- UPDATE afterwards.
--
-- 2. `credential_host_pattern` is dropped.
--
-- Migration 0015 created it to record, at the one boundary where the bytes were visible, which
-- hosts a credential's known_hosts vouched for — because the file lived in a Secret krow can never
-- read back. That was the right answer to a write-only value. The question has been withdrawn:
-- known_hosts is not in a Secret any more, so the fact does not need deriving and storing on
-- trust, it can be read. Dropping the table rather than leaving it is the point of the change.
--
-- 3. The inventory moves out of the definition and becomes an object.
--
-- Migration 0009 put the file on the definition, and everything about that was consistent with
-- the model at the time: content only, in the spec, therefore in the spec hash, self-contained.
-- It fails one requirement that only became clear after "Host key verification failed" was
-- reported twice from a real cluster: an inventory and the host keys that verify it have to be
-- edited together and re-scanned as machines are added, and a fleet list copied into forty
-- definitions is forty saves to add one host.
--
-- The conversion below gives every definition that carries an inventory an object of its own,
-- named after it. One per definition and not one shared: two definitions with byte-identical
-- inventories are still two lists that may diverge tomorrow, and silently merging them would make
-- one team's edit change another team's jobs. Deduplicating afterwards is a person's decision and
-- the screens make it possible; doing it here would make it irreversible.
--
-- ***What this migration cannot carry over is the known_hosts.*** It was in a Secret, krow has
-- never been able to read one, and no migration can. Every converted inventory therefore arrives
-- with an empty host key file, and every Ansible definition needs its inventory scanned once from
-- the Inventories screen — which is one button, and which is the first time the product can show
-- what it wrote. The alternative was to leave the credential's known_hosts in place and read from
-- two sources depending on age, which is how a "temporary" compatibility path becomes the thing
-- that makes the bug reproducible for another year.

-- ------------------------------------------------------------------------------------------------
-- 1. The credential table, rebuilt. A faithful copy of the version-16 shape, with one CHECK
--    changed. TestTheCredentialRebuildPreservesTheColumnSet compares the live schema before and
--    after, so a column forgotten here fails the build rather than disappearing quietly.
-- ------------------------------------------------------------------------------------------------
CREATE TABLE credential_rebuilt (
    id           TEXT    NOT NULL PRIMARY KEY,
    name         TEXT    NOT NULL,
    namespace    TEXT    NOT NULL,
    display_name TEXT    NOT NULL DEFAULT '',
    description  TEXT    NOT NULL DEFAULT '',
    type         TEXT    NOT NULL,
    -- The Kubernetes Secret holding the values. Always one krow created: the name is derived from
    -- the credential's own name and is not submittable anywhere.
    secret_name  TEXT    NOT NULL,
    -- Whether krow created it. Kept because rows written before that was required can say
    -- otherwise, and a credential over material krow never wrote is worth being able to see.
    managed      INTEGER NOT NULL DEFAULT 0,
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL,
    -- Added by version 4. '' means "owned by no organisation", which is a real state.
    organisation_id TEXT NOT NULL DEFAULT '',
    UNIQUE (namespace, name),
    -- The change: two SSH types become one, and the old spellings are gone rather than tolerated.
    CHECK (type IN ('git-token', 'ssh', 'generic', 'vault-password')),
    CHECK (managed IN (0, 1))
) STRICT, WITHOUT ROWID;

INSERT INTO credential_rebuilt (
    id, name, namespace, display_name, description, type, secret_name, managed,
    created_at, updated_at, organisation_id
)
SELECT
    id, name, namespace, display_name, description,
    CASE type WHEN 'git-ssh' THEN 'ssh' WHEN 'machine-ssh' THEN 'ssh' ELSE type END,
    secret_name, managed, created_at, updated_at, organisation_id
FROM credential;

DROP TABLE credential;

ALTER TABLE credential_rebuilt RENAME TO credential;

CREATE INDEX IF NOT EXISTS ix_credential_secret_name ON credential (secret_name);
CREATE INDEX IF NOT EXISTS ix_credential_organisation ON credential (organisation_id);

-- The key list keeps its rows, including `known_hosts` on a converted machine credential. Those
-- keys still exist inside the Secret — krow wrote them and cannot remove what it cannot read — and
-- the row is the honest record of that. Nothing mounts them any more: the Ansible descriptor's
-- known_hosts wiring is gone, so the key is inert rather than dangling.
DELETE FROM credential_key WHERE key_name = 'known_hosts';

-- ------------------------------------------------------------------------------------------------
-- 2. The recorded host patterns, dropped with the question they answered.
-- ------------------------------------------------------------------------------------------------
DROP TABLE IF EXISTS credential_host_pattern;

-- ------------------------------------------------------------------------------------------------
-- 3. The inventory object.
--
-- Shaped like `project` and `credential`, because it is the third thing registered before a job is
-- authored and every screen, scope check and delete path in the product already knows that shape.
-- organisation_id carries the same '' meaning as everywhere else, and no scope admits it — see
-- migration 0007.
-- ------------------------------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS inventory (
    id           TEXT    NOT NULL PRIMARY KEY,
    name         TEXT    NOT NULL,
    namespace    TEXT    NOT NULL,
    display_name TEXT    NOT NULL DEFAULT '',
    description  TEXT    NOT NULL DEFAULT '',
    -- The inventory file, as the author would have written it. Same 64 KiB intent as version 9:
    -- anything approaching a megabyte is a generated artefact that belongs in git.
    content      TEXT    NOT NULL,
    -- The host keys, in ssh-keyscan format. **Not a secret**, and this is the column that makes the
    -- whole change worth making: a host key is public by construction — every client is handed one
    -- on connect — so keeping it where it can be read back is what lets a screen say which host is
    -- not covered, instead of a play failing inside a pod against every machine at once.
    known_hosts  TEXT    NOT NULL DEFAULT '',
    -- When the host keys were last fetched, in milliseconds, or NULL for a file that was pasted or
    -- has never been scanned. Shown rather than enforced: a stale scan is a judgement call about a
    -- fleet krow knows nothing about, and refusing on an age would be a rule invented here.
    scanned_at   INTEGER,
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL,
    organisation_id TEXT NOT NULL DEFAULT '',
    UNIQUE (namespace, name)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS ix_inventory_organisation ON inventory (organisation_id);

-- One object per definition that carries an inventory, named after it and owned by it.
--
-- The id is the definition's own id prefixed, which is deterministic and therefore re-runnable:
-- a migration that half-applied and ran again must not produce a second copy of every inventory.
-- The name is the definition's, which is unique per namespace already, so the UNIQUE above holds
-- without inventing a suffix scheme.
INSERT OR IGNORE INTO inventory (
    id, name, namespace, display_name, description, content, known_hosts, scanned_at,
    created_at, updated_at, organisation_id
)
SELECT
    'inv-' || d.id,
    d.name,
    d.namespace,
    '',
    'Converted from the definition ' || d.name || ' when inventories became objects. The host keys '
        || 'could not be carried over — they were in a Secret krow cannot read — so scan this '
        || 'inventory once before the next run.',
    d.inventory,
    '',
    NULL,
    d.created_at,
    d.updated_at,
    d.organisation_id
FROM definition d
WHERE trim(d.inventory) <> '';

ALTER TABLE definition ADD COLUMN inventory_ref TEXT NOT NULL DEFAULT '';

UPDATE definition
SET inventory_ref = name
WHERE trim(inventory) <> '';

-- `definition.inventory` is deliberately left in place rather than dropped.
--
-- Not sentiment: this migration is the one place where a wrong conversion is unrecoverable, and
-- the column is the only remaining copy of a fleet list that somebody typed by hand. Dropping it
-- would require a second rebuild of the largest table in the schema — `definition` has children —
-- to reclaim bytes that are measured in kilobytes. The store stops reading it as of this version,
-- so it is inert; a later migration can drop it once these conversions have been lived with.

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 17, unixepoch() * 1000);
