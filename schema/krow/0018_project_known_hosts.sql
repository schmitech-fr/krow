-- krow schema, component "krow", version 18: the forge's host key, on the repository.
--
-- Two nullable-with-default columns, no CHECK, no children — a plain ALTER and not a rebuild.
-- Compare 0017, which paid the full ceremony because it narrowed an enum.
--
-- Why here and not on the credential.
--
-- Migration 0017 took known_hosts off credentials entirely, on the grounds that a credential's value
-- is written once and can never be read back, so a file keyed on the wrong name is a failure no
-- screen can explain. That was right, and it left one hole: a clone over ssh:// also verifies a host
-- key, and the clone container runs with StrictHostKeyChecking=yes. Every ssh clone would have
-- failed, with the same unexplainable message, for the same reason.
--
-- The answer is the same rule applied one layer out — **the object that knows the host carries the
-- key for it**. An inventory knows the addresses a play connects to. A repository knows the forge it
-- clones from, and model.CloneHost derives that string from the URL rather than asking for it, which
-- is what makes the entry correctly keyed by construction. A credential knows neither, which is why
-- it was the wrong home for both.
--
-- Not a secret, so not in a Secret: a host key is public by construction, since every client is
-- handed one on connect. Living here means it is mirrored into the project's ConfigMap with the rest
-- of the spec, can be shown back on the form, and can be checked against the URL it is supposed to
-- vouch for — none of which was possible while it sat in a Secret.
--
-- Existing rows get ''. For an https repository that is correct and permanent. For an ssh one it is
-- the state the form now refuses: the next save asks for the host key, and Scan hosts fills it in.
-- Deliberately not backfilled from anywhere — there is nowhere to backfill it *from*, since the only
-- previous copy was inside a Secret krow cannot read.
ALTER TABLE project ADD COLUMN known_hosts TEXT NOT NULL DEFAULT '';

-- When it was fetched, in milliseconds, or NULL for one that was pasted or never scanned. Shown
-- rather than enforced, exactly as on an inventory: how stale a host key may be is a judgement about
-- somebody else's forge, and an expiry invented here would refuse clones on an arbitrary number.
ALTER TABLE project ADD COLUMN host_keys_scanned_at INTEGER;

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 18, unixepoch() * 1000);
