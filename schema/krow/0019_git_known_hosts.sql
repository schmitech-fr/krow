-- krow schema, component "krow", version 19: the forge host key, on the definition.
--
-- A plain ALTER: one column, no CHECK, no children.
--
-- Migration 0018 put the forge's host key on the repository. A definition *copies* it, along with
-- the clone URL it verifies, for the reason written at model.GitSource.KnownHosts: the two have to
-- travel together or a repository re-pointed at another forge would leave existing jobs verifying
-- the new host's key against the old host's name. Copied means it is part of the spec, and part of
-- the spec means it needs a column here.
--
-- **This is the bug this file exists to fix, and it is worth reading before adding the next spec
-- field.** The field was added in the same change as 0018 and the column was not. Nothing failed:
-- the value was written to the model, dropped on the way to SQLite, and read back empty. The suite
-- stayed green — `TestSpecHashSurvivesStorage` covers exactly this and passed *vacuously*, because
-- its fixture did not set the new field. So the hash matched, and the round trip was never tested.
--
-- What it would have cost in a cluster: a git-over-ssh definition saves correctly and works, and
-- then its next apply — a re-save, a CR resync, a restart — emits no host key and the emitter
-- refuses it with "the repository clones from ... and carries no host key". A failure delayed until
-- the second apply, on a definition nobody edited.
--
-- Two things came out of it, both kept. The spec-hash fixture now sets every field the git source
-- has, so a field without a column fails that test rather than passing it; and the Definition of
-- Done's "a new spec field needs a column in the same change" earned its place by being the line
-- that was skipped.
--
-- '' for existing rows, which is what the absence meant: no host key recorded. For an https
-- definition that is correct and permanent. For an ssh one it is the state the emitter refuses, and
-- the fix is to open the repository, scan the forge's key, and save the definition again — which is
-- the same one-scan step migration 0018 already asks for.
ALTER TABLE definition ADD COLUMN git_known_hosts TEXT NOT NULL DEFAULT '';

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 19, unixepoch() * 1000);
