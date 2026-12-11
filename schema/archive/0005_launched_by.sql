-- Who launched a run, recorded by the archiving watcher from the pod's krow.dev/launched-by
-- annotation. Empty for a scheduled occurrence and for every row written before this column existed:
-- "nobody we know of", which is what those rows can honestly say.
ALTER TABLE execution ADD COLUMN launched_by TEXT NOT NULL DEFAULT '';

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('archive', 5, unixepoch() * 1000);
