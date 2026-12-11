-- archive 0002: record the commit an occurrence actually checked out.
--
-- Until now the archive could say which definition ran and which spec hash produced it, but not
-- which code that was, because a definition was required to pin a commit and the pin was assumed
-- to be the answer. A source may now follow a branch, so the pin is no longer always an answer —
-- and for a scheduled occurrence krow is not running and could not have resolved one anyway.
--
-- The value is read back from the clone container's own output (emit.MarkerRevision), so it is
-- what Kubernetes actually did rather than what krow intended. That is also why it is nullable
-- in effect: a run with no git source, one whose output was never captured, and every run
-- archived before this migration all legitimately have nothing to say here.
--
-- DEFAULT '' rather than NULL for the same reason spec_hash is: every other text column on this
-- table treats "not known" as the empty string, and one column disagreeing means every reader
-- has to remember which.
ALTER TABLE execution ADD COLUMN git_revision TEXT NOT NULL DEFAULT '';

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('archive', 2, unixepoch() * 1000);
