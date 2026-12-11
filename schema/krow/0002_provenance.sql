-- krow schema, component "krow", version 2: library provenance on a definition.
--
-- Why this migration exists, and why it is not cosmetic.
--
-- model.GitSource carries ProjectRef and model.SecretRef carries CredentialRef. Both
-- are part of DefinitionSpec, and DefinitionSpec is what model.SpecHash hashes. Version
-- 1 of this schema had nowhere to put either of them, so the store dropped them on
-- write and returned a spec without them on read: hash(spec as saved) never equalled
-- hash(spec as read back). Since the hash written onto every emitted object comes from
-- the save path and the hash compared against it comes from the read path, every
-- definition carrying a library reference would have reported permanent drift against
-- itself — a drift signal that fires for a definition nobody touched is a drift signal
-- people learn to ignore.
--
-- The two columns are the operative fix. They are also what makes the rule in
-- README.md enforceable: a definition may only reference a credential registered in the
-- library, and "which credential" has to survive a round-trip through storage for that
-- to be checkable at all.
--
-- Both are TEXT NOT NULL DEFAULT '' rather than nullable: empty means "not from the
-- library", which is a real state (in-image code, a public repository) and not a missing
-- value. A NULL here would add a third case the read path has to collapse anyway.

-- SQLite has no ADD COLUMN IF NOT EXISTS, so these two statements are not idempotent
-- and would fail on a second start. That is what sqlitex.Migrate's version check is
-- for: it reads schema_migration and skips any file whose version is already applied,
-- so a migration no longer has to be spellable idempotently to be safe to ship. This
-- file is the reason that check exists.
ALTER TABLE definition ADD COLUMN git_project_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE definition ADD COLUMN git_credential_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE definition_secret_ref ADD COLUMN credential_ref TEXT NOT NULL DEFAULT '';

-- Q12, the new one this makes answerable: "which definitions would break if this
-- credential were forgotten?" Asked by the library screen before it offers to forget
-- one, so the answer arrives before the action rather than after it.
CREATE INDEX IF NOT EXISTS ix_secret_ref_credential_ref
    ON definition_secret_ref (credential_ref);

CREATE INDEX IF NOT EXISTS ix_definition_project_ref
    ON definition (git_project_ref);

CREATE INDEX IF NOT EXISTS ix_definition_git_credential_ref
    ON definition (git_credential_ref);

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 2, unixepoch() * 1000);
