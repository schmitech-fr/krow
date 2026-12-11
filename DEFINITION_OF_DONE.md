# Definition of Done

What has to be true before a change is finished. Not a wish-list: every line here is
either enforced by CI or is a question a reviewer will actually ask.

The order matters. A change that fails an earlier section is not improved by satisfying a
later one.

---

## 0. Gate — the product's own test

> **If the product is switched off, must this behaviour keep working?**

- [ ] **Yes** → it is expressed as a Kubernetes manifest field, and krow implements none
      of its logic.
- [ ] **No** → it is product code, and it stores nothing on the critical path of a
      running job.
- [ ] No queue, attempt counter, pending state, timer, reaper or dependency graph was
      added. If the entire SQLite file were deleted, every scheduled job would still run
      unchanged.

A change that fails this section is declined regardless of quality. See
[CONTRIBUTING.md](CONTRIBUTING.md#the-one-test-every-feature-has-to-pass).

---

## 1. Correctness

- [ ] `go build ./...` clean.
- [ ] `go vet ./...` clean.
- [ ] `go test ./...` clean, and `go test -race ./...` for anything touching a handler,
      a goroutine or shared state.
- [ ] **`-race` needs cgo**, so it does not run on a machine without a C compiler —
      `CGO_ENABLED=1` plus gcc/clang. `hack/local-ci.py` runs it, and so does CI on every pull request.
      Say which you did. "Tests pass" without the race pass is half the claim.
- [ ] New behaviour has a test that **fails before the change**. A test written after the
      fact that passes either way documents the code rather than the behaviour.
- [ ] A bug fix has a regression test that reproduces the original failure, and the test's
      comment says what the failure looked like from outside.
- [ ] Edge cases are decided rather than left to the zero value: empty, one, many, and
      "the field was not submitted at all".
- [ ] **A test that shells out was re-run with `-count=1`.** `go test` validates a cached result by
      replaying the files the *test binary* opened — never the ones a subprocess read. So the chart
      render tests, which call `helm`, once reported a pass over a golden that no longer matched:
      green locally, red in CI, on the machine where the change was made. `deploy/helm` now reads the
      chart itself so the cache tracks it; anything new that invokes a tool needs the same, or
      `-count=1` every time.

## 2. The invariants

These are the claims the README makes. Each is enforced by something that fails the build,
and a change must not weaken the enforcement — including by adding an exception.

- [ ] **krow never stores or reads a secret value.** Typed `Secret` handling stays inside
      `internal/krow/secretwrite` (`TestSecretTypesAppearOnlyInThisPackage`). No new field,
      column, log line, error message or template can hold one.
- [ ] **A job may only reference a credential registered in the library.**
      `SecretRef.SecretName` and `GitSource.CredentialsSecret` are written by
      `ui.LibraryResolver` and by nothing else; no form field and no POST parameter can
      supply either.
- [ ] **A credential exists only if krow created its Secret.** The Secret's name is
      `model.CredentialSecretName(credential)` — derived, never submitted — so the set of
      Secrets a credential can name is exactly the set krow wrote. There is no adopt-by-name
      path, and `TestTheCredentialFormCannotNameASecret` fails the build if one reappears.
- [ ] **Emitted manifests are pure and reproducible.** Same definition in, byte-identical
      manifests out. The golden files in `internal/krow/emit/testdata` are committed, so a
      change to what would be applied is reviewed as a diff.
- [ ] **Every image is digest-pinned.** No tag reaches a manifest, from the catalog or from
      a user.
- [ ] **The spec hash survives storage.** `hash(spec as saved) == hash(spec as read back)`
      (`TestSpecHashSurvivesStorage`). A new spec field needs a column in the same change.
- [ ] **Archiving is idempotent.** The same pod produces the same row on every delivery
      (`TestARedeliveryProducesTheSameRow`). Deliveries are at-least-once, so anything that made
      a row's identity depend on which delivery arrived last would duplicate someone's history.
- [ ] **The watcher has no queue.** No work queue, no attempt counter, no backoff: a failed
      write is retried by the next informer resync. Those structures would be persisted state
      between a run happening and a run being recorded, which section 0 forbids.
- [ ] **No shell strings.** Commands are exec-form argv. The one generated script (the git
      clone) takes every user value through the environment, never spliced into the text.
- [ ] **No read holds memory proportional to a log or a list.** Capture is capped at 32 MiB per
      occurrence, which bounds the *disk* and bounds nothing in a handler: a section read whole into
      a string costs that per viewer, and the browser at the far end gets a 32 MiB `<pre>`. Reads are
      streamed (`io.Copy`), windowed (`tailOf`) or paged by keyset cursor — never `io.ReadAll` on
      something a job produced. The audit that established this found three, one of them a handler
      that looped for ever on a single oversized line.
- [ ] **The emitted pod stays locked down.** Non-root, read-only root filesystem, all
      capabilities dropped, seccomp RuntimeDefault, `automountServiceAccountToken: false`,
      `restartPolicy: Never`. A runtime descriptor may choose the UID; it may not choose any
      of these.
- [ ] **A NetworkPolicy is emitted when — and only when — somebody asked for one**, and no
      screen calls an egress mode enforced while none is. This line used to read "a
      NetworkPolicy always"; it stopped being true on 2026-08-02 and the reason is in
      `docs/GOTCHAS.md`. The switch is `--job-network-policies`, or a per-organisation requirement
      that can only tighten it.

## 3. Data and compatibility

- [ ] A schema change is a new numbered file in `schema/<component>/`, added to
      `schema.MetaMigrations`. Never an edit to a migration that has shipped.
- [ ] The migration is safe to run against a database that already has it —
      `sqlitex.Migrate` skips applied versions, and `TestMigrationsAreSafeToRerun` proves
      the process can restart.
- [ ] Existing rows remain readable. A new column has a default that means what the old
      absence meant.
- [ ] A change to an emitted object's **name** is treated as breaking: the old object stays
      in the cluster under the old name and nothing will ever delete it.
- [ ] Names still fit their Kubernetes budgets — CronJob ≤ 52 characters, Job ≤ 63
      (`TestMaxDefinitionNameFitsEveryEmittedName`).

## 4. Honesty in the interface

The product's habit is to state what it cannot do rather than hide it, and this is where
that is checked.

- [ ] Every button either works or says why it does not, **before** it is pressed.
- [ ] Nothing claims a run happened, a manifest was applied or a secret was stored unless
      it did. Demo mode says its data is generated, on the page, not only in a log.
- [ ] A refusal names the field, the reason and the fix. "Invalid input" is not a message.
- [ ] A rejected form comes back with the user's own text — including the parts that failed
      to parse — and never with a secret value.
- [ ] Two states that differ are displayed differently: no logs vs. logs we lost, failed
      vs. never started, not applied vs. applied and drifted.

## 5. Security

- [ ] No new RBAC verb. If one is genuinely needed, `deploy/rbac.yaml` and the chart both
      change, and the PR explains what a compromised krow could then do.
- [ ] Nothing new is interpolated into HTML, a style attribute or a URL without escaping.
      Operator-supplied catalog data counts as untrusted input.
- [ ] No secret value in any log line, error, redirect, page or annotation — including on
      the failure paths, which is where they leak.
- [ ] Nothing widens what a job can reach: the ServiceAccount, the egress policy and the
      namespace are unchanged unless that is the point of the change.
- [ ] `go tool staticcheck ./...` and `go run golang.org/x/vuln/cmd/govulncheck@latest ./...`
      for a dependency bump. Both run in CI; staticcheck is a tool dependency in `go.mod`, so
      the version is pinned where the others are.

## 6. Operability

- [ ] `/readyz` still reports the truth, and still fails for the right reasons only.
      `/healthz` still fails only for a component that has stopped and cannot restart itself —
      the test is "can a new process fix this", never "is something wrong". A dependency
      outage there is a crash loop; a component still starting up there is a worse one,
      because it restarts the pod before the thing it is waiting for can finish.
- [ ] A new background component that can fail silently is reachable from `/readyz`. Something
      the product runs unattended and nobody watches is not done until its absence is
      visible — the archiving watcher is the worked example.
- [ ] A new failure mode is either recovered on restart or listed in
      `docs/step0/06-failure-modes.md` with what it costs.
- [ ] Logs are structured, name the object, and say what happened rather than that
      something did.
- [ ] A new flag has an environment variable, a default that is safe when forgotten, and a
      line in `/debug/info`.

## 7. Documentation

- [ ] The README still describes the product as it now is — especially the guarantees,
      which are prose that has to keep matching code.
- [ ] Chart values, flags and endpoints are documented where a reader would look for them,
      not only where they are implemented.
- [ ] Comments carry the **why**: which alternative was rejected and which failure the code
      is shaped around. A change that alters the reasoning updates the comment.
- [ ] `docs/step0/` still matches the model, the interfaces and the schema.
- [ ] **`docs/DESIGN.md` still matches, and stays short.** It is the first file a contributor
      reads. A new enforced invariant belongs in `docs/INVARIANTS.md` in the same change; a trap that
      cost an afternoon belongs in `docs/GOTCHAS.md` while the afternoon is still fresh; state and
      roadmap belong in `docs/STATE.md`.
- [ ] CHANGELOG-worthy changes have a Conventional Commit message that will read well to
      someone who was not here.

## 8. Housekeeping

- [ ] `gofmt -l .` prints nothing.
- [ ] `go tool templ generate` produces no diff — the generated `_templ.go` files are
      committed so `go build` works without the templ binary.
- [ ] `go test ./deploy/helm -update` produces no diff, and `helm lint deploy/helm/krow`
      passes.
- [ ] No dead code, no commented-out code, no `TODO` without an issue number.
- [ ] Dependencies added deliberately: a direct dependency needs a reason that "the
      standard library cannot do this" or "doing it ourselves would be worse".

---

## Not required

Stated so nobody spends time on it:

- 100% coverage. Coverage of the invariants above matters; coverage of a struct literal
  does not. CI holds a **floor of 50% over hand-written code** — `_templ.go` is excluded, because
  generated output is half the statements in this repository and measuring it doubled the
  denominator with code nobody writes. It is there to catch a collapse, not to be climbed: raise it
  when it is comfortably beaten, and never chase it with filler assertions.
- Benchmarks, unless the change is about performance or touches a per-request path.
- Backwards compatibility with unreleased schema versions.
- Support for a second database. There is one binary and one SQLite file, and that is a
  product decision rather than a limitation to fix.
