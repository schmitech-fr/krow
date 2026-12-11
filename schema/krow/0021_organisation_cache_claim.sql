-- krow schema, component "krow", version 21: the package cache an organisation's jobs share.
--
-- One column, no CHECK, no children, so this is a plain ALTER and not a rebuild — compare 0003.
--
-- It sits on `organisation` rather than on `definition` for the reason `force_network_policies`
-- does: it is a fact about who owns a job, not about what the job is. Putting it in the spec would
-- mean moving a definition between organisations changed its spec hash, re-emitted its manifests and
-- registered as drift — an administrative act rewriting what reaches the cluster.
--
-- The value is a PersistentVolumeClaim name and never a path or a size. krow does not create the
-- claim and does not check that it exists: the chart's `cache` block creates it and an administrator
-- pastes the name here. Deriving the name from the organisation instead would mount a claim nobody
-- made the day the two spellings drifted, and a pod with a missing claim sits Pending until its
-- deadline fires — which presents as a job that timed out rather than as a mistake.
--
-- '' is the default and means "no cache", which is what every existing organisation means.
ALTER TABLE organisation ADD COLUMN cache_claim TEXT NOT NULL DEFAULT '';

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 21, unixepoch() * 1000);
