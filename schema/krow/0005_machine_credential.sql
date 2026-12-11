-- krow schema, component "krow", version 5: `machine-ssh` becomes a credential type.
--
-- krow:rebuild-table
--
-- Why a whole table for one string, again.
--
-- This is the second rebuild in this schema and the reasoning is identical to
-- schema/krow/0003_galaxy_manager.sql, so read that one for the full argument. The short version:
-- CredentialType is mirrored here as a CHECK, deliberately, so a bug in the writer cannot persist
-- a credential the emitter is unable to project. SQLite cannot alter a CHECK, so widening one
-- means building a new table, copying, dropping and renaming.
--
-- And `credential` has a child: credential_key, holding the key NAMES inside the Secret, with
-- ON DELETE CASCADE. With foreign keys enabled, DROP TABLE performs an implicit DELETE, which
-- would fire that cascade — so a migration whose entire purpose is to accept one more string
-- would silently delete the key list of every credential in the library, leaving a set of
-- credentials that can be seen and not used. Hence the marker above: sqlitex.Migrate runs this
-- file with foreign keys off, restores them, and verifies with PRAGMA foreign_key_check.
--
-- Why the new type exists at all.
--
-- `git-ssh` is an SSH key for *cloning a repository*. A machine credential is an SSH key for
-- *connecting to a host* — which is what Ansible does, and what an AWX Machine credential is.
-- The two carry the same kind of material and mean different things:
--
--   * a machine credential needs a username, because it authenticates as somebody on a host;
--     a clone credential does not, because git over SSH always connects as `git`.
--   * a machine credential may carry a become password; a clone credential has no such concept.
--   * they are offered in different places. The repository form filters the picker to credentials
--     that can clone, and offering a machine credential there produces a definition that fails at
--     its first run with an authentication error nobody can explain.
--
-- Keeping them apart is therefore not taxonomy for its own sake: it is what lets each form offer
-- only credentials that can do the job. The cost is that one physical key used for both purposes
-- is registered twice, which AWX also requires and which is the right trade — the alternative is a
-- picker that offers credentials it knows will not work.
--
-- The DDL below must stay a faithful copy of the credential table as of version 4 — every column,
-- in order, plus every constraint — with one value added to the type CHECK. Note that version 4
-- added organisation_id: a transcription that forgot it would drop the column, which is why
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
    -- The one change: machine-ssh joins the set.
    CHECK (type IN ('git-token', 'git-ssh', 'generic', 'machine-ssh')),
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
VALUES ('krow', 5, unixepoch() * 1000);
