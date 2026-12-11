# Wiring krow to your forge

Ten minutes, GitHub as the worked example, GitLab and Bitbucket as deltas at the end. When you are
done, a push runs a job.

**krow is not a runner.** It does not execute workflow YAML, and there is nothing to install on a
machine — the "runner" is Kubernetes. If you want a self-hosted GitHub Actions runner, that is
[actions-runner-controller](https://github.com/actions/actions-runner-controller) and it belongs
beside krow — and krow will keep the history ARC's runner pods do not: see [RUNNERS.md](RUNNERS.md).
What krow gives you here is a job whose image is digest-pinned, whose parameters are validated, whose
credentials are Secrets it created, and whose every run is archived.

**There is one direction: the forge calls krow.** krow makes no outbound request to a forge at all —
no API root to configure, no personal access token to mint, no poller. So the setup is three things,
none of them optional: a secret, a job, a hook.

Note before starting what a trigger is not: a **schedule**. A scheduled job is a `CronJob` in your
cluster and keeps firing with krow switched off. A trigger only happens while krow is running — if
krow is down when the push lands, the forge's own redelivery is the retry. That is stated on every
screen that offers one. And if the forge cannot reach krow at all there is no poll to fall back on:
[TRIGGERS.md](TRIGGERS.md#6-when-the-forge-cannot-reach-krow) has the three things that are left.

---

## 1. The one secret

Every hook endpoint is authenticated. With no secret configured, **every delivery is refused with a
401** — that is the default and it is deliberate.

```sh
kubectl -n krow create secret generic krow-webhook \
  --from-literal=KROW_GITHUB_WEBHOOK_SECRET="$(openssl rand -hex 32)"
```

```yaml
# values.yaml
forge:
  github:
    webhookExistingSecret: krow-webhook
    # webhookExistingSecretKey defaults to KROW_GITHUB_WEBHOOK_SECRET, which is the key above and
    # the variable the chart mounts. krow reads KROW_WEBHOOK_SECRET first and falls back to that
    # name, so the GitHub-shaped spelling still works and is what the chart ships.
```

One value covers all three forges despite the GitHub-shaped name: krow derives a **per definition and
per engine** key from it, so the value you paste into one repository cannot trigger another job, and
a GitLab token cannot sign a GitHub delivery. Rotating this one value rotates every hook at once.

You will not paste this value into the forge. You paste the derived one, which the job's own form
shows you — see step 2.

---

## 2. The job

Register the repository first (**Repositories → Add**), then author the job and pick it — a git job
clones only from a repository in the library.

On the job's form, open **When it runs → Triggers**:

- **Events** — one per line. `push` for the usual case. Empty accepts every event the hook is
  subscribed to.
- **Branches and tags** — one pattern per line, matched against both `main` and `refs/heads/main`.
  `release/*` for a set, `refs/tags/v*` for tags only.
- **Actions** — one payload `action` per line. Empty accepts all of them, and for a `pull_request`
  that is three launches per pull request: `opened`, `synchronize` on every push, `closed`. An action
  filter needs at least one event named above, and is refused without one.
- **Run the commit the delivery carried** — off, a push is a signal and the job runs its pinned
  revision; on, this is a pipeline over the commit that arrived. Read the warning it prints before
  ticking it: with it on, whoever can push to that repository chooses the code this job runs.

The repository's own **What this repository follows** — a pinned commit, or a branch — is a separate
question from the trigger and worth settling in the same sitting. A branch is resolved by `git fetch`
in the clone container on every run, so a job authored from one picks up whatever has been pushed
since, and the archive records the commit each run really used. krow asks no forge to resolve it, on
this path or any other.

Save. The form then shows a table with one row per forge: the **Payload URL** and the **Secret** to
paste. They exist only for a job that has been saved, because both are derived from its name.

---

## 3. The GitHub side

Repository → **Settings → Webhooks → Add webhook**:

- **Payload URL** — `https://krow.example.com` + the path from the GitHub row, e.g.
  `https://krow.example.com/hooks/github/nightly-report`
- **Content type** — `application/json`
- **Secret** — the value from the GitHub row on the job's form
- **Events** — the ones you listed on the definition

GitHub sends a `ping` when you save. krow answers it without launching anything, so a green first
delivery means **the secret matches**. It does *not* confirm the job name — the first real delivery
says so plainly if that is wrong.

Prefer to trigger from inside a workflow instead (after tests pass, on `workflow_dispatch`)? There is
a copy-paste job in [TRIGGERS.md](TRIGGERS.md#option-b--from-a-github-actions-workflow).

---

## 4. Check it

Push to a branch the trigger accepts, then:

| Where | What you should see |
|---|---|
| GitHub → Settings → Webhooks → Recent Deliveries | `200` and a body saying `Launched …` |
| krow → Activity | a run for that job, seconds later |
| the run's page | the commit, when the definition follows the ref |

The reply body is the diagnosis, and it is plain text because the forge's delivery log shows it
verbatim. The ones worth recognising:

| Reply | Meaning |
|---|---|
| `200 Launched …` | it worked |
| `200 Nothing was launched: this definition accepts the refs main …` | the trigger filtered it out. Not an error — a 4xx here would show every ordinary push red for ever |
| `200 This delivery had already been acted on.` | a redelivery. One run exists; a second was not created |
| `401` | wrong secret, or none configured on the krow side. The same message for both, deliberately |
| `403` | a pull request from a fork, on a job that follows the ref. A fork's head branch is named in somebody else's copy, so a `main` filter matches it and no ref pattern could refuse it — krow refuses it outright |
| `404` | no job of that name. Check the last element of the URL |
| `400` | the payload is malformed, or it asks to follow a ref on an event carrying no commit |
| `503` | the cluster could not be reached. Nothing ran; the forge retrying is right |

**Nothing arriving at all?** An *empty* delivery log is the useful finding: the forge never called, so
what is wrong is the hook's URL or the network in front of krow rather than anything on this page.
krow keeps no record of a delivery it did not receive and nothing in it retries on the forge's behalf,
so there is no krow-side log line for a push that never arrived — which is the honest cost of the
webhook being the only direction. See **When the forge cannot reach krow** in
[TRIGGERS.md](TRIGGERS.md#6-when-the-forge-cannot-reach-krow).

---

## 5. GitLab and Bitbucket

Same job, same fields, same refusals. Three things differ, all on the forge's side.

| | Endpoint | Where the secret goes | Event header |
|---|---|---|---|
| GitHub | `/hooks/github/<job>` | *Secret* — HMAC-SHA256 of the body | `X-GitHub-Event` |
| GitLab | `/hooks/gitlab/<job>` | *Secret token* — sent as-is in `X-Gitlab-Token` | `X-Gitlab-Event` |
| Bitbucket | `/hooks/bitbucket/<job>` | *Secret* — HMAC-SHA256 of the body | `X-Event-Key` |

Two things to know:

- **GitLab's scheme is the weaker one** and krow cannot improve on it — the secret travels in a
  header on every delivery. That is why the derived key includes the engine: reading one plaintext
  GitLab token buys nothing on the two signed routes, even for the same job.
- **Bitbucket's pull-request payload carries a twelve-character short hash.** A short SHA handed to
  `git fetch` is ambiguous, so a job that follows the ref refuses it and says so. `repo:push`
  carries the full hash and works.

Event names are mapped into krow's own set, so one definition reads the same whichever forge
delivers to it: `Push Hook` and `repo:push` both arrive as `push`, `Merge Request Hook` and
`pullrequest:created` both as `pull_request`.

---

## What krow will not do

- **Report a status back.** No commit status, no check run. That would mean krow holding a token
  that can *write* to your repository, which is a credential it has no reason to hold.
- **Queue a delivery.** If krow is down the delivery fails and the forge retries. There is no
  pending-delivery table and there will not be one.
- **Take parameters from a payload.** A hook has nobody to ask, so a job runs on its frozen values.
  The revision is the single exception, and only where the definition opted in.
- **Run code from a fork.** A fork pull request carries a head branch named in somebody else's copy,
  so a `main` filter matches it — and no ref pattern could refuse it. It is refused outright.

---

Related: [TRIGGERS.md](TRIGGERS.md) for the field-by-field reference and the Actions workflow ·
[TRY-IT.md](TRY-IT.md) for the local stack.
