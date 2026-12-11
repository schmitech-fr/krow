-- Log shard schema, applied to every new day file (logs/krow-logs-YYYY-MM-DD.db).
--
-- One file per UTC day, sealed at midnight, unlinked in one piece when it falls out
-- of retention. That is the whole retention mechanism: no DELETE over a blob table,
-- no VACUUM holding a write lock while the archive is unreadable, no free-page
-- fragmentation that never gets reclaimed.
--
-- Shard files are opened on demand, one at a time, and never all ATTACHed at once:
-- SQLITE_MAX_ATTACHED defaults to 10, which a 30-day retention would blow through.
-- A read always knows its day already, from execution.log_day, so it needs exactly
-- one attachment.
--
-- Pragmas for shard files, set in the DSN:
--   _pragma=journal_mode(WAL)
--   _pragma=page_size(8192)   blobs are large; 8 KiB pages roughly halve the
--                             overflow-page chain walk versus the 4 KiB default.
--                             Must be set before the first write to take effect.
--   _pragma=synchronous(NORMAL)

CREATE TABLE IF NOT EXISTS execution_log (
    -- No foreign key to execution: that table lives in another file. The dangling
    -- direction is harmless — a shard row with no metadata row is unreachable and
    -- disappears with the file — while the reverse is handled by log_state.
    execution_id TEXT    NOT NULL PRIMARY KEY,
    codec        TEXT    NOT NULL DEFAULT 'zstd',
    size_raw     INTEGER NOT NULL,
    size_stored  INTEGER NOT NULL,
    truncated    INTEGER NOT NULL DEFAULT 0,
    captured_at  INTEGER NOT NULL,

    -- One blob per occurrence, containers concatenated in run order. Not one row
    -- per line: a job printing 200k lines would otherwise cost 200k rows plus an
    -- index larger than the data itself. The price is that reading the tail means
    -- decompressing the whole stream, which at batch-job sizes is milliseconds.
    blob         BLOB    NOT NULL,

    CHECK (codec IN ('zstd', 'gzip', 'none')),
    CHECK (truncated IN (0, 1))
) STRICT;

-- Section offsets into the *uncompressed* stream, so the UI can show one container
-- at a time without a second copy of the data. Normalised rather than a JSON column
-- so the shard schema stays STRICT-typed end to end.
CREATE TABLE IF NOT EXISTS execution_log_section (
    execution_id TEXT    NOT NULL,
    ordinal      INTEGER NOT NULL,
    container    TEXT    NOT NULL,
    is_init      INTEGER NOT NULL DEFAULT 0,
    offset_bytes INTEGER NOT NULL,
    length_bytes INTEGER NOT NULL,
    PRIMARY KEY (execution_id, ordinal),
    FOREIGN KEY (execution_id) REFERENCES execution_log (execution_id) ON DELETE CASCADE,
    CHECK (is_init IN (0, 1))
) STRICT, WITHOUT ROWID;

-- No index beyond the primary keys. Every read of a shard is
--   SELECT ... WHERE execution_id = ?
-- because the caller already resolved the day from execution.log_day. There is no
-- screen that scans a shard.
