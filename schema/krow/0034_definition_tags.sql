-- A template's labels (model.ObjectMeta.Tags), newline-separated, sorted. On the envelope, like
-- managed_by: grouping a template changes nothing it does, so the column is not in the spec hash.
ALTER TABLE definition ADD COLUMN tags TEXT NOT NULL DEFAULT '';

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 34, unixepoch() * 1000);
