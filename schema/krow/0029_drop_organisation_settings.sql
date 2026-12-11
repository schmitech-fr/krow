-- krow 0029: an organisation stops carrying settings of its own.
--
-- Two columns go, both added as per-organisation overrides of an instance-wide decision, and both
-- removed on 2026-11-11 (issue #54) because one concern had two controls:
--
-- * `force_network_policies` (0014) made an organisation's jobs carry a NetworkPolicy whatever
--   --job-network-policies said. The instance flag is now the only switch.
-- * `cache_claim` (0021) mounted a PersistentVolumeClaim as the package cache of every job the
--   organisation owned. A definition still names its own cache claim; that one is in the spec.
--
-- Nothing is lost that a job depends on: both were read when a definition was applied and never while
-- it ran. An existing CronJob keeps the manifest it was rendered with until it is next applied.
--
-- Plain DROP COLUMNs, not a rebuild: neither column is indexed, keyed or referenced, and the CHECK on
-- force_network_policies is attached to that column, which SQLite drops with it.
ALTER TABLE organisation DROP COLUMN force_network_policies;

ALTER TABLE organisation DROP COLUMN cache_claim;

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 29, unixepoch() * 1000);
