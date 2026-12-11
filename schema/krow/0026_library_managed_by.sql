-- krow 0026: which custom resource declares a repository or an inventory.
--
-- Two plain ALTERs — no CHECK, no children, no rebuild. Compare 0017, which paid the full ceremony
-- because it narrowed an enum.
--
-- `definition` has carried this column since 0013 and the reason is written there: the marker says
-- which CR is the source of truth for a row, so a screen can refuse to edit what git owns and a
-- reconciler can tell its own row from somebody else's. The two library tables had the *field* on
-- their model types and no column to keep it in, which is a shape worth naming because it fails
-- silently in both directions.
--
-- **It made the Inventory reconciler refuse its own work after the first pass.** InventoryReconciler
-- .upsert reads the stored row and compares `existing.ManagedBy` against the marker it derived from
-- the CR. With nowhere to store the marker, the read came back '' every time: the create succeeded,
-- and every subsequent reconcile — that is, every resync, so every ten minutes for ever — refused
-- with "an inventory named X already exists and this custom resource does not declare it (registered
-- on the screen)". A CR-declared fleet could be created once and never corrected again, and the log
-- line blamed a collision that did not exist. Nothing in the suite saw it: there were no reconciler
-- tests, and the ones written since would have passed against a fake store that kept the field the
-- real one dropped — which is the "fake that can express a state the process cannot produce" this
-- repository has already been bitten by once.
--
-- **And it is what the two new doors need.** A repository or an inventory authored on the screen is
-- published as a CR under --crd-authoring, and the row has to record which object that is or the
-- next reconcile reads its own creation as a stranger's.
--
-- Existing rows get '', which is exactly right: they were registered on a screen and no custom
-- resource declares them. Nothing is backfilled, because there is nothing to backfill from.
ALTER TABLE project ADD COLUMN managed_by TEXT NOT NULL DEFAULT '';

ALTER TABLE inventory ADD COLUMN managed_by TEXT NOT NULL DEFAULT '';

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 26, unixepoch() * 1000);
