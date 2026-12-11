-- krow 0039: an inventory may take its hosts from a file in a library repository (model.InventorySource).
--
-- Two columns, both '' for an inventory that holds its own list, which is every row this migration
-- finds: nothing existing changes, and no CronJob is re-applied. The file itself is not stored here.
-- The repository's sync Job writes it into the repository's ConfigMap and krow reads it from there, so
-- this table never holds a copy that could disagree with the repository.

ALTER TABLE inventory ADD COLUMN source_project TEXT NOT NULL DEFAULT '';
ALTER TABLE inventory ADD COLUMN source_path    TEXT NOT NULL DEFAULT '';

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 39, unixepoch() * 1000);
