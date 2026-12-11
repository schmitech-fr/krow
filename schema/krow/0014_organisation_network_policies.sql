-- krow schema, component "krow", version 14: an organisation may require a NetworkPolicy.
--
-- A plain ALTER, the cheap kind — one boolean-shaped column with a default. Deliberately *not* an
-- enum: a three-valued "inherit / force / off" column would have been a CHECK, and a CHECK means
-- rebuilding the table (see 0003, 0005 and 0010, and sqlitex.RebuildMarker). It would also have
-- bought the one value this setting must never have. See below.
--
-- What it is for.
--
-- `--job-network-policies` is off by default and that is a considered weakening: a NetworkPolicy is
-- inert unless the cluster's CNI implements one, so emitting one everywhere shipped an object that
-- looked like an egress control and on many clusters was decoration. The flag is instance-wide,
-- which leaves an administrator running one krow for several teams with no way to say "this
-- organisation's jobs get one regardless" — a team on a CNI that does enforce policies, or under a
-- rule that says every workload declares its egress, cannot have that without turning it on for
-- everybody.
--
-- **It only ever tightens.** The emitted policy is the OR of the instance flag and this column, so
-- there is no value here that turns policies *off* for an organisation. That is why the column is a
-- boolean and not a mode: "off" would be a per-organisation way to opt out of an instance-wide
-- security decision, which is a weakening dressed as a setting.
--
-- Why it is not on the critical path of a running job.
--
-- It is read when a definition is *applied* — once per save, per reconcile pass, or per launch — and
-- never while a job runs. A CronJob already in the cluster carries the manifest it was rendered
-- with, so turning this on does not rewrite what is already there; each definition picks it up the
-- next time it is applied, exactly as editing a runtime descriptor does. The admin screen says so,
-- because an operator who reads "forced" and believes yesterday's CronJobs changed has been misled
-- by us. Deliberately no sweep that re-applies everything: that would be a background job walking
-- the whole store to reach a cluster, which is the shape of work this product compiles rather than
-- performs.
--
-- 0 means "the instance flag decides", which is what every existing row is and therefore what the
-- default has to mean: an upgrade must change nothing about what reaches a cluster.
-- The CHECK is on the column rather than on the table, which is what makes this a plain ADD COLUMN:
-- SQLite allows a column-level constraint here and rewrites no rows. It is worth having for the same
-- reason every other boolean in this schema has one — an INTEGER column with no CHECK eventually
-- holds a 2, and "2" means whatever the reader of the Go code assumes it means.
ALTER TABLE organisation ADD COLUMN force_network_policies INTEGER NOT NULL DEFAULT 0
    CHECK (force_network_policies IN (0, 1));

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 14, unixepoch() * 1000);
