# 1 — Storage schema

Files: `schema/archive/0001_init.sql`, `schema/archive/shard_0001_init.sql`,
`schema/krow/0001_init.sql`.

Verified against `modernc.org/sqlite v1.54.0` — the pure-Go driver the product ships,
mandatory for a distroless image. Both schema groups execute clean; every query plan
below was produced by `EXPLAIN QUERY PLAN` against the real schema, not reasoned about.

## Layout

```
data/
  meta.db                          metadata: definitions + execution rows + shard index
  logs/krow-logs-2026-07-25.db     one file per UTC day, opened on demand
  logs/krow-logs-2026-07-24.db
```

Two levels of separation, for two different reasons.

**Metadata vs logs** — the archive is 99% blob by bytes and 1% blob by query volume.
Keeping them in one file means the working set the UI touches constantly is
interleaved with megabyte blobs it almost never reads, and every page of index walk
drags blob pages through the cache.

**Logs sharded by day** — retention is `os.Remove`. No `DELETE` over a blob table, no
`VACUUM` holding a write lock while the archive is unreadable, no free-page
fragmentation that never comes back. Dropping 5 GB of expired logs is one syscall.

Shards are opened one at a time and never all `ATTACH`ed: `SQLITE_MAX_ATTACHED`
defaults to 10 and a 30-day retention would exceed it. This costs nothing because a
read always knows its day already — `execution.log_day` is on the metadata row it
just fetched.

`meta.db` holds two migration *components*, `archive` and `krow`, tracked separately
in `schema_migration`. KubeCron ships the `archive` component and none of the `krow`
tables. That is the shared/private line, drawn in SQL.

### Why metadata is not sharded too

Requirement 19 asks for per-day files dropped in bulk, which is exactly right for
logs and wrong for execution metadata: the UI queries across days constantly ("last
20 runs of this definition", "everything that failed this week"), and fanning out
over 30 files per page load — while exceeding the attach limit — is not a trade worth
making for rows of ~300 bytes.

Metadata retention is instead a bounded incremental delete: 500 rows per pass, one
pass per retention cycle, `WHERE id IN (SELECT id ... LIMIT 500)`. Never a single
statement that locks the file for minutes. The constraint's real target — a
multi-gigabyte blob table that fragments — is fully satisfied, because the blobs are
the sharded part.

**Status: both are implemented.** Log retention drops day shards; metadata retention (`-retain-meta-days`, off by default) deletes execution rows with their cross-component children, and refuses to run shorter than log retention because a deleted row is its logs’ only pointer. `internal/archive/retain`
drops day shards and marks their rows `expired`, driven by a CronJob the chart installs. The
row deletion described above has no implementation and one unresolved question before it can
have one: `execution_parameter` lives in krow's schema with no foreign key to `execution` in
the archive's — deliberately, since a cross-component FK would couple two independently
migrated schemas — so deleting an execution row today would orphan its parameters. Tracked as
audit finding INFRA-3. It is also not urgent: a row is ~300 bytes, and the volume pressure
this section exists to address is entirely in the blobs.

## Pragmas

Set in the DSN, not in the schema file: all of these except `journal_mode` are
per-connection and would be silently lost whenever the pool opens a new one.

| Pragma | Value | Why |
|---|---|---|
| `journal_mode` | WAL | readers never block the archiving writer |
| `busy_timeout` | 5000 | the retention pass and the watcher do collide |
| `foreign_keys` | ON | the CHECK/FK constraints below are load-bearing |
| `synchronous` | NORMAL | a crash can lose the last commits; for a record of the past that is acceptable and buys an order of magnitude on write latency |
| `page_size` | 8192 *(shards only)* | blobs are large; 8 KiB pages roughly halve the overflow-chain walk. Must be set before the first write |

All tables are `STRICT`. Lookup tables with a natural composite key are additionally
`WITHOUT ROWID`.

## The unit of the archive is the pod, not the Job

A Job with `backoffLimit > 0` produces several pods, each with its own exit code and
its own log stream. Keying the archive on the Job silently discards every attempt but
the last — which is precisely the attempt you do not need to debug. Hence
`execution.pod_uid UNIQUE`, and hence `restartPolicy: Never` in every emitted
manifest: `OnFailure` restarts the container inside the same pod and makes earlier
attempts' output unreachable.

## The ten queries, and the index each one needs

Ten queries, six indexes. Plans reproduced verbatim.

### Q1 — definition list, last-run badge

```sql
SELECT id FROM execution
WHERE source_kind='krow.definition' AND source_key=?
ORDER BY created_at DESC LIMIT 1
```
```
SEARCH execution USING COVERING INDEX ix_execution_source_created (source_kind=? AND source_key=?)
```
Runs once per definition on the landing page. Covering — it never touches the table.
Without the index this page is one full scan per row it displays.

### Q2 — definition history, paged

```sql
SELECT * FROM execution
WHERE source_kind='krow.definition' AND source_key=? AND (created_at,id) < (?,?)
ORDER BY created_at DESC, id DESC LIMIT 50
```
```
SEARCH execution USING INDEX ix_execution_source_created (source_kind=? AND source_key=? AND (created_at,id)<(?,?))
```
Keyset paging, not `OFFSET`: a feed that grows while you read it makes `OFFSET` skip
rows. `id` is the fourth index column for exactly this — without it SQLite adds
`USE TEMP B-TREE FOR LAST TERM OF ORDER BY`, which was measured and then removed.

### Q3 — global activity feed

```sql
SELECT * FROM execution ORDER BY created_at DESC, id DESC LIMIT 100
```
```
SCAN execution USING INDEX ix_execution_created
```
The landing page. `ix_execution_source_created` cannot serve it — its leading column
is not `created_at` — so this gets its own index. `SCAN ... USING INDEX` with a
`LIMIT` reads 100 index entries, not the table.

### Q4 — failures only

```sql
SELECT * FROM execution WHERE phase <> 'Succeeded' ORDER BY created_at DESC, id DESC LIMIT 100
```
```
SCAN execution USING INDEX ix_execution_not_succeeded
```
**Partial index**, not a `(phase, created_at)` composite. In a healthy cluster over
95% of rows are `Succeeded`, so the partial index is a twentieth of the size and
stays resident. The predicate is `<> 'Succeeded'` rather than `= 'Failed'` so that
`Unknown` rows — the archive's own admitted gaps — cannot hide from the operator.

### Q5 — watcher idempotency (hot write path)

```sql
SELECT id FROM execution WHERE pod_uid = ?
```
```
SEARCH execution USING INDEX ux_execution_pod_uid (pod_uid=?)
```
Every terminal event, every informer resync, every restart. **Unique, not merely
indexed**: this is the idempotency key, and a duplicate here is a duplicate line in
the user's history that no later code can distinguish from a genuine second attempt.

### Q6 — live-to-archive handoff

```sql
SELECT id FROM execution WHERE namespace=? AND job_name=?
```
```
SEARCH execution USING INDEX ix_execution_job (namespace=? AND job_name=?)
```
The user is watching a running job over SSE, the pod terminates, the page must switch
to the archived view. Also used by the Job-level fallback path (failure mode 6),
which must find whether a pod row already exists for a Job it just saw fail.

### Q7 — retention, expire a dropped day

```sql
UPDATE execution SET log_state='expired', log_day=NULL WHERE log_day=?
```
```
SEARCH execution USING INDEX ix_execution_log_day (log_day=?)
```
**Partial** (`WHERE log_day IS NOT NULL`): most rows outside the retention window
already have `log_day` NULL and indexing them is pure write overhead. Note the update
sets `expired`, not `missing` — the UI must be able to say "expired on 2026-06-01"
rather than implying data loss.

### Q9 — 24-hour success rate per definition

```sql
SELECT phase, count(*), avg(duration_ms) FROM execution
WHERE source_kind='krow.definition' AND source_key=? AND created_at > ?
GROUP BY phase
```
```
SEARCH execution USING INDEX ix_execution_source_created (source_kind=? AND source_key=? AND created_at>?)
USE TEMP B-TREE FOR GROUP BY
```
Same composite serves the range. The temp b-tree groups at most four distinct values
and is not worth an index.

### Q10 — a referenced Secret was deleted

```sql
SELECT definition_id FROM definition_secret_ref WHERE secret_name = ?
```
```
SEARCH definition_secret_ref USING COVERING INDEX ix_secret_ref_secret_name (secret_name=?)
```
The Secret informer delivers a DELETE carrying only `(namespace, name)`. Without this
index, every Secret deletion anywhere in the namespace scans every definition's
secret list.

### Q11 — open digest proposals (table dropped in migration 0028; kept as the design record)

```sql
SELECT runtime_name FROM runtime_digest_proposal WHERE state='open' ORDER BY observed_at DESC
```
```
SCAN runtime_digest_proposal USING COVERING INDEX ix_proposal_open
```
Partial and covering. The table has tens of rows so this is nearly free; it earns its
place by making the nav-bar badge count a covered lookup instead of a table scan on
every page render.

### Q8 — fetch one execution's logs

```sql
SELECT codec, size_raw, blob FROM execution_log WHERE execution_id = ?
```
Primary key in the shard file, which was chosen from `execution.log_day` on the
metadata row already in hand. No index needed and none created: there is no screen
that scans a shard.

## Indexes deliberately absent

| Column | Why not |
|---|---|
| `duration_ms` | "Slowest runs" is always scoped to a definition or a window, so it rides an existing index and sorts a bounded set in memory. An index on a column with this write rate would tax every insert to serve one rare screen. |
| `image_digest` | Read only on a single execution's detail page, by primary key. |
| `spec_hash` | Drift is detected against the *live* object via the informer cache, never by querying history. |
| `node_name` | No screen filters on it. If one appears, add the index then. |
| anything on `definition` beyond `(namespace, name)` | Tens of rows. Every access is a full scan of tens of rows, which is faster than an index. |

## Constraints that are load-bearing

The `CHECK`s in `schema/krow/0001_init.sql` are not decoration — they are the SQL
mirror of what becomes an OpenAPI schema when the model is promoted to a CRD, and
they exist so a bug in the writer cannot persist a definition the emitter is unable
to render:

- enum columns (`code_kind`, `runtime_kind`, `concurrency_policy`, `egress_mode`,
  `deps_manager`, parameter `type`, secret `target`) — future CRD enums;
- tagged-union completeness: `code_kind='snippet'` implies the snippet columns are
  present, `runtime_kind='custom-image'` implies `custom_image LIKE '%@sha256:%'`
  (tags rejected in storage, not just in validation);
- `length(CAST(snippet_content AS BLOB)) <= 921600` — 900 KiB, matching
  `model.MaxSnippetBytes`. The apiserver caps ConfigMap data at 1 MiB and the rest is
  object overhead; refusing here means the failure lands at save time with a size in
  the message rather than hours later at apply time;
- `ttl_after_finished_s >= 120` — the floor below which the archive-vs-TTL race stops
  being rare (failure mode 3).

## One deliberate FK omission

`execution_parameter` has no foreign key to `execution`. It is written by the watcher
from a pod annotation, and the watcher must be able to archive an occurrence of a
CronJob applied months ago whose definition has since been deleted — by a process
that has restarted several times since. A cascade there would be a claim about
ownership that is not true. `execution.source_name` is denormalised for the same
reason: history has to survive the deletion of what produced it.
