-- krow schema, component "krow", version 12: the per-host summary, and the options a run used.
--
-- Two more children of `execution`, sitting beside execution_parameter and written by the same
-- watcher from the same source of truth — the pod, and the bytes it printed. Plain DDL: nothing to
-- widen, nothing to rebuild.
--
-- Both belong to the *krow* component while `execution` belongs to *archive*, which is why neither
-- declares a foreign key. That is the rule audit INFRA-4 established: the archive schema is shared
-- with KubeCron and must not reference tables that deployment does not have. The consequence is that
-- Store.DeleteExecutionsBefore deletes these explicitly, children first, and a table added here and
-- forgotten there leaks rows no later pass can find.
--
-- ---------------------------------------------------------------------------
-- execution_host_result: what a play did, per host.
--
-- The gap this closes is the largest perceived one against AWX. A run over two hundred hosts has two
-- hundred outcomes and krow stored one — Succeeded or Failed — while Ansible had printed four
-- numbers per host at the end of the log. What people read after such a run is that table, not forty
-- thousand lines.
--
-- It costs the razor nothing, and that is why it is here rather than on the list of things krow does
-- not do. The recap is *in the log*, the log is the past, and archiving is pure product: no state on
-- the path of a running job, nothing that has to be alive for a play to converge.
--
-- Two properties are load-bearing.
--
-- First, the primary key is (execution_id, host) and the write is an upsert. Delivery to the watcher
-- is at-least-once — TestARedeliveryProducesTheSameRow is the invariant — so a redelivered pod must
-- produce the same table rather than a doubled one.
--
-- Second, **absence is meaningful**. A play killed by activeDeadlineSeconds prints no recap, and no
-- rows here is the honest record of that. The run page renders "—", never a table of zeros: the same
-- rule the overview screen holds to, that a figure which cannot be computed is never rendered as a
-- number. Nothing in the schema can enforce that; it is asserted by
-- TestARecapThatDidNotPrintLeavesNoRow.
--
-- The counters are the seven Ansible prints. Fixed rather than a key/value table because the UI has
-- a header per column and a runtime inventing an eighth would have nowhere to put it — a descriptor
-- that reports fewer simply leaves the rest at zero.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS execution_host_result (
    execution_id TEXT    NOT NULL,
    -- The connection target as the runtime named it, which for Ansible is the inventory alias and
    -- not necessarily a resolvable name. Stored as printed: this table is a reading of the output,
    -- and normalising it would be inventing a fact the log does not carry.
    host         TEXT    NOT NULL,
    -- ordinal preserves the order the runtime printed them in, which for Ansible is the play's own
    -- host order. Not a sort key the reader has to guess at, and not alphabetical: a fleet named
    -- edge-01..edge-40 reads correctly either way, but a mixed inventory does not.
    ordinal      INTEGER NOT NULL,
    ok           INTEGER NOT NULL DEFAULT 0,
    changed      INTEGER NOT NULL DEFAULT 0,
    unreachable  INTEGER NOT NULL DEFAULT 0,
    failed       INTEGER NOT NULL DEFAULT 0,
    skipped      INTEGER NOT NULL DEFAULT 0,
    rescued      INTEGER NOT NULL DEFAULT 0,
    ignored      INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (execution_id, host)
) STRICT, WITHOUT ROWID;

-- ---------------------------------------------------------------------------
-- execution_option: the runtime options one occurrence actually ran with.
--
-- Recovered from the pod's krow.dev/options annotation, exactly as the parameters are recovered from
-- krow.dev/parameters, and kept apart from them for the reason the emitter keeps them apart: a
-- parameter is an input to the code, an option changes what the runtime did with it. "Why did this
-- run only touch three hosts" is a question about the second, and an archive that folded them
-- together could not answer it.
--
-- Not secret, like the parameters: these values are already in the pod spec, readable by anyone with
-- get on the namespace.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS execution_option (
    execution_id TEXT NOT NULL,
    name         TEXT NOT NULL,
    value        TEXT NOT NULL,
    PRIMARY KEY (execution_id, name)
) STRICT, WITHOUT ROWID;

-- ---------------------------------------------------------------------------
-- execution_dependency: what the installer actually put on disk.
--
-- The archive's whole purpose is to answer "which code ran on 12 March", and until now it could not.
-- The image is pinned by digest — an invariant with a test — and then an init container installed, at
-- every run, whatever the author had typed. Pinning the declaration (model.galaxyPin) is half the
-- fix; this is the other half, because a pinned collection still pulls in its own requirements at
-- whatever version they allowed, and that set appears in no definition anywhere.
--
-- Read from the init container's output rather than from a lockfile, because there is no lockfile:
-- krow does not read or write a manifest inside the user's repository. The installer prints what it
-- did, the output is captured regardless, and the parse costs one line scan on bytes already in
-- flight. How to read it is a runtime descriptor field (dependencies.resolvedPattern), so the
-- archiver learns nothing about ansible-galaxy.
--
-- Keyed on (execution_id, name) and upserted, for the reason the host results are: delivery is
-- at-least-once and a redelivery must replace the list rather than append to it. `ordinal` keeps the
-- installer's own order, which puts a collection before the dependencies it dragged in.
--
-- No rows is meaningful and common: a definition with no dependencies, a runtime whose installer
-- prints nothing readable, or an install that failed before it reported anything. The run page says
-- so rather than showing an empty table as though it were a clean one.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS execution_dependency (
    execution_id TEXT    NOT NULL,
    name         TEXT    NOT NULL,
    ordinal      INTEGER NOT NULL,
    -- As printed. Unnormalised on purpose: this is a reading of what happened, and rewriting a
    -- version string would be inventing a fact the log does not carry.
    version      TEXT    NOT NULL,
    PRIMARY KEY (execution_id, name)
) STRICT, WITHOUT ROWID;

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 12, unixepoch() * 1000);
