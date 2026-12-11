-- krow schema, component "krow", version 8: `https` becomes an egress mode.
--
-- krow:rebuild-table
--
-- Why a whole table for one string, again.
--
-- The egress modes changed shape: DNS became the floor under every policy (a pod that cannot
-- resolve names fails with errors that blame everything except the NetworkPolicy), and a new
-- `https` mode — DNS plus TCP 443 to public addresses — became the proportionate answer to "my
-- dependency install needs the internet", which used to be answered with allow-all. The mode is
-- mirrored here as a CHECK, deliberately, so a bug in the writer cannot persist a definition the
-- emitter is unable to render — and SQLite cannot widen a CHECK in place.
--
-- `deny-all` stays in the CHECK. It is the legacy value existing rows carry; model.Defaults
-- rewrites it to dns-only on the next save, and the emitter already treats the two identically.
-- Rewriting the rows here instead would change stored specs behind their spec hashes — a
-- migration quietly re-authoring every definition — so the data is left alone and the meaning
-- changed in exactly one place, the code.
--
-- Everything else about this file follows 0003_galaxy_manager.sql, which is the precedent: the
-- marker above makes sqlitex run it on a dedicated connection with foreign keys off (DROP TABLE
-- would otherwise cascade-delete every child row), restore them afterwards, and prove the
-- children still point at something with PRAGMA foreign_key_check. The DDL below must be a
-- faithful copy of the definition table as of version 7 — every column, in order, plus every
-- CHECK — with one value added to egress_mode.

CREATE TABLE definition_rebuilt (
    id           TEXT    NOT NULL PRIMARY KEY,   -- ULID
    name         TEXT    NOT NULL,               -- DNS-1123, immutable after create
    namespace    TEXT    NOT NULL,               -- where the emitted objects land
    display_name TEXT    NOT NULL DEFAULT '',
    description  TEXT    NOT NULL DEFAULT '',
    generation   INTEGER NOT NULL DEFAULT 1,
    spec_hash    TEXT    NOT NULL,
    suspend      INTEGER NOT NULL DEFAULT 0,

    code_kind          TEXT NOT NULL,            -- 'snippet'|'git'|'in-image'
    snippet_filename   TEXT,
    snippet_content    TEXT,
    git_url            TEXT,
    git_revision       TEXT,
    git_path           TEXT,
    git_entrypoint     TEXT,
    git_credentials_secret TEXT,                 -- Secret NAME only. No value column exists here.
    git_depth          INTEGER NOT NULL DEFAULT 1,

    runtime_kind  TEXT NOT NULL,                 -- 'catalog'|'custom-image'
    runtime_ref   TEXT,
    custom_image  TEXT,

    schedule_cron            TEXT,
    schedule_timezone        TEXT,
    concurrency_policy       TEXT    NOT NULL DEFAULT 'Forbid',
    starting_deadline_s      INTEGER,
    successful_history_limit INTEGER NOT NULL DEFAULT 3,
    failed_history_limit     INTEGER NOT NULL DEFAULT 3,

    backoff_limit            INTEGER NOT NULL DEFAULT 0,
    active_deadline_s        INTEGER,
    ttl_after_finished_s     INTEGER NOT NULL DEFAULT 86400,

    service_account TEXT NOT NULL,
    cpu_request     TEXT NOT NULL,
    cpu_limit       TEXT NOT NULL,
    memory_request  TEXT NOT NULL,
    memory_limit    TEXT NOT NULL,

    deps_manager    TEXT NOT NULL DEFAULT '',
    deps_cache_claim TEXT,

    -- The default changes with the floor: a row written without a mode now means dns-only,
    -- which is what the code writes anyway. deny-all remains accepted as the legacy value.
    egress_mode     TEXT NOT NULL DEFAULT 'dns-only',

    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,

    -- Added by version 2: which library entries this definition was authored from.
    git_project_ref    TEXT NOT NULL DEFAULT '',
    git_credential_ref TEXT NOT NULL DEFAULT '',

    -- Added by version 4: ownership. Kept as a plain column with no FK, as 0004 chose.
    organisation_id TEXT NOT NULL DEFAULT '',

    -- Added by version 6: the notification policy.
    notify_when   TEXT NOT NULL DEFAULT '',
    notify_target TEXT NOT NULL DEFAULT '',

    CHECK (code_kind IN ('snippet', 'git', 'in-image')),
    CHECK (runtime_kind IN ('catalog', 'custom-image')),
    CHECK (concurrency_policy IN ('Allow', 'Forbid', 'Replace')),
    -- The one change. `https` is DNS plus TCP 443 to public addresses.
    CHECK (egress_mode IN ('deny-all', 'dns-only', 'https', 'allow-all')),
    CHECK (deps_manager IN ('', 'pip', 'npm', 'go', 'gem', 'galaxy')),

    CHECK (code_kind <> 'snippet' OR (snippet_filename IS NOT NULL AND snippet_content IS NOT NULL)),
    CHECK (code_kind <> 'git'     OR (git_url IS NOT NULL AND git_revision IS NOT NULL)),
    CHECK (runtime_kind <> 'catalog'      OR runtime_ref IS NOT NULL),
    CHECK (runtime_kind <> 'custom-image' OR custom_image LIKE '%@sha256:%'),

    CHECK (snippet_content IS NULL OR length(CAST(snippet_content AS BLOB)) <= 921600),

    CHECK (ttl_after_finished_s >= 120)
) STRICT;

-- Named columns on both sides rather than SELECT *: a column added in a later version must be
-- carried across explicitly, and a mismatch should fail here rather than shift values silently
-- into the wrong columns.
INSERT INTO definition_rebuilt (
    id, name, namespace, display_name, description, generation, spec_hash, suspend,
    code_kind, snippet_filename, snippet_content, git_url, git_revision, git_path,
    git_entrypoint, git_credentials_secret, git_depth,
    runtime_kind, runtime_ref, custom_image,
    schedule_cron, schedule_timezone, concurrency_policy, starting_deadline_s,
    successful_history_limit, failed_history_limit,
    backoff_limit, active_deadline_s, ttl_after_finished_s,
    service_account, cpu_request, cpu_limit, memory_request, memory_limit,
    deps_manager, deps_cache_claim, egress_mode, created_at, updated_at,
    git_project_ref, git_credential_ref, organisation_id, notify_when, notify_target
)
SELECT
    id, name, namespace, display_name, description, generation, spec_hash, suspend,
    code_kind, snippet_filename, snippet_content, git_url, git_revision, git_path,
    git_entrypoint, git_credentials_secret, git_depth,
    runtime_kind, runtime_ref, custom_image,
    schedule_cron, schedule_timezone, concurrency_policy, starting_deadline_s,
    successful_history_limit, failed_history_limit,
    backoff_limit, active_deadline_s, ttl_after_finished_s,
    service_account, cpu_request, cpu_limit, memory_request, memory_limit,
    deps_manager, deps_cache_claim, egress_mode, created_at, updated_at,
    git_project_ref, git_credential_ref, organisation_id, notify_when, notify_target
FROM definition;

DROP TABLE definition;

ALTER TABLE definition_rebuilt RENAME TO definition;

-- The indexes go with the table, so they are recreated here. IF NOT EXISTS because the names
-- were freed by the DROP above and this must stay re-runnable if it ever fails halfway.
CREATE UNIQUE INDEX IF NOT EXISTS ux_definition_ns_name
    ON definition (namespace, name);
CREATE INDEX IF NOT EXISTS ix_definition_project_ref
    ON definition (git_project_ref);
CREATE INDEX IF NOT EXISTS ix_definition_git_credential_ref
    ON definition (git_credential_ref);
CREATE INDEX IF NOT EXISTS ix_definition_organisation
    ON definition (organisation_id);

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 8, unixepoch() * 1000);
