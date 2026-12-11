-- krow schema, component "krow", version 20: the forges krow talks to, and polling.
--
-- A new table plus one column on `definition`. Both are additions, so this is a plain migration and
-- not a rebuild — see 0003 for what widening a CHECK costs instead.
--
-- What this table deliberately does NOT hold: a token. `token_env` is the *name* of an environment
-- variable, never its value, because krow neither stores nor reads a secret and an API token it had
-- to read to make a call would be the first exception. It also holds no organisation: a connection
-- decides where krow's own outbound requests go, which is operator configuration in the same
-- category as the runtime catalogue, not tenant data.
--
-- And it records nothing about past polls. The commit last seen on a branch lives in the poller's
-- memory for the life of the process and nowhere else: a `last_seen` table would be state on the
-- critical path of a launch, which is the tripwire in docs/DESIGN.md.
CREATE TABLE IF NOT EXISTS forge_connection (
    id           TEXT    NOT NULL PRIMARY KEY,
    name         TEXT    NOT NULL,
    namespace    TEXT    NOT NULL,
    display_name TEXT    NOT NULL DEFAULT '',
    description  TEXT    NOT NULL DEFAULT '',
    engine       TEXT    NOT NULL,
    api_base_url TEXT    NOT NULL,
    -- The web hostnames this connection answers for, one per line. A child table would be a join
    -- for a list that is read whole, every time, and never queried by element.
    hosts        TEXT    NOT NULL DEFAULT '',
    token_env    TEXT    NOT NULL DEFAULT '',
    -- Seconds. 0 means krow never asks this forge anything on a timer, which is the default.
    poll_seconds INTEGER NOT NULL DEFAULT 0,
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL,
    UNIQUE (namespace, name),
    CHECK (engine IN ('github', 'gitlab', 'bitbucket')),
    CHECK (poll_seconds >= 0)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS ix_forge_connection_engine ON forge_connection (engine);

-- Ask the forge what the watched refs point at, instead of waiting for a delivery.
--
-- 0 is the default and is what every existing row means. Turning it on requires trigger_follow_ref
-- and at least one ref that is a name rather than a pattern — there is nothing to ask a forge about
-- `release/*` — which model.TriggerSpec.Validate enforces, because a poll that silently watches
-- nothing is the failure this product refuses to ship.
ALTER TABLE definition ADD COLUMN trigger_poll INTEGER NOT NULL DEFAULT 0;

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 20, unixepoch() * 1000);
