-- krow schema, component "krow", version 15: which hosts a credential's known_hosts vouches for.
--
-- A new child table and no CHECK anywhere near it, so this is a plain CREATE and not a rebuild —
-- compare 0003, 0005 and 0010, which each paid the rebuild ceremony for widening an enum.
--
-- What goes in here and why it is not a secret. krow never reads back a value it wrote, which is
-- exactly why "Host key verification failed" was a failure with no cause visible anywhere in the
-- product: the known_hosts is in a Secret and no screen can ever show that it is keyed on the wrong
-- name. The fix is not to start reading the Secret. It is to record, at the one boundary where the
-- bytes are visible, the non-secret fact the file asserts — the host patterns. A host key is public
-- by construction, since every client receives it on connect, so nothing confidential lands here.
--
-- The pattern field is stored verbatim, one row per known_hosts entry rather than one per host.
-- `*.example.com,!bastion.example.com` means something different from those two patterns held
-- apart, and splitting the comma list would silently turn an exclusion into a permission.
--
-- An empty pattern set is meaningful and is not the same as "covers nothing": every credential
-- registered before this migration has one, and model.HostsWithoutHostKey reports that case as
-- "cannot tell" so a definition that works today is not refused on its next save.
CREATE TABLE IF NOT EXISTS credential_host_pattern (
    credential_id TEXT    NOT NULL,
    ordinal       INTEGER NOT NULL,
    -- The host field of one entry, as written: a comma-separated pattern list, or OpenSSH's
    -- `|1|salt|hash` hashed spelling, which is the default on Debian and Ubuntu.
    pattern       TEXT    NOT NULL,
    PRIMARY KEY (credential_id, ordinal),
    FOREIGN KEY (credential_id) REFERENCES credential (id) ON DELETE CASCADE
);

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 15, unixepoch() * 1000);
