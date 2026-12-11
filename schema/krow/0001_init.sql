-- krow schema, component "krow", version 1. Lives in the same meta.db as the
-- archive schema but is applied as a separate migration component, because KubeCron
-- ships the archive tables and none of these.
--
-- Shape note: this is the SQL projection of internal/krow/model. Scalars are
-- columns, repeated fields are child tables keyed by (definition_id, name) — the
-- same key a CRD would declare as +listMapKey=name. The CHECK constraints are the
-- SQL mirror of what will become OpenAPI enums. Promotion to a CRD deletes these
-- tables; it does not reshape them.

-- ---------------------------------------------------------------------------
-- definition: the AWX Job Template. Flat, declarative, no derived state.
--
-- What is deliberately absent: last run status, next run time, applied/drifted
-- flags, missing-secret flags. All of that is DefinitionStatus, recomputed from the
-- informer caches and the archive on every read. Persisting it would put product
-- state on the critical path of a screen that must stay truthful when the product
-- has been down.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS definition (
    id           TEXT    NOT NULL PRIMARY KEY,   -- ULID
    name         TEXT    NOT NULL,               -- DNS-1123, immutable after create
    namespace    TEXT    NOT NULL,               -- where the emitted objects land
    display_name TEXT    NOT NULL DEFAULT '',
    description  TEXT    NOT NULL DEFAULT '',
    generation   INTEGER NOT NULL DEFAULT 1,
    spec_hash    TEXT    NOT NULL,
    suspend      INTEGER NOT NULL DEFAULT 0,

    -- axis 1: where the code comes from
    code_kind          TEXT NOT NULL,            -- 'snippet'|'git'|'in-image'
    snippet_filename   TEXT,
    snippet_content    TEXT,
    git_url            TEXT,
    git_revision       TEXT,                     -- pinned; validated as sha/tag, never a branch
    git_path           TEXT,
    git_entrypoint     TEXT,
    git_credentials_secret TEXT,                 -- Secret NAME only. No value column exists here.
    git_depth          INTEGER NOT NULL DEFAULT 1,

    -- axis 2: what executes it
    runtime_kind  TEXT NOT NULL,                 -- 'catalog'|'custom-image'
    runtime_ref   TEXT,                          -- catalog entry name
    custom_image  TEXT,                          -- repo@sha256:... ; tags rejected

    -- schedule: NULL means on-demand only
    schedule_cron            TEXT,
    schedule_timezone        TEXT,
    concurrency_policy       TEXT    NOT NULL DEFAULT 'Forbid',
    starting_deadline_s      INTEGER,
    successful_history_limit INTEGER NOT NULL DEFAULT 3,
    failed_history_limit     INTEGER NOT NULL DEFAULT 3,

    -- execution policy: every one of these is a Kubernetes field, enforced by
    -- Kubernetes. krow has no retry loop, no timer and no reaper.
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

    CHECK (code_kind IN ('snippet', 'git', 'in-image')),
    CHECK (runtime_kind IN ('catalog', 'custom-image')),
    CHECK (concurrency_policy IN ('Allow', 'Forbid', 'Replace')),
    CHECK (egress_mode IN ('deny-all', 'dns-only', 'allow-all')),
    CHECK (deps_manager IN ('', 'pip', 'npm', 'go', 'gem')),

    -- The tagged unions, enforced in SQL as well as in Validate. Belt and braces:
    -- a bug in the writer must not be able to persist a definition the emitter
    -- cannot render.
    CHECK (code_kind <> 'snippet' OR (snippet_filename IS NOT NULL AND snippet_content IS NOT NULL)),
    CHECK (code_kind <> 'git'     OR (git_url IS NOT NULL AND git_revision IS NOT NULL)),
    CHECK (runtime_kind <> 'catalog'      OR runtime_ref IS NOT NULL),
    CHECK (runtime_kind <> 'custom-image' OR custom_image LIKE '%@sha256:%'),

    -- 900 KiB, matching model.MaxSnippetBytes: the apiserver caps ConfigMap data at
    -- 1 MiB and the rest is object overhead. Rejected here too so the failure lands
    -- at save time with a size in the message, not hours later at apply time.
    CHECK (snippet_content IS NULL OR length(CAST(snippet_content AS BLOB)) <= 921600),

    -- ttl floor: the archiving watcher needs to see the pod terminate and stream its
    -- logs before the TTL controller deletes it. Not a guarantee, a floor below which
    -- the race stops being rare.
    CHECK (ttl_after_finished_s >= 120)
) STRICT;

-- Q0, and the uniqueness rule: one definition per name per namespace, because the
-- emitted CronJob is named from it and two definitions cannot own one object.
CREATE UNIQUE INDEX IF NOT EXISTS ux_definition_ns_name
    ON definition (namespace, name);

-- Q10, the secret-disappeared scan. The Secret informer delivers a DELETE carrying
-- only (namespace, name); this index turns "which definitions just broke?" into a
-- point lookup instead of a scan of every definition's secret list on every Secret
-- deletion in the namespace.
CREATE TABLE IF NOT EXISTS definition_secret_ref (
    definition_id TEXT    NOT NULL,
    name          TEXT    NOT NULL,          -- local alias, the list-map key
    ordinal       INTEGER NOT NULL,
    secret_name   TEXT    NOT NULL,
    secret_key    TEXT    NOT NULL,
    target        TEXT    NOT NULL,          -- 'env'|'file'
    env_name      TEXT,
    mount_path    TEXT,
    PRIMARY KEY (definition_id, name),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE,
    CHECK (target IN ('env', 'file')),
    CHECK (target <> 'env'  OR env_name IS NOT NULL),
    CHECK (target <> 'file' OR mount_path LIKE '/%')
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS ix_secret_ref_secret_name
    ON definition_secret_ref (secret_name);

-- Parameters: the AWX survey. Keyed by name, which is the CRD list-map key.
CREATE TABLE IF NOT EXISTS definition_parameter (
    definition_id TEXT    NOT NULL,
    name          TEXT    NOT NULL,
    ordinal       INTEGER NOT NULL,          -- form field order; presentation, not identity
    type          TEXT    NOT NULL,
    description   TEXT    NOT NULL DEFAULT '',
    required      INTEGER NOT NULL DEFAULT 0,
    default_value TEXT    NOT NULL DEFAULT '',
    PRIMARY KEY (definition_id, name),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE,
    CHECK (type IN ('string', 'int', 'bool', 'choice')),
    CHECK (required IN (0, 1))
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS definition_parameter_option (
    definition_id  TEXT    NOT NULL,
    parameter_name TEXT    NOT NULL,
    ordinal        INTEGER NOT NULL,
    value          TEXT    NOT NULL,
    PRIMARY KEY (definition_id, parameter_name, ordinal),
    FOREIGN KEY (definition_id, parameter_name)
        REFERENCES definition_parameter (definition_id, name) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- Non-secret environment. Separate from parameters because these are fixed by the
-- author and never prompted for at launch.
CREATE TABLE IF NOT EXISTS definition_env (
    definition_id TEXT    NOT NULL,
    name          TEXT    NOT NULL,
    ordinal       INTEGER NOT NULL,
    value         TEXT    NOT NULL,
    PRIMARY KEY (definition_id, name),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- Dependencies, explicit and never inferred. One row per requirement, because they
-- become individual argv elements and joining them into a string is exactly the bug
-- that turns a version specifier into a shell token.
CREATE TABLE IF NOT EXISTS definition_dependency (
    definition_id TEXT    NOT NULL,
    ordinal       INTEGER NOT NULL,
    requirement   TEXT    NOT NULL,
    PRIMARY KEY (definition_id, ordinal),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- Command/args override, one argv element per row. kind separates the two lists.
CREATE TABLE IF NOT EXISTS definition_argv (
    definition_id TEXT    NOT NULL,
    kind          TEXT    NOT NULL,          -- 'command'|'args'
    ordinal       INTEGER NOT NULL,
    token         TEXT    NOT NULL,
    PRIMARY KEY (definition_id, kind, ordinal),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE,
    CHECK (kind IN ('command', 'args'))
) STRICT, WITHOUT ROWID;

-- Egress allowances for the emitted NetworkPolicy. CIDR-based, because vanilla
-- NetworkPolicy cannot express FQDN egress and a hostname column would produce a
-- policy that does not do what the form says.
--
-- Two tables rather than one, because NetworkPolicy's `to` and `ports` are two
-- independent lists whose effect is their cross product. A single table with cidr
-- and port on the same row cannot represent "two CIDRs, two ports": flattening it
-- gives four rows that read back as four CIDR/port pairs, and the emitted policy
-- would be a different policy from the one that was authored.
CREATE TABLE IF NOT EXISTS definition_egress_cidr (
    definition_id TEXT    NOT NULL,
    ordinal       INTEGER NOT NULL,
    cidr          TEXT    NOT NULL,
    PRIMARY KEY (definition_id, ordinal),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS definition_egress_port (
    definition_id TEXT    NOT NULL,
    ordinal       INTEGER NOT NULL,
    protocol      TEXT    NOT NULL DEFAULT 'TCP',
    port          INTEGER NOT NULL,
    -- Set for a range; NULL for a single port, matching NetworkPolicyPort.endPort.
    end_port      INTEGER,
    PRIMARY KEY (definition_id, ordinal),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE,
    CHECK (protocol IN ('TCP', 'UDP', 'SCTP')),
    CHECK (port BETWEEN 1 AND 65535),
    CHECK (end_port IS NULL OR end_port BETWEEN port AND 65535)
) STRICT, WITHOUT ROWID;

-- ---------------------------------------------------------------------------
-- execution_parameter: the values one occurrence actually ran with.
--
-- No foreign key to execution, on purpose. The archive is a shared component and
-- must remain droppable and re-creatable independently; more importantly the row is
-- written by the watcher from a pod annotation, and the watcher must be able to
-- archive an occurrence of a CronJob applied months ago whose definition has since
-- been deleted. A cascade would be a lie about who owns what.
--
-- Values are stored in clear. They are already visible in the pod spec to anyone
-- who can read the namespace, so this adds no exposure — but it is why the UI says,
-- at the point of declaring a parameter, that parameters are not secrets.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS execution_parameter (
    execution_id TEXT NOT NULL,
    name         TEXT NOT NULL,
    value        TEXT NOT NULL,
    PRIMARY KEY (execution_id, name)
) STRICT, WITHOUT ROWID;

-- ---------------------------------------------------------------------------
-- runtime_digest_proposal: the refresh mechanism proposes, it never applies.
--
-- A newer digest on a tracked tag lands here and shows up in the UI as a suggestion.
-- Adopting it means editing the catalog file, which is data the operator owns and
-- which krow only ever reads. There is no code path that writes a catalog file.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS runtime_digest_proposal (
    runtime_name    TEXT    NOT NULL,
    proposed_digest TEXT    NOT NULL,
    current_digest  TEXT    NOT NULL,
    tag             TEXT    NOT NULL DEFAULT '',
    observed_at     INTEGER NOT NULL,
    state           TEXT    NOT NULL DEFAULT 'open',
    PRIMARY KEY (runtime_name, proposed_digest),
    CHECK (state IN ('open', 'dismissed', 'adopted'))
) STRICT, WITHOUT ROWID;

-- The only listing is "show me open proposals", over a table with one row per
-- runtime per unseen digest — tens at worst. Partial index anyway because it is
-- free at this size and makes the badge count a covered lookup.
CREATE INDEX IF NOT EXISTS ix_proposal_open
    ON runtime_digest_proposal (observed_at DESC)
    WHERE state = 'open';

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 1, unixepoch() * 1000);

-- ---------------------------------------------------------------------------
-- The library: what a user registers BEFORE authoring a job.
--
-- AWX's Project and Credential, with AWX's subsystems left out. Both are
-- configuration rather than execution state: by the time a job runs, whatever they
-- contributed has been copied into the emitted manifest. Dropping both tables would
-- not stop a single scheduled job, which is why they may live here at all.
-- ---------------------------------------------------------------------------

-- A registered git repository. Entirely non-secret, which is why it is a plain table
-- here and a ConfigMap in the cluster: the credential it points at is the only part
-- that needs a Secret.
CREATE TABLE IF NOT EXISTS project (
    id              TEXT    NOT NULL PRIMARY KEY,
    name            TEXT    NOT NULL,
    namespace       TEXT    NOT NULL,
    display_name    TEXT    NOT NULL DEFAULT '',
    description     TEXT    NOT NULL DEFAULT '',
    url             TEXT    NOT NULL,
    -- May be a branch: this is a starting point a human picks from, not something
    -- that gets executed. The definition it pre-fills still requires a pinned
    -- revision, which is where the guarantee has to hold.
    default_revision   TEXT NOT NULL DEFAULT '',
    default_path       TEXT NOT NULL DEFAULT '',
    default_entrypoint TEXT NOT NULL DEFAULT '',
    -- The credential's name, not its id: a name is what the user sees, and a
    -- dangling reference must be reported rather than silently satisfied.
    credential_ref  TEXT    NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,
    UNIQUE (namespace, name)
) STRICT, WITHOUT ROWID;

-- A pointer to material krow never reads.
--
-- Note what this table cannot hold: there is no value column, and no nullable blob
-- that could become one. That is the same property model.SecretRef has, applied to
-- storage — "krow never stores a secret value" is enforced by there being nowhere to
-- put one, not by remembering not to.
CREATE TABLE IF NOT EXISTS credential (
    id           TEXT    NOT NULL PRIMARY KEY,
    name         TEXT    NOT NULL,
    namespace    TEXT    NOT NULL,
    display_name TEXT    NOT NULL DEFAULT '',
    description  TEXT    NOT NULL DEFAULT '',
    type         TEXT    NOT NULL,
    -- The Kubernetes Secret holding the values: either one krow created once, or one
    -- that already existed and is merely referenced.
    secret_name  TEXT    NOT NULL,
    -- Whether krow created it. Changes what deleting the credential means: krow
    -- deletes a Secret it made and leaves alone one it merely pointed at.
    managed      INTEGER NOT NULL DEFAULT 0,
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL,
    UNIQUE (namespace, name),
    CHECK (type IN ('git-token', 'git-ssh', 'generic')),
    CHECK (managed IN (0, 1))
) STRICT, WITHOUT ROWID;

-- The key NAMES inside the Secret, so the form can offer them without reading it.
-- Names only. A value here would be the one thing this whole design exists to avoid.
CREATE TABLE IF NOT EXISTS credential_key (
    credential_id TEXT    NOT NULL,
    ordinal       INTEGER NOT NULL,
    key_name      TEXT    NOT NULL,
    PRIMARY KEY (credential_id, ordinal),
    FOREIGN KEY (credential_id) REFERENCES credential (id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- Q11: "which definitions break if this credential's Secret disappears?" — the same
-- question ix_secret_ref_secret_name answers from the other direction.
CREATE INDEX IF NOT EXISTS ix_credential_secret_name ON credential (secret_name);
