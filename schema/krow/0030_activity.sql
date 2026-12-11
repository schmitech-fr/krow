-- The Activity Stream: who changed what, when, through the screens, the API's writes and the forge
-- webhooks. History, like the execution archive — written after a change has happened, never read on a
-- job's path — so it is the kind of state the product may keep.
--
-- No request body is stored, ever: a body can carry key material (a credential rotation, a password),
-- and the row says what was done and to which object, not with which values.
CREATE TABLE IF NOT EXISTS activity (
    id          TEXT    PRIMARY KEY,   -- ULID: sorts by time
    at          INTEGER NOT NULL,      -- unix millis
    actor       TEXT    NOT NULL,      -- account name, "<engine> webhook", or "" with authentication off
    action      TEXT    NOT NULL,      -- the route pattern, e.g. "POST /jobs/{name}/launch"
    kind        TEXT    NOT NULL,      -- template, credential, inventory, repository, account, organisation
    object      TEXT    NOT NULL,      -- the object's name at the time
    path        TEXT    NOT NULL,      -- the request path, for the link
    status      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_activity_at ON activity (at DESC, id DESC);

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 30, unixepoch() * 1000);
