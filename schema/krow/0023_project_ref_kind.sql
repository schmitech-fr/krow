-- krow 0023: a repository says whether it pins a commit or follows a branch.
--
-- default_revision has always been allowed to hold a branch name, but nothing recorded which of
-- the two it was. The answer was obtained one layer out, by asking a forge to turn the branch into
-- a commit at authoring time — which is exactly the machinery being removed: it needed an API
-- client, a registry of forges and a token, to answer a question git itself answers on every
-- fetch.
--
-- So the choice becomes explicit and travels with the repository. '' is the default and means
-- commit, which is what every existing row means: they were all resolved to a commit before being
-- stored, because nothing else was accepted downstream.
--
-- No CHECK constraint, deliberately, and this is the one judgement worth stating. The set is
-- closed in Go (model.GitRefKind.Valid, reached from ProjectSpec.Validate on every write) and
-- widening a CHECK here later would mean the table-rebuild dance for a value the application
-- already refuses. The rows this table holds are written by one process that validates first.
ALTER TABLE project ADD COLUMN default_ref_kind TEXT NOT NULL DEFAULT '';

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 23, unixepoch() * 1000);
