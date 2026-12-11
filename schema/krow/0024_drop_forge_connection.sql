-- krow 0024: the forge connections are gone.
--
-- The table held one row per forge krow talked to: an API root, the repository hosts it answered
-- for, the name of the environment variable carrying its token, and a poll interval. It existed
-- for one question — what commit does this branch point at — and that question is now answered by
-- `git fetch` inside the clone container, using the credential the repository already has. No API
-- call, no token, no host allowlist, and it works on a scheduled occurrence where krow is not
-- running at all.
--
-- So the screen, the three API clients, the registry and this table go together. What survives is
-- the GitHub App (a different credential, for a different job: minting the token a self-hosted
-- runner registers with) and the webhook routes, neither of which ever read a row from here.
--
-- **This is the one place where removing means writing.** Migrations are append-only history:
-- 0020 created this table and a deployed instance has already applied it, so 0020 must not be
-- edited or deleted. The removal is this file.
--
-- The rows are not preserved anywhere, and that is deliberate rather than careless. Every column
-- was configuration for a subsystem that no longer exists — there is nothing a future version
-- could restore them into, and keeping a table nobody reads is how a schema accumulates fossils.
-- An operator who wants the values has them in their chart, which is where they typed them.
DROP TABLE IF EXISTS forge_connection;

-- definition.trigger_poll is deliberately KEPT, and its meaning has changed rather than gone.
--
-- It used to mean "ask a forge where this branch points, on an interval". It now means "ask a
-- forge whether a job is queued for our runners" — the one question krow can still usefully put to
-- an API, and the only way runners work at all on an instance whose ingress a forge cannot reach.
-- Same column, same boolean, different question; see model.TriggerSpec.Poll.
--
-- Existing rows with trigger_poll = 1 are the one migration hazard here. They were ref-polls, and
-- under the new rules they no longer validate (a poll requires the workflow_job / queued / runner
-- label triple). They are left as they are rather than cleared: the definition still runs on its
-- schedule and by hand exactly as before, and the next save of one reports precisely what is
-- wrong. Clearing the column silently would be this schema deciding something about a person's
-- job without telling them.

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 24, unixepoch() * 1000);
