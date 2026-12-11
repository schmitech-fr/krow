# Triggering a job from a git event

A forge delivery launches a definition krow already holds. This page is the two halves of setting that
up: the fields on the definition, and the YAML or webhook configuration on the GitHub side.

Two things to be clear about before the details, because they decide whether this is the tool you want.

**krow is not a runner and does not execute your workflow.** It compiles a definition into a `Job` and
Kubernetes runs it. A GitHub Actions *self-hosted runner* executes whatever a repository's workflow YAML
says; that is a different product and a good one — use
[actions-runner-controller](https://github.com/actions/actions-runner-controller) beside krow if that is
what you need, and krow will archive what its pods did: see [RUNNERS.md](RUNNERS.md). What krow gives
you here is a job whose image is digest-pinned, whose parameters are validated, whose credentials are
Secrets it created, and whose every run is archived.

**A trigger is the on-demand regime.** A schedule survives krow being switched off, because the
`CronJob` is in the cluster and `kube-controller-manager` fires it. A trigger does not: if krow is down
when the push lands, the run does not happen. GitHub's own redelivery is the retry, deliberately —
krow records no pending delivery, because a queue on the path of a launch is the one thing this product
refuses to build.

---

## 1. On the definition

The **When it runs** section has a Triggers block:

| Field | What it does |
|---|---|
| Payload URL | One row per forge: `POST /hooks/github/<job>`, `/hooks/gitlab/<job>`, `/hooks/bitbucket/<job>`. Prefix it with the address the forge can reach krow on. |
| Secret | Derived from the instance secret, this job's name **and the forge**. Specific to this job — it cannot trigger another one — and GitLab's value does not work on the GitHub endpoint. |
| Events | One forge event per line (`push`, `pull_request`, …). Empty accepts any event the hook is subscribed to. |
| Branches and tags | One glob per line, matched against the ref. Empty accepts any ref. |
| Actions | One payload `action` per line (`opened`, `synchronize`, …). Empty accepts every one of them — which for most events means several launches per thing that happened. |
| Run the commit the delivery carried | Off: the job runs its pinned revision. On: it runs the commit that arrived. |

Those are the whole of it. There is no field asking krow to go and look: **krow makes no outbound
request to a forge at all**, so a delivery is the only way an event reaches it. Section 6 is what to do
when the forge cannot deliver.

The **Secret is per definition and per forge, and is not stored.** krow recomputes it from
`KROW_WEBHOOK_SECRET` (`KROW_GITHUB_WEBHOOK_SECRET` is still honoured) and the definition's name, so
there is no column holding it, and rotating the instance secret rotates every hook at once. It also
means the hook for a harmless report cannot be re-pointed at the job that deploys production — which
one instance-wide secret would have allowed, since the URL is what names the job.

Ref patterns are matched against **both** spellings, so `main` and `refs/heads/main` both work:

```
main                # the branch
release/*           # a set of branches
refs/tags/v*        # tags only — this does NOT match a branch called v1.2.3
*                   # every ref, said deliberately
```

### One event is not one delivery

This is the field most easily forgotten, and forgetting it is silent. A forge fires most events
several times for one thing happening:

| Event | Deliveries for one thing |
|---|---|
| `pull_request` | `opened`, then `synchronize` on **every** push to the branch, then `closed` |
| `release` | `created`, `published`, `edited`, … |
| `issue_comment` | `created`, `edited`, `deleted` |

A definition matching on the event *name* answers all of them. Three runs for one pull request — and
every delivery is green in the forge's log, because the hook is correctly configured and krow is
correctly answering it. Nothing anywhere says the job ran three times for one cause; you find it by
reading the history.

So name the actions. `opened` and `synchronize` are usually what a pipeline over a pull request means;
`closed` is the one that tears an environment down.

The rule the validator enforces, because the failure is otherwise invisible: **an action filter needs
an event filter beside it.** `opened` belongs to `pull_request` and `created` to `issue_comment`; the
same word means different things across events, so on its own the name means nothing and would refuse
every event that carries no action at all. The vocabulary is per event and the forges publish dozens of
values, so there is no closed set to check a name against — this refusal is the substitute for one.

An event that carries **no** action — a `push` — is refused by an action filter rather than admitted.
That is the same choice the ref filter makes, for the same reason: a filter that silently does not
apply is one somebody believes is protecting them. The reply says which field to clear.

### Where each forge keeps the action

One filter, three payload shapes — krow normalises them so the same definition reads the same
everywhere:

| Forge | Where the action is | Note |
|---|---|---|
| GitHub | `action` in the body | The plainest of the three: the vocabulary is GitHub's own, as documented per event. |
| GitLab | `object_attributes.action` — `open`, `update`, `close`, `merge` | Different words for the same four things, so a filter written from GitHub's documentation matches nothing here. |
| Bitbucket | the `X-Event-Key` suffix: `pullrequest:created` → `created` | `repo:push` names an event and not an action, so a push carries none. |

---

### The one field that changes what the job is

**Run the commit the delivery carried** is off by default, and the default is the point. With it off,
every job in krow runs the revision its author pinned, and a push is a signal saying *go*. With it on,
this becomes a pipeline over the commit that arrived — and **whoever can push to that repository chooses
the code this job runs**. That is what continuous integration is; it is also the opposite of what every
other guarantee in this product says, so it is a per-definition decision, recorded in the spec, shown on
the definition page and visible in a diff.

Consequences worth knowing:

- It requires a git code source and a **non-empty** branch/tag list. "Follow whatever arrives from
  anywhere" has to be written as `*`, not obtained by leaving a box empty.
- Only `push` and `pull_request` payloads carry a commit. Any other event is **refused** rather than
  quietly running the pinned revision while the screen claims otherwise.
- A branch deletion is ignored: `after` is forty zeros and there is no commit to run.
- The commit that ran is recorded on the run as `krow.dev/revision`. The definition's spec hash does
  **not** move — a push is not an edit.

---

## 2. On the GitHub side

Two ways in. Pick the plain webhook unless you need a step inside a workflow.

### Option A — a plain webhook, no Actions at all

Repository → **Settings → Webhooks → Add webhook**:

- **Payload URL**: `https://krow.example.com/hooks/github/nightly-report`
- **Content type**: `application/json`
- **Secret**: the value from the definition's Triggers block
- **Events**: pick the ones you listed on the definition

GitHub sends a `ping` when you save it. krow answers that without launching anything, so a green first
delivery means the secret matches — it does not confirm the definition name, which the first real
delivery reports plainly if it is wrong.

### Option B — from a GitHub Actions workflow

Use this when the trigger has to be a *step*: after tests pass, after a build, or on a
`workflow_dispatch` with inputs. krow verifies GitHub's own signature scheme, so the workflow has to
compute the HMAC itself.

```yaml
# .github/workflows/krow.yml
name: Trigger krow
on:
  push:
    branches: [main]

# The job needs nothing from the repository except its own commit id, which the
# runner already has in the context. No checkout, no token, no cache.
permissions: {}

jobs:
  trigger:
    runs-on: ubuntu-latest
    steps:
      - name: Launch the krow definition
        env:
          KROW_URL: ${{ vars.KROW_URL }}              # https://krow.example.com
          KROW_DEFINITION: nightly-report
          # The per-definition secret from krow's Triggers block. A repository
          # secret, not a variable: it is the only thing standing between a
          # stranger and a Job in your cluster.
          KROW_SECRET: ${{ secrets.KROW_WEBHOOK_SECRET }}
        run: |
          set -euo pipefail

          # The body krow reads. Exactly the fields it uses: the repository for the
          # log, the ref for the trigger's branch filter, and `after` for the commit
          # to run when the definition follows the ref.
          #
          # jq builds it rather than a heredoc, so a branch name containing a quote
          # cannot break out of the JSON.
          body="$(jq -nc \
            --arg repo "$GITHUB_REPOSITORY" \
            --arg ref "$GITHUB_REF" \
            --arg after "$GITHUB_SHA" \
            '{repository: {full_name: $repo}, ref: $ref, after: $after}')"

          # GitHub's own scheme, which is what krow verifies: HMAC-SHA256 over the
          # raw body, hex, prefixed "sha256=". Computed over the exact bytes that
          # are sent — hence one variable used twice and no reformatting between.
          sig="sha256=$(printf '%s' "$body" \
            | openssl dgst -sha256 -hmac "$KROW_SECRET" -hex \
            | awk '{print $NF}')"

          # X-GitHub-Delivery is what makes a retry idempotent: krow derives the run
          # id from it, so the same value never produces two runs. The attempt number
          # is deliberately NOT in it — a re-run of this workflow step is a retry of
          # this delivery, and should collide rather than launch twice.
          delivery="gha-${GITHUB_RUN_ID}-${GITHUB_JOB}"

          # --fail-with-body so a refusal prints krow's explanation instead of just a
          # status: the body is a sentence saying what did not match and why.
          curl --fail-with-body --silent --show-error \
            -X POST "$KROW_URL/hooks/github/$KROW_DEFINITION" \
            -H 'Content-Type: application/json' \
            -H 'X-GitHub-Event: push' \
            -H "X-GitHub-Delivery: $delivery" \
            -H "X-Hub-Signature-256: $sig" \
            --data-raw "$body"
```

A note on the delivery id, because it is the part that is easy to get wrong. krow keeps no record of
which deliveries it has seen: the run id is derived from `X-GitHub-Delivery` and the duplicate is
refused by the apiserver on the `Job` name. So the header has to be **stable across retries of the same
logical trigger** and **different between real triggers**. `GITHUB_RUN_ID` plus the job name is both.
Adding `GITHUB_RUN_ATTEMPT` would make a re-run launch a second time, which may be what you want — but
decide it rather than inherit it.

---

## 3. What the replies mean

Every reply is plain text, because the reader is GitHub's delivery log.

| Status | Meaning |
|---|---|
| 200 `Launched …` | A Job was created. The commit is named when the definition follows the ref. |
| 200 `This delivery had already been acted on.` | A redelivery. One run exists for it; a second was not created. |
| 200 `Nothing was launched: …` | The delivery did not match the trigger, or it deleted a branch. Not an error — a 4xx here would show every non-matching push red for ever. |
| 400 | The delivery is malformed, carries no `X-GitHub-Delivery`, or asks to follow a ref on an event that carries no commit. |
| 401 | The signature did not verify, or no instance secret is configured. Deliberately the same message for both. |
| 403 | A pull request from a fork, on a definition that follows the ref. Refused outright rather than filtered: a fork's head branch is named in somebody else's copy, so `main` matches it and no ref pattern could refuse it. |
| 404 | No definition of that name. Check the last path element of the URL. |
| 503 | The cluster could not be reached. Nothing ran, and a redelivery is wanted. |

## 4. Things this does not do

- **No parameters or options from the payload.** A hook has nobody to ask, so a job runs on its frozen
  values. Accepting them would let whoever can reach the endpoint decide which hosts a play touches.
  The revision is the single exception, and only when the definition opted in.
- **No queued delivery.** If krow is down, the delivery fails and GitHub retries. There is no
  `pending_delivery` table and there will not be one.
- **No status back to GitHub.** krow does not report a commit status or a check run. That would mean
  krow holding a token that can write to your repository, which is a credential this product has no
  reason to hold.
- **No status back to the forge** for GitLab or Bitbucket either, for the same reason.

---

## 5. GitLab and Bitbucket

Same definition, same fields, same refusals. Three things differ, and all three are in the forge's own
settings rather than in krow.

| | Endpoint | Where the secret goes | Event header |
|---|---|---|---|
| GitHub | `/hooks/github/<job>` | *Secret* — HMAC-SHA256 over the body, `X-Hub-Signature-256` | `X-GitHub-Event` |
| GitLab | `/hooks/gitlab/<job>` | *Secret token* — sent as-is in `X-Gitlab-Token` | `X-Gitlab-Event` |
| Bitbucket | `/hooks/bitbucket/<job>` | *Secret* — HMAC-SHA256 over the body, `X-Hub-Signature` | `X-Event-Key` |

**GitLab's scheme is the weaker one and krow cannot improve on it**: the secret travels in a header on
every delivery, so anyone who can read one request holds it. That is why the per-definition secret is
derived from the engine as well — reading a plaintext GitLab token buys nothing on the two signed
routes, even for the same job.

Event names are mapped into the set a krow trigger can name, so one definition reads the same whichever
forge delivers to it: `Push Hook` and `repo:push` both arrive as `push`, `Merge Request Hook` and
`pullrequest:created` both as `pull_request`.

One Bitbucket quirk worth knowing before you debug it: its **pull request payload carries a
twelve-character short hash**. A short SHA handed to `git fetch` is ambiguous, so a definition that
follows the ref refuses it with a message saying so rather than expanding it — expanding would mean
asking Bitbucket afterwards, which races the next push. `repo:push` carries the full hash and works.

---

## 6. When the forge cannot reach krow

**There is no poll, and there is nothing to configure.** krow makes no outbound request to a forge at
all — no API root, no token, no connection to register — so if a delivery cannot arrive, no event
reaches krow. There was a poller once, and it went with the subsystem that existed to turn a branch
into a commit: `git fetch origin "$KROW_GIT_REVISION"` accepts a branch name, so the clone container
resolves it from inside the job and nothing above it needed an API any more.

Three answers, in the order worth trying:

- **Let the workflow push to krow** — option B above. The delivery then comes from a runner rather than
  from the forge's own hook infrastructure, which is a different network path and is frequently the one
  that is open.
- **Give the job a schedule, and a repository that follows a branch rather than pinning a commit.**
  Every occurrence clones the head of that branch and the archive records which commit that turned out
  to be. It is the closest thing to polling left here, and it differs from the old poller exactly where
  it matters: it is a `CronJob` in your cluster, so it keeps firing with krow switched off. The honest
  cost is the other half of that — it reacts to time and not to a push, so it rebuilds on every tick
  whether or not anything changed.
- **Make krow reachable**, by a tunnel or by an ingress restricted to the forge's published address
  ranges. `ingress.hooks` in the chart publishes `/hooks/` alone, on a host of its own, so the screens
  can stay internal. A webhook remains the only thing that reacts to a push.

What is not an answer, in any of the three: waiting. Nothing here queues, retries or remembers — no
pending-delivery table, no last-seen-commit map, no state of any kind between one delivery and the
next.
