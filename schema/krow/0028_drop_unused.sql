-- krow 0028: drop what nothing reads.
--
-- Two leftovers, both inert and both with nothing to migrate:
--
-- * `runtime_digest_proposal` (0001) was the landing table for a digest-refresh mechanism that was
--   never built. No code path has ever written or read it, and the port types that described it
--   (`port.ProposalStore`, `port.DigestProposal`) went in the same change as this file. Its partial
--   index goes with the table.
--
-- * `definition.inventory` (0009) held an inventory's content inside the definition until 0017 made
--   the inventory an object. 0017 left the column in place on purpose, as the only remaining copy of
--   a hand-typed fleet list in case a conversion turned out wrong, and said a later migration could
--   drop it once those conversions had been lived with. They have been since 2026-08-10, and the
--   store has not read the column since.
--
-- A plain DROP COLUMN and not a rebuild of `definition`, for the reason 0025 gives for trigger_poll:
-- the column appears in no index, no constraint and no foreign key.
DROP TABLE IF EXISTS runtime_digest_proposal;

ALTER TABLE definition DROP COLUMN inventory;

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 28, unixepoch() * 1000);
