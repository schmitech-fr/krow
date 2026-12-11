-- krow schema, component "krow", version 13: which Definition custom resource owns a definition.
--
-- One nullable-ish column, no CHECK, no children — a plain ALTER, the cheap kind. Compare 0003, 0005
-- and 0010, which each paid the full rebuild ceremony for widening an enum.
--
-- Why it is a column and not an annotation.
--
-- It *was* an annotation, on model.ObjectMeta.Annotations, and that was a bug found by deploying:
-- nothing persists that map. The store has no annotations column and never has. So the reconciler
-- wrote the marker in memory, the store dropped it, and the next reconcile read the row back with no
-- marker and refused to touch it — "a definition of that name already exists and was created through
-- the UI". The first apply landed and every subsequent one was rejected, which means an edited CR
-- would never have reached the cluster.
--
-- The general fix — persisting the whole annotation bag — is the wrong one here. Annotations on this
-- model are a metav1 shape kept for the promotion to a CRD, not a store of product facts, and
-- inventing a key/value table so that one boolean can survive would be a new concept in exchange for
-- a string.
--
-- Why it is on the envelope and not in the spec.
--
-- Same rule as organisation_id, added by version 4 for the same reason: SpecHash covers the spec, so
-- a fact about *who declares* a definition must not change what its hash is. If it did, importing a
-- job into GitOps would re-emit its manifests and register as drift — an administrative act
-- rewriting what reaches a cluster.
--
-- '' means "authored on the screen", which is what every existing row is and what the default
-- therefore has to mean. A non-empty value is the CR's namespace/name, so the UI can say *where* to
-- make a change it will not accept — "managed elsewhere" without saying where is a dead end.
ALTER TABLE definition ADD COLUMN managed_by TEXT NOT NULL DEFAULT '';

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 13, unixepoch() * 1000);
