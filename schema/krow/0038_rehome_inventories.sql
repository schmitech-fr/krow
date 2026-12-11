-- krow 0038: inventories left behind by a deleted organisation go to the default one (BUG-36).
--
-- DeleteOrganisation moved definitions, credentials and repositories to the default organisation and
-- forgot inventories, owned since 0017 with no foreign key. Those rows point at an organisation that
-- no longer exists, so no member's scope admits them and only an administrator still sees them. The
-- code now moves all four kinds; this repairs what the old code already left behind.
--
-- Only orphans are touched: a row whose organisation exists is left as it is. Keyed on the default's
-- name, as 0007 is, and skipped if there is none: NULL would break NOT NULL, and an orphan is better
-- than a failed upgrade.
UPDATE inventory
SET organisation_id = (SELECT id FROM organisation WHERE name = 'default')
WHERE organisation_id NOT IN (SELECT id FROM organisation)
  AND EXISTS (SELECT 1 FROM organisation WHERE name = 'default');

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 38, unixepoch() * 1000);
