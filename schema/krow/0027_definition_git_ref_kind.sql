-- krow 0027: a definition keeps whether its revision is a commit or a branch to follow.
--
-- GitSource.RefKind had no column, so it was dropped on the way into the table and read back empty.
-- A job following `main` was then validated as a commit: adding a schedule to it was refused with
-- "looks like a branch", and the hash of the spec as read back differed from the hash recorded when
-- it was saved. Nothing downstream of the validator reads the field, which is why jobs kept running.
--
-- '' means commit, as it does on project.default_ref_kind, and no CHECK for the reason 0023 gives.
ALTER TABLE definition ADD COLUMN git_ref_kind TEXT NOT NULL DEFAULT '';

-- The kind that was lost can be recovered for most rows. The first half is exactly the test
-- model.looksLikeBranch applies: the validator only lets such a revision through as a branch, so a
-- row holding one was a branch when it was saved. The second half catches a branch with an unremarkable
-- name, by the repository it was copied from. Anything else stays '', which still validates, as a tag
-- does: a wrong guess here would turn a pinned job into a moving one, so this does not guess further.
UPDATE definition SET git_ref_kind = 'branch'
WHERE code_kind = 'git' AND (
    lower(git_revision) IN ('main', 'master', 'develop', 'trunk', 'head')
    OR (instr(git_revision, '/') > 0 AND substr(git_revision, 1, 1) <> 'v')
    OR EXISTS (
        SELECT 1 FROM project p
        WHERE p.namespace = definition.namespace AND p.name = definition.git_project_ref
          AND p.default_ref_kind = 'branch' AND p.default_revision = definition.git_revision
    )
);

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 27, unixepoch() * 1000);
