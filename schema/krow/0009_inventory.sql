-- krow schema, component "krow", version 9: the Ansible inventory.
--
-- A definition can carry the host list its play runs against, as the file the author would have
-- written. One nullable-ish column, no CHECK, no children — so this is a plain ALTER and not a
-- rebuild: compare 0003 and 0008, which each paid the full rebuild ceremony for widening a CHECK.
--
-- The column stores the *content only*. The addresses the hosts resolve to are deliberately not
-- stored anywhere: they are computed at apply time so the NetworkPolicy follows the hosts while
-- the spec hash follows the intent — a DNS change must not read as somebody having edited the
-- definition.
ALTER TABLE definition ADD COLUMN inventory TEXT NOT NULL DEFAULT '';

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 9, unixepoch() * 1000);
