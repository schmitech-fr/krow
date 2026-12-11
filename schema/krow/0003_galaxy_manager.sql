-- krow schema, component "krow", version 3: `galaxy` becomes a dependency manager.
--
-- krow:rebuild-table
--
-- Why a whole table for one string.
--
-- Ansible collections install with `ansible-galaxy collection install`, which is the same shape
-- as pip and npm: a list of requirements passed verbatim as argv to an init container. So galaxy
-- belongs in DependencyManager — and DependencyManager is mirrored here as a CHECK constraint,
-- deliberately, so that a bug in the writer cannot persist a definition the emitter is unable to
-- render.
--
-- SQLite cannot alter a CHECK. The only way to widen one is to build a new table, copy the rows,
-- drop the old one and rename — and *that* is where this becomes delicate. With foreign keys
-- enabled, DROP TABLE performs an implicit DELETE, which fires ON DELETE CASCADE on all eight
-- child tables. A migration whose entire purpose is to accept one more string would silently
-- delete every parameter, environment variable, secret reference, dependency, argv token and
-- egress rule of every definition in the archive.
--
-- Hence the marker above: sqlitex.Migrate runs this file on a dedicated connection with foreign
-- keys off, restores them afterwards, and runs PRAGMA foreign_key_check to prove the children
-- still point at something. See applyRebuild, and TestGalaxyMigrationKeepsEveryChildRow, which
-- fails if this file loses a single row.
--
-- The DDL below must stay a faithful copy of the definition table as of version 2 — every
-- column, in order, plus every CHECK — with one value added to deps_manager. It is verified
-- against the live schema by test rather than by reading: the columns are compared before and
-- after, so a transcription slip fails the build instead of quietly dropping a column.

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

    egress_mode     TEXT NOT NULL DEFAULT 'deny-all',

    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,

    -- Added by version 2: which library entries this definition was authored from.
    git_project_ref    TEXT NOT NULL DEFAULT '',
    git_credential_ref TEXT NOT NULL DEFAULT '',

    CHECK (code_kind IN ('snippet', 'git', 'in-image')),
    CHECK (runtime_kind IN ('catalog', 'custom-image')),
    CHECK (concurrency_policy IN ('Allow', 'Forbid', 'Replace')),
    CHECK (egress_mode IN ('deny-all', 'dns-only', 'allow-all')),
    -- The one change. `galaxy` is ansible-galaxy installing collections and roles.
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
    git_project_ref, git_credential_ref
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
    git_project_ref, git_credential_ref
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

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 3, unixepoch() * 1000);
