-- krow schema, component "krow", version 33: every job template becomes the screen's.
--
-- Job templates stopped being custom resources on 2026-11-17: the Definition CRD and its reconciler
-- were removed, and a template is authored on the screen only. This hands the rows that reconciler
-- had created to the screen, once, at the upgrade — the decision was the owner's, taken once, so it
-- is a migration and never a step a reconciler takes on its own (audit SEC-34: adoption is an act,
-- not a side effect of an upsert).
--
-- An UPDATE and nothing else, and the shape is the whole point:
--
--   * The id stays. archive.execution.source_key is the definition's id, so the history, the
--     schedule and the CronJob krow-<name> all stay attached. A delete and a re-create would have
--     orphaned every past run behind a new ULID.
--   * The generation stays. The edit form posts it back for optimistic concurrency, so the first
--     save after the upgrade matches the row it was read from.
--   * The spec hash cannot move: managed_by is on the envelope, not in the spec (see 0013), so
--     nothing re-applies and no drift appears.
--   * updated_at stays. Nobody changed what the job does.
--
-- The column stays too. It is a plain TEXT with no CHECK and nothing writes it any more; dropping it
-- would cost a table rebuild for no behaviour. project.managed_by and inventory.managed_by are not
-- touched: Project and Inventory are still declared by their custom resources.
UPDATE definition SET managed_by = '' WHERE managed_by <> '';

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 33, unixepoch() * 1000);
