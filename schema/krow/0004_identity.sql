-- krow schema, component "krow", version 4: local accounts, organisations, roles, sessions.
--
-- This migration reverses a documented position, and the reversal is worth stating here
-- because a future reader will find the old sentence in git history. README.md and the Helm
-- chart said authentication belongs in front of the product, not inside it — "the alternative
-- is krow growing users, sessions and a password store, none of which it should own when the
-- cluster already has an identity system". That was a defensible call and it has been changed
-- deliberately by the owner: krow now has its own accounts, because "who may launch this job"
-- and "who may read this credential" are product questions that a reverse proxy in front
-- cannot answer.
--
-- It still passes the gate every change passes. Ask it: if the product is switched off, must
-- this behaviour keep working? No. A CronJob already in the cluster fires whether or not anyone
-- can log in, and the tripwire — never persist state on the critical path of a running job — is
-- untouched: nothing here is read while a job runs. Authorisation gates *authoring*, and
-- authoring is the product.
--
-- What is deliberately NOT here:
--   * no password reset tokens, no email verification, no "remember me" — each is a second
--     credential path to get wrong, and an operator who has lost the admin password has
--     kubectl.
--   * no permission table. Roles are a closed set mirrored as a CHECK, the same technique the
--     rest of this schema uses for enums, because a permission matrix nobody can enumerate is
--     a permission matrix nobody can review.

-- ---------------------------------------------------------------------------
-- organisation: the scope roles are inherited on.
--
-- A new concept rather than a reuse of `project`, and that is a naming decision made on
-- purpose: `project` already means "a registered git repository" everywhere in this codebase
-- and in the UI. Overloading it would have made "the project's members" and "the project's
-- clone URL" the same word for two unrelated things — a collision that gets more expensive
-- every month it survives.
--
-- An organisation owns definitions, credentials and repositories. A membership grants a role
-- inside one. This is AWX's Organization with AWX's Teams left out: a team is an indirection
-- that only pays for itself past a few dozen users, and it can be added later without
-- rewriting this table.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS organisation (
    -- id is a ULID, like every other id here: k-sortable, and safe to expose in a URL.
    id           TEXT    NOT NULL PRIMARY KEY,
    -- name is the DNS-label handle used in URLs and in emitted label values. Unique.
    name         TEXT    NOT NULL,
    display_name TEXT    NOT NULL DEFAULT '',
    description  TEXT    NOT NULL DEFAULT '',
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL
) STRICT;

CREATE UNIQUE INDEX IF NOT EXISTS ux_organisation_name ON organisation (name);

-- ---------------------------------------------------------------------------
-- account: one local login, or one identity federated from an OIDC provider.
--
-- Both live in one table with a `source` discriminator rather than in two, because every
-- authorisation query has to answer "what may this person do" without caring where they
-- authenticated. Two tables would mean every join written twice and one of them eventually
-- forgotten — which is how an SSO user ends up bypassing a check that local users pass.
--
-- password_hash is empty for source='oidc'. That is not a nullable-versus-empty quibble: an
-- OIDC identity with no local password must be impossible to log into locally, and the login
-- path refuses an empty hash outright rather than comparing against one.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS account (
    id            TEXT    NOT NULL PRIMARY KEY,
    -- username is what is typed at the login form, or the OIDC subject's preferred handle.
    username      TEXT    NOT NULL,
    display_name  TEXT    NOT NULL DEFAULT '',
    email         TEXT    NOT NULL DEFAULT '',

    source        TEXT    NOT NULL DEFAULT 'local',
    -- password_hash is the full encoded verifier: algorithm, cost, salt and digest in one
    -- string, so the cost can be raised later without a migration and an old hash still
    -- verifies. Never a bare digest.
    password_hash TEXT    NOT NULL DEFAULT '',

    -- role is the *global* role. Organisation roles live in membership; this one is what an
    -- account can do outside any organisation, and it is how the first admin exists before
    -- there is an organisation to belong to.
    role          TEXT    NOT NULL DEFAULT 'viewer',

    -- disabled rather than deleted: an account that authored a definition is referenced by
    -- the history, and deleting the row would leave the archive naming an author nobody can
    -- look up. Disabling revokes access and keeps the attribution.
    disabled      INTEGER NOT NULL DEFAULT 0,

    -- must_change_password marks a seeded or reset credential. The demo's admin/admin is the
    -- reason it exists: a well-known password must be impossible to leave in place silently.
    must_change_password INTEGER NOT NULL DEFAULT 0,

    last_login_at INTEGER,
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL,

    CHECK (source IN ('local', 'oidc')),
    -- The closed set of global roles, mirrored from model.Role. Widening it means rebuilding
    -- this table — see sqlitex.RebuildMarker and schema/krow/0003_galaxy_manager.sql for what
    -- that costs and how to do it safely.
    CHECK (role IN ('admin', 'author', 'operator', 'viewer')),
    CHECK (disabled IN (0, 1)),
    CHECK (must_change_password IN (0, 1)),
    -- A local account with no verifier could never authenticate; refusing it in the schema
    -- means no code path can create one by forgetting to hash.
    CHECK (source <> 'local' OR password_hash <> '')
) STRICT;

-- Usernames are compared case-insensitively at login, so uniqueness has to be enforced the
-- same way — otherwise "Admin" and "admin" are two accounts and the second one is a
-- privilege-escalation waiting to be discovered.
CREATE UNIQUE INDEX IF NOT EXISTS ux_account_username ON account (lower(username));

-- ---------------------------------------------------------------------------
-- membership: an account's role inside one organisation.
--
-- The effective role is the *stronger* of the global role and the membership role, computed in
-- Go rather than in SQL (see model.Role.AtLeast). Stronger rather than "membership overrides":
-- an admin must not lose admin by being added to an organisation as a viewer, which is the
-- kind of surprise that gets worked around by giving everyone admin.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS membership (
    account_id      TEXT    NOT NULL,
    organisation_id TEXT    NOT NULL,
    role            TEXT    NOT NULL,
    created_at      INTEGER NOT NULL,

    PRIMARY KEY (account_id, organisation_id),
    FOREIGN KEY (account_id)      REFERENCES account (id)      ON DELETE CASCADE,
    FOREIGN KEY (organisation_id) REFERENCES organisation (id) ON DELETE CASCADE,
    CHECK (role IN ('admin', 'author', 'operator', 'viewer'))
) STRICT, WITHOUT ROWID;

-- "Who is in this organisation?" — the members list. The primary key already serves
-- "which organisations is this account in?".
CREATE INDEX IF NOT EXISTS ix_membership_organisation ON membership (organisation_id);

-- ---------------------------------------------------------------------------
-- session: server-side sessions, keyed by a hash of the cookie value.
--
-- Server-side rather than a signed stateless cookie, for one reason that outweighs the extra
-- table: revocation. Disabling an account or logging out has to end access *now*, and a
-- self-contained token stays valid until it expires no matter what the database says.
--
-- The stored column is a SHA-256 of the cookie value, not the value itself. The database is
-- the thing most likely to be copied — a backup, a `kubectl cp`, an operator debugging with
-- the sqlite CLI — and a table of live session tokens is a table of usable credentials. A
-- hash makes a leaked backup useless for impersonation, and the lookup is still a single
-- indexed equality.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS session (
    -- token_hash is hex(sha256(cookie value)). Primary key: the lookup on every request.
    token_hash  TEXT    NOT NULL PRIMARY KEY,
    account_id  TEXT    NOT NULL,
    created_at  INTEGER NOT NULL,
    -- expires_at is absolute. Checked in SQL on read as well as swept, so an expired row that
    -- has not been swept yet is still not usable.
    expires_at  INTEGER NOT NULL,
    -- last_seen_at drives idle expiry and is the only column written on a normal request. It
    -- is why this table is not WITHOUT ROWID: it is updated far more often than it is
    -- inserted.
    last_seen_at INTEGER NOT NULL,
    -- Recorded for the account's own "where am I logged in" list and for an audit trail. Not
    -- used for validation: pinning a session to an IP breaks every mobile client and every
    -- egress NAT, and pinning to a User-Agent breaks on browser update.
    user_agent  TEXT    NOT NULL DEFAULT '',
    ip          TEXT    NOT NULL DEFAULT '',
    -- csrf_token is bound to the session and embedded in every form. Stored in clear because
    -- it is not a credential on its own: it is only useful to someone who already has the
    -- session cookie, which is the entire point of the pattern.
    csrf_token  TEXT    NOT NULL,

    FOREIGN KEY (account_id) REFERENCES account (id) ON DELETE CASCADE
) STRICT;

-- The sweep, and the "log out everywhere" path when an account is disabled.
CREATE INDEX IF NOT EXISTS ix_session_account ON session (account_id);
CREATE INDEX IF NOT EXISTS ix_session_expires ON session (expires_at);

-- ---------------------------------------------------------------------------
-- Ownership: which organisation a definition, credential or repository belongs to.
--
-- Nullable-as-empty, like git_project_ref in version 2: '' means "not owned by any
-- organisation", which is a real state for everything that existed before this migration and
-- for a single-team install that never creates one. The authorisation rule reads it as
-- "visible to anyone with the matching global role", so an upgrade does not hide every
-- existing definition from its own author.
-- ---------------------------------------------------------------------------
ALTER TABLE definition ADD COLUMN organisation_id TEXT NOT NULL DEFAULT '';
ALTER TABLE credential ADD COLUMN organisation_id TEXT NOT NULL DEFAULT '';
ALTER TABLE project    ADD COLUMN organisation_id TEXT NOT NULL DEFAULT '';

-- The scoped list queries: "every definition in this organisation".
CREATE INDEX IF NOT EXISTS ix_definition_organisation ON definition (organisation_id);
CREATE INDEX IF NOT EXISTS ix_credential_organisation ON credential (organisation_id);
CREATE INDEX IF NOT EXISTS ix_project_organisation    ON project (organisation_id);

-- The ledger entry. Without it Migrate cannot skip this file on the next start, and the
-- ALTER TABLE statements above — which have no IF NOT EXISTS form — fail on the second boot as
-- a crash loop. That is exactly the failure the version-aware skip was introduced to prevent,
-- and forgetting this line is the one way to reintroduce it.
INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 4, unixepoch() * 1000);
