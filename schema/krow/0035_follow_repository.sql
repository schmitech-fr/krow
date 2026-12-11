-- krow 0035: a template follows its repository unless it pins a commit (model.GitSource.Pinned).
--
-- 0 is "follows", and it is what every existing template gets: the v0.3.2 rule is that a template
-- tracks the repository it was authored from, as in AWX, and the revision each one copied at its last
-- save is replaced by the repository's own at the next start (follow.All in cmd/krow). The copy is
-- not rewritten here because the spec hash has to move with it, and SQL cannot compute that hash.
--
-- The one exception is a template whose repository declares no revision: it has nothing to follow, so
-- it keeps the revision it was saved with, pinned. Its form says so, and choosing Follow there is
-- refused until the repository names a revision.
ALTER TABLE definition ADD COLUMN git_pinned INTEGER NOT NULL DEFAULT 0;

UPDATE definition SET git_pinned = 1
WHERE code_kind = 'git' AND git_project_ref <> '' AND NOT EXISTS (
    SELECT 1 FROM project p
    WHERE p.namespace = definition.namespace AND p.name = definition.git_project_ref
      AND p.default_revision <> ''
);

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 35, unixepoch() * 1000);
