# Gotchas that cost time

A code comment citing "the gotcha in docs/DESIGN.md" means this file. Search it for the area you are
changing before you start.

- **An ARC scale set carries ONE label — its own name — and never `self-hosted`.** A workflow opts in
  with `runs-on: krow-runners`, bare. `runs-on: [self-hosted, krow-runners]` is the shape every
  tutorial for the older `actions-runner-controller` shows, and it matches no scale set: GitHub
  assigns a job only when the requested labels are exactly that one name. Nothing reports it. The
  listener stays `Running`, holds its long poll and logs `"assigned job": 0` on every cycle — which is
  exactly what an idle, healthy scale set logs — while the job sits at `Queued` until GitHub expires
  it 24 hours later, so every symptom points at a cluster that is fine. Found 2026-09-06, after the
  three workflows and the runbook this repository ships had all been written with the list form.
  `gh api repos/O/R/actions/runs/<id>/jobs --jq '.jobs[].labels'` is what the job actually asked for;
  `grep -r self-hosted deploy/helm/krow/charts/` returns nothing, which is the proof.
- **A private repository answers a scopeless `GITHUB_TOKEN` with 404, not 403.** `permissions: {}` on
  a smoke workflow that ends in `actions/checkout` produces `remote: Repository not found.` three
  times, the action's own backoff between them, and a failure that names the repository and never the
  token — so it reads as broken egress or a GitHub App installed on the wrong repository, and both
  are fine. `permissions: { contents: read }`. Found 2026-09-06, on the first run where the labels
  were right enough to reach the step.
- **An ephemeral runner keeps nothing.** Every job starts with an empty toolchain cache, module cache
  and build cache, and the difference is not marginal: a Go job that takes ~2 min on `ubuntu-latest`
  took 5m12s here, 51s of it `setup-go` and 3m56s a cold `go build`. The module and build caches are
  a one-line workflow change (`actions/cache` works from a self-hosted runner, over the 443 egress
  the namespace already allows); the toolchain needs a `ReadWriteMany` volume at
  `/opt/hostedtoolcache`, because `hostPath` is what PodSecurity `baseline` exists to refuse.
  `docs/KROW-ARC.md` §4 carries the measurements.
- **The `gh-runner` VM (server-proxmox-tf, org-level, `runs-on: gh-runner`) is not a hosted image,
  and the first run there (2026-09-13, run 34721670233) failed three jobs three different ways** — kept
  here because every one of them looks like something else. `kubectl` against kind: "TLS handshake
  timeout" — the VM's nftables drops host-to-container traffic (`172.16.0.0/12` covers the Docker
  bridges), fixed in `provision.sh`. e2e's `compose up --build`: "goaway graceful_stop" — two runners
  share the `runner` user, so `setup-buildx-action`'s `--use` on one runner rewrote the builder the
  other was building through; `use: false` + explicit `builder:`, and a `DOCKER_CONFIG` per runner.
  trivy: "command not found" — its binary cache is saved relative to a hosted workspace and restores
  outside `$HOME` there; `cache: "false"`. Also: no pip and no sudo (`actions/setup-python`), a kind
  cluster survives to the next run (`kind delete cluster` in `always()`), and fixed names/ports (`krow`
  compose project, 18080, `chart-testing`) need a job-level `concurrency` group across two runners.
  Every job is back on `ubuntu-latest`.
- **GitHub has no account-level runners, and that is what caps this at two repositories.** Scope is
  repository, organisation or enterprise — nothing else. On a personal account that means one scale
  set, one listener, one alias and one share of a fixed namespace quota PER REPOSITORY, and two of
  them already fill the default 8 CPU. A scale set registered against
  `https://github.com/user/repo` is offered to that repository only; another repository writing
  `runs-on: <that name>` matches nothing and queues in silence, which is the same failure as the
  label rule above wearing a different hat. The way out is an organisation-scoped scale set, which
  serves every repository in the org from one set — `docs/KROW-ARC.md` §7 has the migration, its
  costs, and the one regression it causes in krow's own Runners screen. Both scale sets were stood
  down on 2026-09-06 pending exactly that.
- **SQLite WAL needs shared memory.** `--data-dir` must be local or block storage. On an
  SMB/NFS mount, `modernc.org/sqlite` *faults* rather than returning an error, taking the
  process down before anything is logged. This is why demo mode uses the temp directory.
- **The `.templ` files generate committed `_templ.go`.** Editing one without running
  `go tool templ generate` ships a UI that does not match its source; CI catches it.
- **A line of prose starting with `if` is parsed as an `if` statement.** templ decides between markup
  and Go by the first token on the line, so wrapping a sentence such that a continuation line begins
  "if it is the one you want" produces `if: expected nodes, but none were found` — reported at the
  enclosing block's closing brace, dozens of lines from the text that caused it. The same applies to
  `for` and `switch`. If a templ parse error points at a `}` that is obviously balanced, look for a
  wrapped sentence above it and re-break the line.
- **The emitter's goldens are the review surface.** `go test ./internal/krow/emit -update`
  regenerates them; read the diff, it is the change to what reaches a cluster.
- **`--allow-secret-creation` is off by default** and forced on in demo mode, where the
  values reach an in-process fake apiserver and go no further. With it off there are **no
  credentials at all**, not a read-only library: a credential is a Secret krow created, so an
  instance that cannot write one cannot register one. The Credentials screen says so instead of
  rendering a form every submission would refuse.
- **`/library` no longer exists, and nothing redirects from it.** The screen is two screens —
  `/repositories/*` and `/credentials/*` — and the rule the code used to carry ("splitting a screen
  must not move a route") was overruled deliberately: the URL *is* the screen in this product, so
  leaving `/library` as the address of a page headed **Credentials** would have made the address bar
  disagree with the navigation for ever. The cost is bounded because nothing has been released under
  the old paths, and because the authorisation table is compile-time checked —
  `TestEveryRouteHasAnExplicitPolicy` asserts both directions, so a renamed route with a stale policy
  entry fails the build rather than becoming an unreachable feature. Anything outside Go that names a
  path has to move by hand: the e2e block in `ci.yml` is the one that bites.
- **htmx hands `hx-select` down to every descendant.** The pipeline tiles poll with `hx-select="#pipeline-tiles"`, and
  the tiles used to be buttons with their own `hx-get` into the log panel — which inherited the select, found no
  `#pipeline-tiles` in a step's log, and swapped in nothing. No error, no event worth noticing: the panel
  simply stayed empty on the live page and worked on the archived one, which has no poll. A polling element
  whose children make requests of their own carries `hx-disinherit="*"`; the tiles now fetch through
  `htmx.ajax` from pipeline.js, which inherits nothing.
- **A run reached by its Job's name has no child rows.** `executionByRef` resolves a name through `List`,
  which is shallow like `store.List`; steps, host results and dependencies come only from `Get`, so it
  re-reads the attempt it chose with `Get`. A new path from a name to a run does the same. The test fakes'
  `List` is shallow on purpose — a fake that returned the full row hid exactly this, twice.
- **The fake cluster validates nothing.** It accepts objects the real apiserver refuses, so
  a working demo is not evidence a manifest is valid — the golden tests are.
- **Widening a SQL CHECK means rebuilding the table**, and with foreign keys on, `DROP TABLE`
  cascade-deletes every child row. A migration carrying `-- krow:rebuild-table` is run by
  `sqlitex` on a dedicated connection with foreign keys off, restored afterwards and verified
  with `PRAGMA foreign_key_check`. Never write such a migration without that marker.
- **The fake cluster assigns no UIDs.** Not to pods, not to Jobs — a real apiserver does. That
  bit twice: the archive upserts on pod UID, so every simulated run collapsed onto one row; and
  the fake kubelet deduped Jobs on UID, so only the first launch after a restart got a pod. The
  watcher now refuses a pod with no UID, and the kubelet assigns one.
- **Which probe a failure belongs to is decided by "can a restart fix this", not "is something
  wrong".** `/healthz` fails only for a component that has stopped and has no supervisor — today
  that is the archiving watcher, whose only remedy is a new process. It must *not* fail while the
  watcher is still doing its initial LIST: a Role without `list pods` leaves the informer retrying
  a forbidden request for ever, and a liveness probe wired to that state restarts the pod every 45
  seconds and buries the RBAC error behind a crash loop. That case is a readiness failure, because
  the UI renders a definition with no rows as one that never ran. `/readyz` also reports archiving
  *write* failures without failing — with `replicas: 1`, leaving the Service over a full disk
  removes the screen that explains it.
- **Retention is a CronJob, and that is the razor applied to the product itself.** Deleting old
  things on a schedule is the shape of work krow exists to compile, so a ticker in the server
  would have meant documenting an exception to the product's own rule. `internal/archive/retain`
  is the body of a pass; `kube-controller-manager` owns the *when*. Two consequences worth
  keeping: the pass must stay idempotent, because the daily schedule is its only retry; and the
  order **unlink the file, then expire the rows** must not be reversed — that half-state is
  repairable by the next pass, and the reverse one leaks bytes no later pass can find.
- **A pod sharing the archive PVC must be pinned to krow's node.** ReadWriteOnce means one
  *node*, not one pod, so several pods on that node may mount it — and a pod scheduled anywhere
  else sits Pending until its deadline fires, which presents as a job that timed out rather than
  as a scheduling error. The retention CronJob carries a required `podAffinity` for this reason.
- **"The server has asked for the client to provide credentials" can be a clock, and krow used to
  die of it.** Diagnosed 2026-08-09 from a real cluster: the pod started, exited on that error, was
  restarted, exited again, and the third container came up twenty seconds later and ran for a day.
  A service account token is a JWT carrying the time it was issued and the apiserver validating it
  allows **one minute** of leeway, so a control-plane node whose clock is further behind than that
  refuses every token younger than (skew − leeway) as *not valid yet* — as a 401, which is the one
  status that reads like a broken ServiceAccount. Here one of three masters was **79 seconds slow**
  and one request in three was balanced onto it, so a token was refused for its first ~19 seconds.
  Confirmed two ways, both worth knowing as diagnostics because krow's own logs cannot show any of
  it: `kubectl -n kube-system logs etcd-<node>` reports `prober found high clock drift` naming the
  peer, and `kubectl -n kube-node-lease get lease <node> -o jsonpath={.spec.renewTime}` compared
  across nodes measures it, since the kubelet writes that timestamp with the node's own clock. The
  cluster's fix is NTP on that node. **krow's fix is not to be the thing that converts it into a
  crash loop**: `kube.APIServerProbeTimeout` retries the startup probe for a minute, and the chart's
  `startupProbe` exists so liveness cannot reap the container part-way through that wait — the two
  are a pair and there is a test tying them together. The general rule is the one already written
  for the probes and worth applying to startup too: **a failure a new process cannot fix must not be
  answered with a new process.**
- **A structural schema prunes in silence, and that turned twelve hosts into none.** Reported
  2026-08-11 from a real cluster, one day after the inventory moved out of the definition. An
  Argo-managed `Definition` CR still carried the old `spec.inventory` block; the new CRD does not
  declare that field; the apiserver **pruned it without a word**. What krow stored was an Ansible job
  naming no hosts at all — and it *applied*, with `status.applied: true`. Launch it and
  `ansible-playbook` runs with no `-i`, matches ansible's implicit localhost, touches nothing and
  **exits 0**. Twelve hosts in git, zero in the cluster, a green run, and nothing anywhere saying so.
  The diagnosis is one command — compare `last-applied-configuration` against the stored `spec`:

  ```sh
  kubectl get definition <name> -o jsonpath='{.metadata.annotations.kubectl\.kubernetes\.io/last-applied-configuration}'
  kubectl get definition <name> -o jsonpath='{.spec}'
  ```

  Three things came out of it and all three are worth keeping. **A field removed from a CRD schema is
  a silent data loss for every CR still setting it** — there is no deprecation window, no warning, and
  `kubectl apply` says `configured`. **A renamed spec field needs the *old* name kept in the schema
  until the CRs have moved**, or the removal has to ship with something that refuses the resulting
  state. And the refusal is what was actually missing: `ui.checkInventory` now refuses a definition on
  an inventory-taking runtime that names none, because "a play that silently runs against no hosts is
  worse than a refusal" was already this product's stated position and simply was not enforced. An
  explicit `command` is the escape, for the `hosts: localhost` play that legitimately has no
  inventory — krow does not read the code it runs, so it cannot tell one playbook from another, and
  the author says so by owning argv.

  The deeper cause was a hole in the design, not a typo: `spec.inventoryRef` named something **only a
  screen could create**, so a GitOps install had no way to express its fleet at all. `Inventory` is a
  custom resource as of the same day. It jumped the queue ahead of `Project` for that reason — a
  missing `Project` CR meant a repository could not be declared in git, which was inconvenient; a
  missing `Inventory` CR meant a declared job silently did nothing. (`Project` landed on 2026-09-07,
  so neither is missing now.)
- **A NetworkPolicy narrow enough to be useful may block the kubelet.** Probe traffic comes from
  the node, not from a pod, and whether a policy applies to it is up to the CNI. If probes start
  failing right after `networkPolicy.ingressFrom` is narrowed, that is the cause and an `ipBlock`
  for the node network is the fix — not a broken readiness endpoint.
- **The fake cluster has no controllers either.** Creating a Job does not create a pod, which
  is why `demo.Kubelet` exists: it supplies that one behaviour so the *real* watcher has
  something to observe. It is not a Job controller and must not become one — backoffLimit,
  deadlines and concurrency are Kubernetes behaviours the product deliberately does not
  implement, and faking them to make a demo prettier teaches people the wrong thing.

- **One forge event is not one delivery, and the arithmetic is invisible.** A `pull_request` arrives
  `opened`, then `synchronize` on every push, then `closed`. A definition matching on the event *name*
  answers all of them — three runs for one pull request — and every delivery is green in the forge's
  log, because the hook is configured correctly and krow is answering it correctly. Nothing on any
  screen says a job ran three times for one cause. `trigger.actions` is the filter, and
  `model.TriggerSpec.Validate` refuses an action filter that names no events, because an action name
  means nothing on its own. The rule the refusal comes from is the one the ref filter already made:
  **a filter that silently does not apply is one somebody believes is protecting them.**

  The stronger version of this lived in the runner feature, which was refused a `workflow_job` trigger
  that named no actions — three runners for one queued job, all green in the log. That feature is gone
  (runners are ARC's now), and the arithmetic went with it, but the shape does not belong to runners:
  it belongs to every event a forge fires more than once for one thing happening.

- **A body that never contained a form is not a form with everything cleared.** The launch screen
  pre-fills each promptable option with the definition's frozen value, so a submission through it
  carries them back and clearing a box legitimately means "run without this". `Run now` on the
  definition page posts *no* option fields at all — and `LaunchOptions` wrote an empty override for
  every option regardless, which `EffectiveOptions` applies over the frozen value. An Ansible job saved
  with `--check` therefore ran **for real** when launched from the button. Fixed 2026-08-04 with a
  hidden `prompted` marker on the launch form: no marker, no overrides. The general rule is worth more
  than the fix — **a per-field presence test cannot answer "was this form submitted", because an
  unchecked checkbox is absent either way; the question is about the request, so the answer has to be.**
  The shortcut's condition was wrong for the same reason: it asked "are there parameters" when it meant
  "is there anything to ask", and `DefinitionDetail.PromptsOnLaunch` now answers the second.

- **The chart's verb list and the client's method have to be read together.** `configmaps` are granted
  `create`, `patch` and `delete` and deliberately **not** `update` — the narrower set is the point —
  while `library.Mirror.PutProject` called `Update` on the already-exists path. Result: the project
  ConfigMap was written once and every later edit was refused with `cannot update resource
  "configmaps"`, logged and swallowed because the mirror is best-effort, so the cluster's copy of the
  library silently described every repository as it was first registered. It was unreachable until
  repository editing shipped (2026-08-04) and then reachable on every save. `TestTheMirrorNeverIssuesAnUpdate`
  pins the *verb*, because the object is identical either way and what RBAC refuses is the request.
  Before adding a write anywhere, check which verb the chart grants for that resource — and prefer the
  method that fits the grant over widening the grant.

- **A control that is absent from a submission is a bug, not a cosmetic choice — and there are two
  shapes of it.** Repeatable rows (parameters, environment variables, secret references) are paired
  **positionally**, so any column that a browser omits shifts every later row's value up by one.
  `DecodeForm`'s comment has always warned about it for checkboxes; the secret row then rendered its
  key picker `disabled` until a credential was chosen, and a disabled control is not submitted either.
  Result: the completed row lost the key it had chosen and was refused, while the blank row above it
  kept a key it never chose and therefore stopped being blank. The other shape is the **blank row
  itself**: nothing dropped it, so "clear the fields and save" — the only way to remove a row loaded
  from a saved definition, since `rowX` deliberately offers no × there — came back as "name is
  required" on the row somebody was trying to delete. Both fixed 2026-08-04; `form_rows_test.go` holds
  the bodies a browser actually sends. The general rule: **every row must submit every column, and an
  all-blank row means delete.**

- **A validation rule and a picker with no empty option can lock a field between them.** `NotifySpec`
  refuses a target with the condition `never`, and the target picker offers only configured names — so
  choosing a target once made "turn notifications off" permanently unsaveable, with the error on the
  *condition* and no way to clear the *target*. Neither rule was wrong on its own. When a refusal names
  field A because of field B, check that the screen can still change B; the form now clears the target
  when the condition is `never`, and the rule stays for the CR path.

- **A textarea posts CRLF, and that broke `known_hosts` for every SSH job.** Reported from a real
  cluster as *"failed to connect to host via ssh: Host key verification failed — I followed the doc
  and it still fails"*, and the doc was right. The HTML form-submission algorithm normalises every
  newline in a `<textarea>` to CRLF (verified against Chrome: `%0D%0A`), so `known_hosts` and
  `ssh-privatekey` arrived with a `\r` per line however they were pasted, and `ui.createCredential`
  wrote those bytes into the Secret unchanged. OpenSSH parses known_hosts line by line, so the `\r`
  lands inside the base64 key blob: the entry matches no host, the pod carries `BatchMode=yes` so
  nothing can prompt, and every play fails against every host. What made it invisible is the
  asymmetry — **PEM was defined with CRLF, so the private key still worked**, authentication
  succeeded and only the host key check failed, which reads exactly like a known_hosts somebody got
  wrong. And krow cannot show the file to prove otherwise, because it never reads back what it wrote.
  `ui.secretValue` normalises line endings and adds the final newline OpenSSH requires of a key, for
  `Multiline` fields only — a single-line password is bytes and is passed through untouched.
  `TestABrowsersLineEndingsDoNotReachTheSecret`. **A Secret written before this fix still holds the
  CRs: the credential has to be rotated once.** The general lesson is the one worth keeping — krow
  never reads a secret value back, so *no screen can ever show that a stored secret is malformed*.
  Every byte of a credential has to be right at the boundary it enters, because that is the only
  place it is ever visible.

  **Half of this is now historical and the other half is not.** `known_hosts` left the credential on
  2026-08-10 and lives in a ConfigMap, so *that* file can be read back and checked afterwards —
  `ui.normaliseLines` does the same job at the inventory and repository forms, and
  `TestABrowsersLineEndingsDoNotReachTheInventory` guards it. The private key is still write-only and
  the rule above still governs it. Note that the count went **up**: there are three boundaries a
  browser's CRLF crosses now, not two, which is the argument for one named helper rather than three
  careful handlers.

- **The same report came back after the CRLF fix, and the second cause is the keying.** *"I followed
  the doc and it still fails."* A known_hosts is looked up by the string ssh **connects** to, so with
  `edge-01 ansible_host=10.42.7.11` in the inventory the entry has to be keyed `10.42.7.11` —
  and `ssh-keyscan edge-01`, which is the natural thing to run, produces one keyed `edge-01` that is
  read by nobody. Every fingerprint in the file is correct and every host fails. What made this
  unfixable from inside the product is the same asymmetry as the CRLF bug: krow never reads a secret
  back, so **no screen can say a stored known_hosts is keyed wrongly**. Note the trap one layer out —
  `apply` resolves inventory names to addresses for the NetworkPolicy and ssh does not, so a job can
  have port 22 open to exactly the right IP and still fail verification.
  The first answer, in 2026-08-06, was not to start reading the Secret but to record the *non-secret*
  fact the file asserts — its host patterns, public by construction — and compare them against
  `model.InventoryHosts` at authoring, plus `keyscan` so the file was produced rather than pasted.
  That worked, and its lesson was: **when a value is write-only, derive and store the public facts
  about it at the one moment you can see it.**

  **On 2026-08-10 the question was withdrawn instead, and that is the better move to remember.** A
  host key was never secret — every client is handed one on connect — so keeping it in a Secret bought
  nothing and cost the only thing that mattered. It now lives with the object that knows the host:
  `model.Inventory` for a play's targets, `ProjectSpec.KnownHosts` for the forge a repository clones
  from, both in ConfigMaps krow can read back. Four things followed, and they are why the second
  answer beats the first rather than merely differing from it:

  - **The scan takes no host list.** It reads `InventorySpec.ScanTargets` / `model.CloneHost`, the
    same parsers ansible and ssh effectively use, so an entry keyed on a name nothing looks up is not
    a mistake the form can produce. Nobody types the host twice.
  - **The coverage check lost its third answer.** It compared a host list against *recorded patterns*
    and had to abstain wherever the record was missing; it now compares two readable files and either
    passes or names the uncovered hosts. An abstention on a security check is one people stop reading.
  - **A screen can finally show the file.** Which is what "no screen can say a stored known_hosts is
    keyed wrongly" had made impossible, and what made both reports unanswerable from inside the product.
  - **The apparatus went away with the question**: `credential_host_pattern`, `HostPatterns`,
    `checkHostKeyCoverage` and the "coverage unknown" wording are all gone. Deriving public facts about
    a write-only value is still the right technique — but check first whether the value has to be
    write-only at all, because here it did not.

  Two details worth keeping from the first attempt, both still live: hashed `|1|` entries are matched
  rather than given up on, since `HashKnownHosts` is the Debian and Ubuntu default and abstaining on
  them would make the check decoration; and the trap one layer out is unchanged — `apply` resolves
  inventory names to addresses for the NetworkPolicy and ssh does not, so a job can have port 22 open
  to exactly the right IP and still fail verification.

- **`store.List` is shallow, and a component that acts on what it lists acts on half a definition.**
  It returns main-row columns only — no parameters, no environment, no secret references, no argv, no
  *trigger ref list* — because loading children made the most-visited screen cost 1+8N queries
  (audit PERF-1). **`List` finds candidates from main-row columns; anything that emits, edits, applies
  or launches calls `Get`.** The webhook receiver does.

  The case that taught it is worth keeping even though its code is gone. The git poller was written
  against `List` and therefore **never polled anything at all**: `PollRefs()` was empty for every
  definition, so its own opt-in check was false for every definition, and the feature was a silent
  no-op with not even a log line. Worse was one step further on — patch the refs alone and it would
  have started creating Jobs with **no secret references**, a run that starts and does the wrong
  thing. And the reason the suite stayed green is the half that generalises furthest: the poller's
  tests used a fake lister returning hand-built definitions with the refs populated — **a shape the
  process cannot produce.** A fake that can express a state the real store never returns is a fake
  that proves nothing, and it will pass for as long as nobody looks.

- **A struct field with nowhere to be stored fails silently in both directions, and one did for a
  month.** `model.Inventory` carried `ObjectMeta.ManagedBy` from the day the type existed and the
  `inventory` table had no column for it — `definition` has had one since migration 0013. So the
  reconciler set the marker on the way in and read `""` back for ever after, which is not a cosmetic
  loss: `InventoryReconciler.upsert` compares exactly that value to decide whether a custom resource
  may rewrite a row. The create succeeded and **every pass after it refused**, with a message blaming
  a collision that did not exist — *"an inventory named X already exists and this custom resource does
  not declare it (registered on the screen)"* — at the ten-minute resync, for ever. A fleet declared in
  git could be created once and never corrected again, which for an inventory means plays running
  against the machines it named the first time anybody applied it.

  Two things about why nothing saw it. There were **no reconciler tests at all** — the kind of gap a
  green suite reports as health. And the tests written since would not have caught it either if they
  had existed first: they drive a fake store, and a fake that keeps the field the real one drops passes
  happily. That is the same shape as the git poller's fake lister above, arriving by a different door,
  and it is why the guard lives in `store.TestTheManagingResourceSurvivesStorageForALibraryRow` rather
  than beside the reconciler. Migration `0026` is the fix; the general rule is that a field on the model
  and a column in the schema are one change and not two, and only a round trip through the real store
  can say whether it was made.

- **A refused save re-renders the form, so anything the form *derives* is derived from the body.**
  `updateDefinition` pinned the namespace from the row — with a comment saying why — and left the
  name as submitted, because a save overwrites it anyway. Then the definition form grew a block
  printing each forge's webhook URL and secret, derived from `Form.Name`. A POST naming another
  organisation's job plus one field guaranteed to fail validation therefore answered 422 with that
  job's three hook secrets on the page; the hook routes are deliberately unscoped, so those secrets
  are the *whole* authorisation to launch it, and GitLab's is a plaintext token that can simply be
  replayed. Two fixes, and the second is the one that matters: the name is pinned from the row like
  the namespace, and the block is built from `Form.HookName`, which only a handler that has read the
  row sets — so a handler that forgets shows **no** hooks rather than somebody else's.
  `TestARefusedSaveCannotPrintAnotherDefinitionsHookSecrets` fails against the old code.

- **Suspending stops the schedule and nothing else, and that is the whole of what it can mean now.**
  `spec.Suspend` reaches the emitted CronJob; `apply.Launch` never reads it. That is right for the
  Run button and for a webhook, both of which somebody initiated — suspending is not a lock, and a
  person pressing Run on a suspended definition is asking for exactly one run. It used to be a
  half-truth, because the git poller was krow's own unattended timer and kept building every push
  regardless; that poller no longer exists, so there is no trigger krow fires by itself and the
  stop button is now complete rather than nearly complete. Worth remembering before anything
  unattended is added back: whatever it is has to read `Suspend`, or the button becomes a lie again.

- **A guard that walks one function walks one function.** `TestEverySaveCheckIsReachedByValidate`
  derived its check set from a *signature* — anything in `write.go` returning `[]model.FieldError` —
  which is why it never needed a list to maintain, and it inspected only `validate`. `ValidateSpec`,
  the GitOps twin whose own doc-comment claims to be "the same function body", was never compared
  against it: a check added to the form path alone applied cleanly as a CR, reported
  `status.applied: true`, and did less than the screen would have. It now walks both, with a short
  named allowlist for the four `Form`-shaped exceptions — and reverting the fix fails the build.

- **`PrincipalFrom` returns a nil `*model.Principal` when authentication is off, which is the
  default.** Reaching through it for `.Account.Username` — the natural thing to do for a "who did
  this" log field — panics the request on exactly the installs that are least protected. Found by a
  test on the first Git handler written; `ui.actor(r)` is the safe answer and a log field is never
  worth a 500. The existing call in `write.go` survives only because its path needs an identity model
  to be reached at all, which is luck rather than design.

- **An absent key in a "last seen" map means *never observed*, not *changed*.** From the git poller,
  which no longer exists — kept because the shape recurs wherever something remembers what it has
  already acted on. It forgot a commit when a launch failed so the next pass would retry, and the
  first version *deleted* the entry: the next pass then read it as a first observation, primed
  silently and launched nothing. One unreachable apiserver became a commit that never ran and never
  said so again. Restoring the *previous* value is the fix. The general shape: **when a sentinel
  means "no history", clearing it is not the inverse of setting it.**

- **A trigger is the only place an outside caller influences what code runs, and that is three separate
  opt-ins deep on purpose.** The webhook has always refused parameters and options from the payload —
  "whoever can reach the endpoint must not decide which hosts a play touches". `spec.trigger.followRef`
  is the deliberate exception, because it is the entire point of a pipeline, and it is guarded by: a
  signed body, a definition that set the flag, and a non-empty ref list that validation *requires* so
  "any branch from anywhere" cannot be reached by leaving a box empty. Two things not to undo. The
  override travels beside the spec (`LaunchRequest` → `BuildInput` → `CodePlanInput`) and must never be
  written into `spec.Code.Git.Revision`: the spec hash is taken from the spec, so that version stamps a
  hash matching no stored definition and the definition page reports drift on a job nobody edited — and
  `GitSource` is a pointer, so it would also mutate the caller's definition. And an event carrying no
  commit is **refused**, never silently run on the pinned revision: the screen says this job runs the
  delivery's commit, and running a different one while reporting success is the failure mode this whole
  product is shaped against. `krow.dev/revision` on the pod is what answers "which commit built this",
  since the hash correctly cannot.

- **A refused delivery answers 200, and that is not sloppiness.** A push that does not match the
  trigger's branch list is not an error — the hook is configured correctly and this event is simply not
  one the definition answers. A 4xx would show every ordinary push red in GitHub's hook settings for
  ever, which trains somebody to ignore the one colour that is supposed to mean something. The cases
  that *are* misconfigurations still answer 4xx: no delivery id, an unparseable body, or asking to follow
  a ref on an event that carries no commit.

- **A scan control inside the credential form will post the private key unless told not to.** htmx
  sends the enclosing form with any `hx-post`, so the **Scan hosts** button carries an `hx-params`
  allowlist and that attribute is the whole mitigation — removing it is a leak rather than a behaviour
  change and nothing else in the pipeline would notice. `type="button"` on the same element is the
  sibling trap: a bare button in that form submits it, which writes the Secret. `keyscan` itself never
  authenticates — the host key callback aborts the handshake and no auth method is configured, two
  independent reasons, and the test asserts it from a real sshd's side.

- **…and that allowlist stripped `csrf_token`, so the button did nothing at all.** Reported as *"le
  bouton ne marche pas"*. `Guard` requires the token on every POST; `hx-params` had filtered it out of
  the body; the refusal is a 403 that htmx swaps nowhere, so the control was inert with no error
  anywhere on the page. It survived the whole suite because those tests call the handler directly, and
  it survived a local run because with `--auth` off there is no session, **no token is expected, and
  the scan works perfectly** — so it broke on exactly the installs that matter and worked everywhere it
  was tried. `TestTheScanSendsTheInventoryAndTheBoxAndTheToken` now asserts the allowlist against
  the *rendered* attribute in both directions, so shortening it and widening it both fail the build. Two
  lessons, both general: **a filter added to stop a request carrying too much can strip what authorises
  it**, and **a fragment tested by calling its handler is a fragment whose middleware is untested.**

- **Three more things found by deploying that the suite could not see.** All from one afternoon on a
  real cluster, which is the argument for the `kind` job in CI more than any list.
  `.f` is `display:block`, so an input and a button inside one stack flush together — the scan control
  shipped with the button welded to the field, and `.withbtn` already existed, unused, from the removed
  resolve control. Asking for `ssh-rsa` gets an RSA host key from **nothing modern**: OpenSSH 8.8+
  disables that *signature* algorithm, so a real sshd published three host keys and the scan returned
  two — and on an RSA-only host every algorithm failed and the screen said "did not answer before the
  timeout" over a host that had answered. And the entry has to be written as `ssh-rsa` whatever was
  negotiated, because `MarshalAuthorizedKey` writes `key.Type()` — the signature name — which would
  produce a line no client ever looks up, the same invisible failure as keying it on the wrong hostname.
  A `restricted` PodSecurity namespace also cannot run an sshd on 22 at all, which is worth knowing
  before trying to test this in the jobs namespace.

- **Dropping work when a bound is full is only free if the cheap half is not behind the bound.**
  Measured on a real apiserver on 2026-09-04, and the numbers are the argument. `dispatch` bounded
  concurrent log captures at four and dropped a delivery when all four were busy, on the stated
  grounds that "the pod is a fact and the next resync re-delivers it". True, and it still lost runs:
  `Archive.OnTerminated` writes the row *and* streams the logs, and it ran behind the slot — so a
  dropped delivery lost the whole execution, not its output. With ~14 KB of log per pod, 0%. With
  ~360 KB, five identical runs lost 6%, 46%, 42%, 6% and 10% — the variance being worse than the
  rate, since nothing on any screen says a run went missing. With ~3.6 MB, which is an ordinary
  Actions log, **three runs in four were never archived at all.**

  Two escapes that look obvious and were measured not to work. **Keeping the pod alive longer does
  not fix it**: at 90 seconds of survival and a 20-second resync — four extra full re-deliveries —
  34% were still never archived, because a resync re-delivers *every* terminal pod into the same
  four slots and `dispatch` took a slot before asking whether a row already existed, so already-done
  work competed with never-done work. **Raising the bound is not a guarantee either**: 64 slots
  cleared N=50, but at N=200 mean capture time rose from 1.26 s to 13 s as the apiserver saturated
  and half the loss came back. The fix is ordering, not capacity — the row is written outside the
  bound, and the bound still means what it meant.

  The general shape, worth more than the incident: **a retry that re-enqueues everything does not
  converge under burst**, and a bound placed around a mixture of cheap and expensive work rations
  the cheap work for no reason.

  **What the fix does not do, measured after it landed.** Every run is now recorded — `never` was 0
  in every configuration, including the two that had lost three quarters of their runs, and the wild
  6–46% variance at 360 KB is gone rather than reduced. The *logs* are a different story: the capture
  pool is unchanged, so a burst of fifty heavy pods still captures ten. For krow's own jobs the
  backlog drains, but only at **four logs per resync tick regardless of backlog size** — a resync
  re-delivers everything and four take slots — which at the ten-minute production resync is four logs
  per ten minutes, so a fifty-pod burst needs about an hour and a half and only while the pods outlive
  their TTL. For an ARC runner there is no drain at all: the pod is deleted in milliseconds and the
  delete handler writes `missing`. So the honest summary is that the fix converted *"the run is
  gone"* into *"the run is here and its output is not"*, which is the difference between an archive
  that lies and one that admits a gap — not a capture-rate improvement, and it should never be sold
  as one.

- **A CRD's status can be a credential, and the CRD itself will not say so.** The Runners screen wanted
  a link to the exact workflow run a runner served, and ARC records precisely that on its
  `EphemeralRunner`: `status.jobRepositoryName` and `status.workflowRunId`, on an object with the same
  name as the pod. One `get`, in a namespace krow already reads. It was refused on 2026-09-06, and the
  reason is the general lesson: **the same object's `status.runnerJITConfig` is the just-in-time
  registration config GitHub mints for that runner** — ARC's `ephemeralrunner_controller.go` writes it
  there, and `resourcebuilder.go` builds the runner's Secret *from that field*, so the custom resource
  is the primary copy and the Secret is the derivative, which is the opposite of what ARC's own
  documentation implies. The vendored CRD declares it as a bare `type: string` with no description, so
  reading the schema tells you nothing; it took reading the controller at the vendored tag.

  Three things worth keeping. **RBAC's unit is the verb on a resource** — it cannot express "the spec
  and three status fields", `ephemeralrunners/status` is not a separate read, and a plain GET returns
  the whole object, so "krow only looks at four fields" is a property of krow and not of the grant.
  **A `get` on that resource is worth exactly what a `get` on the derived Secret is worth**, which is
  the question to ask of any CRD before granting a read on it. And the alternative was cheap: the
  chart already knows each scale set's `githubConfigUrl`, so `-arc-repositories` carries the pairs and
  the link is one click coarser — the repository's Actions list rather than the run — for zero cluster
  access. A precise link was not worth an exception to *krow never stores or reads a secret value*,
  which handing runners to ARC had just finished restoring.

- **Nothing may hold memory proportional to a log, and three places did.** Capture is capped at 32 MiB
  per occurrence, which bounds the *disk* and bounded nothing else. Audited 2026-08-02 and all three
  fixed: the run page read whole sections into a string per viewer (now `tailOf`, last 2 MiB, with a
  streaming download route for the rest); the archiving informer kept every pod whole, measured at
  18.5 KB of JSON of which 8 KB was `managedFields` — several hundred megabytes at 10 000 jobs a day,
  now stripped by `stripPodBookkeeping`; and the live view used a `bufio.Scanner`, whose `ErrTooLong`
  it could not tell from a dropped connection, so **one log line over 1 MiB looped the handler for
  ever** — re-following from byte zero every two seconds and holding one of the eight stream slots
  until the tab was closed. `bufio.Reader.ReadLine` splits instead, at a fixed byte count so the
  resume mark keeps working. The pagination was audited at the same time and needed nothing: keyset
  cursors, no `OFFSET`, page size fixed server-side and not a query parameter.

- **A refused Definition CR is invisible unless something shows it.** Validation refuses a CR whose
  credential is not registered yet, so it is never stored — and a definition that is not stored is
  not on any screen. The reason went to `.status.message` and to the log, which is where an operator
  is not looking; the symptom is "I applied a job and the UI shows nothing". `crd.Reconciler.Refused`
  keeps the refusals in memory, rebuilt from the informer, and the Jobs screen lists them
  above the table. Deliberately **not** stored as definitions: an unlaunchable row in the store is
  what validation exists to prevent, and every other screen would then have to special-case it. A
  CR that stored and merely failed to *apply* is not listed — it is already a row with a derived
  status, and reporting one problem in two vocabularies is worse than reporting it once.

- **Cancelling a run passes the razor, and the two ways it silently would not work.** It is a
  person's one-off instruction — `kubectl delete job` is the same act — so it need not survive krow
  being down, and it adds no queue, counter or state. The traps are both in the delete. Without
  `PropagationPolicy: Background` the Job object disappears and its **pods keep running**, so the
  button reports success while the work carries on; and deleting the Job destroys the evidence, so
  the output of precisely the run somebody cared enough to stop is lost unless it is captured first.
  `watch.CaptureNow` archives it as `Unknown` — the archive's existing word for "deleted before a
  terminal state", deliberately not `Failed`, because a cancelled run counted among the failures
  would spoil every success rate on the overview. Capture is best effort by contract: a cancel that
  refuses to cancel because it could not write history is a cancel that does not work.

- **A NetworkPolicy is off by default, and that is a considered weakening.** Emitting one beside
  every job was an invariant until 2026-08-02. It stopped being one because a NetworkPolicy is inert
  unless the cluster's CNI implements it — plain Flannel ignores them — so on a large number of
  clusters the product was shipping an object that looked like an egress control and was decoration.
  A control that is sometimes theatre is the one people stop checking. `--job-network-policies`
  restores it unchanged: same DNS floor, same 443 for declared packages, same 22 to a declared
  inventory, same goldens. What the default costs is written into the screens rather than into a
  release note — `ui.egressLabel` says *recorded, not enforced*, and the authoring form says it
  above the picker, because a page reading "dns-only" over a job with unrestricted egress is the one
  failure this product is least willing to ship.

- **`helm upgrade --reuse-values` does not apply new chart defaults.** It reuses the *stored*
  values, so a key added to values.yaml since the last install renders as nil — which cost a
  silent empty `-github-hosts=`, an apiserver-refused Deployment (empty `secretKeyRef.key`) and
  a whole-template failure (nil `registry`) before the pattern was recognised. Every new
  top-level value gets a `| default` or a nested `with` guard, and
  `TestNewValuesSurviveReuseValues` generalises it.

- **An empty organisation is not a zero value, it is a row nobody can see — and three create paths wrote
  one.** Since migration 0007 no scope admits `""`, so an unowned definition, repository or credential is
  in the database, its CronJob is in the cluster, and the form that could move it cannot read it. The
  three, fixed 2026-08-03, are worth knowing because none of them looks like an ownership bug: the
  `Definition` reconciler simply never set the field, so **every** CR-managed job was invisible to every
  non-administrator; `requireOrganisation` decided "there is nowhere to put this" by *listing* the
  organisations, and that list returns nothing for a failed read as much as for an install with none — so
  one failed `SELECT` during one POST wrote a permanent orphan; and with authentication off nothing can be
  picked at all, so the whole install was unowned and stayed invisible until somebody enabled
  authentication. The rule now: `ui.Server.ownerOf` answers "is there an owner", it consults **no query**
  (a transient error must never downgrade ownership), and it substitutes `Server.DefaultOrganisation` only
  where there is no identity model — the one case where nobody could have chosen. `mayAssign("")` stays
  permissive on purpose and is not the hole: it is also asked about the *existing* owner of a pre-0007 row,
  and refusing it there would make such a row uneditable.

