-- A parameter that is never asked at launch (model.ParameterSpec.Hidden): a fixed value, shown on the
-- form as an Ansible variable. In the spec, so in the hash, like every other parameter column.
ALTER TABLE definition_parameter ADD COLUMN hidden INTEGER NOT NULL DEFAULT 0;

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 36, unixepoch() * 1000);
