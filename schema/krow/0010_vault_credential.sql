-- krow schema, component "krow", version 10: `vault-password` becomes a credential type.
--
-- krow:rebuild-table
--
-- Third rebuild of this table, same mechanism, and the reasoning has not changed since
-- schema/krow/0003_galaxy_manager.sql — read that one for the full argument. In short: CredentialType
-- is mirrored here as a CHECK on purpose, so a bug in the writer cannot persist a credential the
-- emitter has no way to project. SQLite cannot alter a CHECK, so widening one means building a new
-- table, copying, dropping and renaming.
--
-- The marker above is not optional. `credential` has a child — credential_key, holding the key NAMES
-- inside the Secret, with ON DELETE CASCADE — and with foreign keys enabled a DROP TABLE performs an
-- implicit DELETE that fires that cascade. A migration whose whole purpose is to accept one more
-- string would otherwise delete the key list of every credential in the library, leaving credentials
-- that can be seen and not used. sqlitex.Migrate runs a marked file with foreign keys off, restores
-- them, and verifies with PRAGMA foreign_key_check.
--
-- Why the type exists.
--
-- A playbook repository with encrypted group_vars does not run at all without
-- --vault-password-file: not "runs badly", does not run. A good half of real playbook repositories
-- have them, and in AWX this is a first-class credential type.
--
-- It could have been a `generic` credential, and that is exactly what makes it worth a type. Generic
-- means "krow does not interpret it, it only projects it": the author would pick a mount path, then
-- set ANSIBLE_VAULT_PASSWORD_FILE by hand to match, and get an authentication failure at the first
-- run if the two disagreed. A typed credential is what lets the runtime descriptor own both — see the
-- vault-password contribution in catalog/ansible-2.21.yaml. The type is not taxonomy; it is the key
-- the wiring is looked up by.
--
-- Single-key, deliberately. Multi-vault (`--vault-id label@file`) would encode the label in the key
-- name and can arrive later without another rebuild, because it needs no new type.
--
-- The DDL below must stay a faithful copy of the credential table as of version 5 — every column, in
-- order, plus every constraint — with one value added to the type CHECK.
-- TestTheCredentialRebuildPreservesTheColumnSet compares the live schema before and after rather
-- than trusting this comment.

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
    -- The one change: vault-password joins the set.
    CHECK (type IN ('git-token', 'git-ssh', 'generic', 'machine-ssh', 'vault-password')),
    CHECK (managed IN (0, 1))
) STRICT, WITHOUT ROWID;

INSERT INTO credential_rebuilt (
    id, name, namespace, display_name, description, type, secret_name, managed,
    created_at, updated_at, organisation_id
)
SELECT
    id, name, namespace, display_name, description, type, secret_name, managed,
    created_at, updated_at, organisation_id
FROM credential;

DROP TABLE credential;

ALTER TABLE credential_rebuilt RENAME TO credential;

-- The indexes go with the table, so they are recreated here. IF NOT EXISTS because the names were
-- freed by the DROP above and this must stay re-runnable if it ever fails halfway.
CREATE INDEX IF NOT EXISTS ix_credential_secret_name ON credential (secret_name);
CREATE INDEX IF NOT EXISTS ix_credential_organisation ON credential (organisation_id);

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 10, unixepoch() * 1000);
