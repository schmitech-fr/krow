# Changelog

Notable changes, newest first. Generated from Conventional Commits; entries are grouped by
what they mean to someone running this rather than by which package moved.

## 0.9.0 — 2026-12-29

A finished run's Job can be deleted from its page, a log over the cap keeps its end, and five runtimes join
the catalog. Nothing to do before the upgrade: no migration, no new grant, no new setting.

### Runs

- **A finished run's Kubernetes Job can be deleted from its page**, by an operator, while the Job is still in
  the cluster. The archived run and its output stay. Refused while the output of one of its pods is not
  archived. Nothing changes for Jobs nobody touches: Kubernetes removes them when their retention ends, a day
  by default.
- **A log over the 32 MiB cap keeps its last lines.** Only its start was kept, so a job that printed a lot
  lost the error it ended on, while the screens said the head and the tail were there. The last 2 MiB of each
  container are now kept, and a line in the log says how much was dropped between the two. A noisy clone or
  install no longer takes the main container's share. Runs already archived are unchanged.

### Runtimes

- **Five more runtimes**: Ansible 2.22, Go 1.27, Node.js 26, PHP 8.6 and Python 3.15, each beside the
  version it follows. A template keeps the runtime it names. An install that sets `catalog.runtimes`
  replaces the shipped catalog and does not see them.

### Dependencies

- The git clone image (git 2.56.1) and the Ruby 3.4 runtime on their current digests; the archive backup's
  sqlite3 is 3.54.1. An object already in the cluster keeps the digest it was applied with until its
  template is applied again.
- htmx 2.0.11 and Tailwind CSS 4.3.5.

### Development

- The release's chart package is built with Helm 3.22.2, the version CI tests. The workflow named none, so
  it took the latest, now Helm 4.

## 0.8.0 — 2026-12-23

A GitHub Actions runner shows the steps of its job. Nothing to do before the upgrade: no migration, no new
grant, no new setting. An archive written by this version opens in 0.7.0.

### Runners

- **A runner shows the steps of its workflow job**: name, state, duration, the step in progress and the one
  that failed, with the pod's containers on a line below. Read from the runner's own output, so it needs no
  token and no webhook, and runs already archived have theirs. What a step printed stays at GitHub.
- A runner in progress has a page of its own, which becomes the archived run's when it ends.

### Dependencies

- The archive's SQLite is 3.54.1 (from 3.53.3), on the same schema.
- Kubernetes libraries 0.38, Go 1.27.5, templ 0.3.1118 and the other Go modules.
- brotli 1.2.7 (security). Only templ's development proxy imports it; the krow binary does not.
- The git clone image and twelve runtimes on their current digests: Ansible 2.21, Bash 5.2 and 5.3, Go 1.26,
  Java 21 and 25, Node 22 and 24, PHP 8.4, Python 3.12 and 3.14, Ruby 3.4. An object already in the cluster
  keeps the digest it was applied with until its template is applied again.

### Development

- CI runs on every pull request and every push to main; every action is pinned to a commit, and Renovate
  keeps those pins current. `docker.yml` is read-only by default.
- Helm 3.22.2, kind-action 1.15.2 and staticcheck 0.8.2.

## 0.7.0 — 2026-12-11

The first release from the public repository. Two changes need an operator before the upgrade.

### Upgrading

1. **Cache claims need their organisation's label** (#166). Before applying or launching a template
   that names a *Cache PVC*, krow reads the claim and refuses unless it carries
   `krow.dev/organisation=<the template's organisation id>`. Label each claim in use once:

   ```sh
   kubectl -n <jobs namespace> label pvc <claim> krow.dev/organisation=<organisation id>
   ```

   or let the chart stamp it with `cache.organisations[].organisation`. A template in no organisation
   can mount no claim. Nothing to do if no template names a cache claim.
2. **Jobs run only under allowed ServiceAccounts** (#165). `krow-job-default` is always allowed; any
   other account a template runs as must be listed in `jobs.serviceAccounts` (flag
   `--job-service-accounts`), and the repository sync's account is always refused. Nothing to do if every
   template runs as the default account.
3. **The image moved** to `ghcr.io/schmitech-fr/krow`, public. A values file that sets
   `image.repository` to the former name must drop it or point here.

In both 1 and 2, a CronJob already in the cluster keeps running unchanged: the check runs when a template
is saved, applied or launched, never on a schedule. No migration, no CRD change, no new RBAC.

**A job runs only under a ServiceAccount the operator allowed** (audit SEC-56). The account a template
names is the identity its pod gets, so any account in the jobs namespace was reachable from a form. The
save now refuses an account outside the list, on the field, in one line naming the setting.

**A cache claim belongs to one organisation** (audit SEC-43). The claim is mounted read-write and every
organisation's pods share the jobs namespace, so a name alone let an author mount another team's cache
and leave a package in it. A missing claim, a missing or other label, a template in no organisation and
a read that failed all refuse, and name what to do. Demo mode provisions `krow-pip-cache` and
`krow-npm-cache` labelled for its organisation.

**The image is `ghcr.io/schmitech-fr/krow`.** Public, built from this repository. The chart's
`image.repository` defaults to it. Images up to 0.6.0 were published under another name and are not public.

**Ready to be read by anyone.** The test fixtures no longer carry a real site's hostnames and addresses:
they use `example.test` and the documentation ranges of RFC 5737. The guard that keeps site names out of
the job templates reads them from `KROW_PRIVATE_NAMES` instead of listing them. The design notes are
`docs/DESIGN.md`, the copyright is Schmitech's, and `NOTICE` names the third-party material the
repository carries. The README shows the screens.

**Dependencies.** The image is built with Go 1.27.5 (from 1.27.4), `golang.org/x/net` 0.64.0 and
`golang.org/x/crypto` 0.60.0, which close the CVEs trivy reported against 0.6.0's binary.

**CI.** The manual smoke test of the self-hosted runners is gone: a self-hosted runner has no place on a
public repository. gitleaks reads `.gitleaks.toml`, which allows the one documented example it mistook
for a key.

**A failed run opens on where it stopped, and a host has a view of its own.** A run that did not succeed
opens with the tile that failed selected — the last task a host failed in, a script's last `::group::`, or
the container that failed — its lines in place of the whole output, its play's tasks open. Under the
stages, a row of hosts, each with its worst outcome and its failed or changed counts: clicking one shows
that host's lines across every task, a multi-line failure whole and the other hosts' lines dropped. Both
come from the descriptor's task hint and the pod, never from a runtime's name: an observed runner's run
opens on its failing container, and a later runtime's hint gets the host row for whatever it calls a host.

## 0.6.0 — 2026-11-26

Upgrade: nothing to do. No migration, no CRD change, and the chart grants nothing new: the running-runner
count reads pods in the ARC namespace with the `list` the archiving watcher already had. Runs archived
before the upgrade keep their old names.

**Single sign-on behind an internal CA.** An issuer whose certificate a private CA signed made krow
refuse to start (discovery failed on an unknown authority) and the chart could mount no file to fix it.
`KROW_OIDC_CA_FILE` (`-oidc-ca-file`) names a PEM bundle added to the system roots for discovery and the
token exchange; a file that cannot be read or holds no certificate fails startup and names itself, and
TLS verification is never skipped. In the chart, `auth.oidc.caSecret.name` (and `.key`, default
`ca.crt`) mounts that Secret read-only and sets the variable. `extraVolumes` and `extraVolumeMounts` are
new, for any other file. `/debug/info` reports the CA path under `sso.caFile`.

**A runner's run is named after the repository it served.** On an organisation-scoped scale set every
row read the scale set's name. The runner prints the job message, `github` context included, before the
first step; krow reads `repository`, `workflow`, `run_number`, `run_id` and `server_url` from that block
of the output it already archives — only inside it, and each value checked — and names the row
`owner/repo · workflow #n · job`, linking to that run rather than to the repository's Actions list. Still
no read of ARC's `EphemeralRunner`. A runner that prints no diagnostics keeps the configured link.

**What is running, from every page.** A count beside *Jobs* in the sidebar, refreshed every 10 s: krow's
runs in progress and, for an administrator, ARC runner pods in progress. When it changes, the *Running*
blocks refresh themselves, so a run started elsewhere appears without a reload. Runner pods are listed
there with a `runner` tag.

**A run's output fits the screen.** The log box was up to 70 % of the screen high but started below the
tiles, so reaching the end of a long log meant scrolling the page, then the box. It is now at most a
screen high, and selecting a tile brings what it shows to the top.


## 0.5.1 — 2026-11-25

Upgrade: nothing to do. No migration, no CRD change, and the chart grants nothing new. The Ansible
descriptor gains `spec.logs.tasks.groupPattern`; a catalog ConfigMap that overrides it keeps one flat
list of tasks until it does too.

**The pipeline is two levels, and a tile is a filter on the output below.** A fleet update drew a grid
of hundreds of task tiles — every task again for each batch of a `serial` play. The second row is now
the playbook's plays, a play's batches merged into one tile (`×3`), and a play's tasks are a compact list
shown when it is opened: a task repeated by the batches is one line, a task every host skipped is
folded under a count, and an `include_role` or `include_tasks` — a header with no host line, which
waited forever — is gone. A script is one tile however many commands it runs, cut in stages only by the
`::group::` markers it prints. Clicking no longer opens a second copy of the log: a step's tile shows
that step's section and hides the others, a stage's or a task's shows its lines in their place, and
clicking it again (or the cross) brings the whole output back. The selected tile is outlined cleanly.

## 0.5.0 — 2026-11-25

Upgrade: migration `archive/0006` adds the `execution_step` table; nothing else to do. No CRD change, and
the chart grants nothing new — the live tiles read the Job, the pod and its logs, which the live view
already did. Rows archived before the upgrade have no steps and draw their tiles from their log sections,
without durations.

**A run's page draws its steps as tiles, and a playbook as one tile per task.** Above the output, a
foldable *Pipeline* block shows one tile per container — Clone, Dependencies, Run or Playbook — with its
state (succeeded, failed, running, waiting, skipped), its duration, and its output one click away, rendered
with ANSI colours (`buildkite/terminal-to-html`) and with GitHub's `::group::` / `::endgroup::` markers
folded into sections. Nothing on the page was removed: the sections are still there below it. The block is
not drawn for a run with a single step, and whether it is folded is remembered by the browser. The states
come from the pod's container statuses, archived with the run (`execution_step`); Kubernetes sequences the
init containers and krow only reads the order it used. While a run is in progress the tiles poll the pod
every 3 s and stop when it ends. For a runtime whose descriptor declares `spec.logs.tasks` — Ansible, from
its default output, the stdout callback unchanged — the playbook tile opens onto one tile per task, coloured
by its worst host outcome, with per-status counts and each host's outcome in the tooltip; a click shows
that task's lines only. A run whose output was lost says so on every tile.

**A run's page shows what was archived with it again.** The page is addressed by the Job's name — every
link, and an id redirects there — and a name was resolved through a list read that carries no child rows.
So a play whose recap was archived showed "No play recap" above the very lines it had been read from, and
the page showed no parameters, options or installed dependencies either. The run is now read whole once
the attempt is chosen. Separately, the recap is read with colour codes and a trailing carriage return
removed, so a play with colour forced (an `ansible.cfg` with `force_color`) keeps its table; the archived
log is unchanged.

## 0.4.2 — 2026-11-22

Upgrade: nothing to do. No migration, no CRD change, and the chart grants nothing new. At startup, every
template following a repository whose URL changed on the same forge is moved and re-applied once.

**A template follows its repository's URL, not only its revision.** A repository renamed on its forge
(GitHub redirects the old name) used to leave every template cloning the old URL until somebody saved each
one on the screen. Changing a repository's URL now moves its following templates — URL and host key — and
re-applies their CronJobs, with one `follow url` entry per template in the Activity Stream, from the screen,
from a Project CR, and at startup. Two bounds keep the reason the URL used to stay put: the move stays on
the same forge (scheme, host and port), because each template clones with its own credential, and it applies
only to templates of the repository's own organisation. Outside them the template keeps its URL, the
revision still follows, and the log names it. A pinned template keeps both. The repository's credential is
not copied: a template's clone credential remains the one its author picked.

## 0.4.1 — 2026-11-20

Upgrade: nothing to do. No migration, no CRD change, and the chart grants nothing new; only the image moves.

**A run's page names the hosts that failed.** The play recap showed a failed host as one red count, at
whatever row its name sorted to, among bold yellow *changed* cells, so an 11-host run with one failure read
as all-clear. A banner above the table now names the unreachable and failed hosts (the first five, then how
many more), those hosts come first in the table, and their rows are tinted. Presentation only: the run's
outcome is still the pod's exit code. It applies to any runtime whose descriptor declares `hostResults`, not
only Ansible (#138).

## 0.4.0 — 2026-11-20

Upgrade: the Inventory CRD gains `spec.source` (see below for how it reaches the cluster). The chart grants
nothing new: the watcher that follows synced inventories uses the list and watch on ConfigMaps krow already
has in the jobs namespace. Migration 0039 adds two empty columns and re-applies no CronJob.

**The sync Job starts.** In 0.3.3 its collector container failed before running (`StartError`, exit 128,
`openat2 /krow/code: not a directory`): it mounted the checkout under `/krow`, which in krow's image is
the binary. Both containers now share the checkout at `/work/code`.

**An inventory can take its hosts from its repository**, as AWX's inventory source from a project.

- An inventory names a repository of the library and a file in it (`source: {project, path}`), INI or
  YAML (`.yml`, `.yaml`). The repository's sync Job reads the file at the repository's revision and
  writes it beside the host_vars and group_vars; krow reads it from there and still makes no request to
  a forge. The host keys stay on the inventory.
- A job mounts the file the last sync read (a YAML file as `hosts.yml`), and its NetworkPolicy admits
  that file's hosts. A sync that changes the file re-applies the jobs using the inventory; a sync that
  fails leaves them on the last file. Until a first sync, applying such a job is refused by name.
- An inventory saved while its repository was already syncing is read by one more sync, started when
  that sync's result lands without the file. No timer: the sync's own write is the trigger.
- The inventory's page shows the source, the commit, and *not synced*, *syncing* or *file unusable*.
- Inventories written in the Helm values or on the screen keep working unchanged. To move one: commit
  the file, replace `content` with `source`, keep `knownHosts` (example in `values.yaml`).
- Migration 0039 adds two empty columns; no CronJob is re-applied by the upgrade. The Inventory CRD gains
  `spec.source` and `content` is no longer required: Helm installs `crds/` only on first install, so a
  Helm-managed release applies `deploy/helm/krow/crds/` by hand; an Argo CD application syncing the
  chart with `ServerSideApply=true` applies it on its own (it renders with `--include-crds`).

**A template behind its repository says so.** A template that follows its repository and could not take
its new revision shows a *Behind repository* badge on its page, with both revisions and the reason in the
tooltip. Derived on every read; nothing is stored (#114).

**Dependencies.** The image is built with Go 1.27.4 (from 1.26.11) on a new distroless digest; the
`alpine/git` clone image and the `eclipse-temurin` 21 and 25 runtimes move to new digests (#135).

## 0.3.3 — 2026-11-19

The chart adds the `krow-repo-sync` ServiceAccount and its Role in the jobs namespace (`repoSync.enabled`,
on by default); nothing else changes in what krow is granted. No template's spec moves, so the upgrade
re-applies no CronJob. Migration 0038 only repairs inventories an earlier organisation delete orphaned,
and now records itself in `schema_migration` like every other migration (a test checks they all do).

**A machine shows what its repository defines for it**, as AWX's project-sourced inventory does.

- An inventory's page lists its hosts with the number of variables the repositories of its templates
  define for each. A host's page lists them: the value, the file it comes from in a tooltip, a
  `vault` badge for an encrypted value or file, and an `overridden` badge when a template sets the
  same name as a parameter or an Ansible variable (`-e`). Ansible's lookup is followed: `host_vars`
  and `group_vars` beside the playbook, `all`, then the host's groups by depth, then the host.
- The values come from a **sync Job**, AWX's project update the Kubernetes way. krow emits it when a
  repository is saved or its `Project` resource moves to another revision, and on the repository's
  new **Sync** button. The Job clones with the repository's credential, runs krow's own image over
  the checkout, and writes the ConfigMap `krow-repo-vars-<repository>`, vault values dropped. krow
  only reads that ConfigMap: it still makes no request to a forge and reads no Secret.
- The repository's page shows the state: the commit synced, *not synced*, *syncing*, *sync failed*,
  *out of date*, or *too large* (over 900 KiB).
- Chart: `repoSync.enabled` (on) creates the ServiceAccount `krow-repo-sync` in the jobs namespace,
  with a Role that may only create, get and patch ConfigMaps there, and passes the image krow runs
  to `--repo-sync-image`. It is the only emitted pod with a token. With a private registry, the
  jobs' `registry.imagePullSecrets` must also let the jobs namespace pull krow's image.

**The median and p95 tile follows the organisation filter** (security, audit SEC-42).

- A member restricted to some organisations saw counts over their own runs and a median and p95
  computed over everyone's. Both percentiles now read the same sources as the counts beside them.

**Deleting an organisation moves its inventories too** (audit BUG-36).

- Definitions, credentials and repositories moved to the default organisation; inventories stayed
  attached to the deleted one, visible only to an administrator. All four now move, and a test fails
  if a new table with an owner is left out.
- Migration 0038 moves the inventories already left behind to the default organisation.

**Deleting a template no longer breaks another with the same snippet** (audit BUG-37).

- A snippet's ConfigMap was named by its content alone, so a copied template shared its original's.
  Deleting the copy pruned it, and the original's next scheduled pod could not mount its code.
- The name now carries the template: `krow-code-<template>-<hash>`. A template takes the new name at
  its next save or launch.
- A prune keeps every ConfigMap that any Job or CronJob in the namespace still mounts, so a map shared
  before the upgrade survives until no CronJob uses it.

**A log capture holds its compressed blob, not the whole output** (audit PERF-10).

- A capture buffered a pod's output, copied it and compressed the copy: about 96 MiB at peak for a
  log at the 32 MiB cap, with up to four captures at once. The output now streams through the
  encoder, and only the compressed blob is held.

**Retention frees the disk while krow runs** (audit PERF-9).

- krow kept a handle open on every day's log file it had touched. Retention, in its own pod, unlinked
  old days and reported them dropped, but their space stayed allocated until krow restarted.
- Only today's file stays open now. A past day's is closed once read or written, and a day retention
  dropped is never reopened, so its file is not recreated empty.

## 0.3.2 — 2026-11-19

Read the **Upgrade order** under "A template follows its repository" first: at the first start, every
template with a repository follows it and its CronJob is re-applied. Behind an ingress, set
`auth.trustedProxyCIDRs` (SEC-40 below).

**A template says where its pod may run.** The per-template half of AWX's `pod_spec_override`.

- A Placement section in the template form's advanced step: node selector labels, tolerations
  (operator, effect, seconds for `NoExecute`), and node-affinity rules (`In`, `NotIn`, `Exists`,
  `DoesNotExist`, `Gt`, `Lt`), all required together. The detail page lists them.
- Copied onto the pod both the CronJob and a launched Job use. Kubernetes enforces it.
- Refused for every author: tolerating every taint, or the control plane's
  (`node-role.kubernetes.io/control-plane`, `master`).
- Migration 0037 adds three tables. A template without placement keeps its spec hash, so the upgrade
  re-applies no CronJob.

**A template follows its repository**, as in AWX. Changing the repository's revision moves every
template authored from it.

**Upgrade order.** At the first start, every template with a repository is switched to following it,
and its CronJob is re-applied at the repository's revision. In production, the eleven templates move
from commit `a1abcc1` to branch `main`. A template that must stay on its commit can only be pinned
after that start, on its form: by then its CronJob has already been re-applied once.

- Saving a repository on the screen, or syncing its `Project` custom resource, re-applies the CronJob
  of every template that follows it. The spec hash moves with the revision, so drift stays right.
  Each move is recorded in the Activity Stream, with the repository as the actor.
- Only the revision follows. A changed URL or host key reaches a template at its next save, as
  before: an edit to a repository must not point every following template elsewhere, with each
  template's own clone credential.
- The Git source panel offers **Follow repository (main)** or **Pin commit**. A pinned template keeps
  its own commit.
- Migration 0035 makes every existing template with a repository follow it. A template whose
  repository declares no revision stays pinned at its commit, and is re-applied once at the first
  start so its CronJob carries the new hash.
- Clearing a repository's revision is refused while a template follows it.

**Ansible variables, and a reworked template form** (#113).

- A template can carry fixed Ansible variables: passed with `-e`, never asked at launch, and a launch
  cannot replace them. Migration 0036 adds the column; an existing parameter is not hidden, so no hash
  moves.
- Every form row can be removed, questions can be reordered, and the save bar stays in view and warns
  before leaving with unsaved changes.
- Confirmations are a compact modal. Accounts are edited in dialogs from their row.
- A run's log takes the full width.

**The archive keeps which commit ran** (audit BUG-35).

- A run's git revision was written once its clone output was read, then erased by the next informer
  resync, about ten minutes later, for as long as the pod existed. Nearly every git run lost it.
- A delivery that carries no revision now leaves the stored one in place, as it already did for the
  forge run link.

**Two actions in the same millisecond keep their order** in the Activity Stream and every list read
by id. They used to sort at random, which also made a test fail now and then.

**Cancel stops only a run of the template it was asked from** (security, audit SEC-38).

- The cancel button names the Job in its URL, and krow checked the template but not the Job. Anyone
  allowed to cancel in one organisation could delete another organisation's running Job by changing
  that name, and a scheduled Job's name is easy to guess.
- krow now reads the Job first and deletes it only if it is a run of that template. Any other Job
  answers "No such job." and is left alone.

**The sign-in page no longer redirects to another site** (security, audit SEC-39).

- `/login?next=/%09/evil.example` sent a signed-in visitor to `evil.example`: a browser drops the tab
  and reads `//evil.example`, another host. A link to a real krow could land on a copy of it.
- `next` now refuses every control character, and must parse as a path with no scheme and no host.

**The chart can name the proxies in front of krow** (security, audit SEC-40).

- Behind an Ingress, every request reached krow from the controller, so the sign-in throttle saw a
  single client. Five wrong passwords for `admin`, typed by anyone, locked the administrator out for
  everybody for 15 minutes, as often as they liked.
- `auth.trustedProxyCIDRs` sets `--trusted-proxy-cidrs`: a comma-separated string or a list of the
  controller's networks. **Set it whenever an Ingress is in front**, so the throttle counts each
  client by its own address. Left empty, nothing changes.

**A session ends a week after sign-in, however active** (security, audit SEC-41).

- A session slid forward on every visit, for ever, and a role is read at sign-in. An administrator
  removed at the identity provider stayed one in krow for as long as they kept using it.
- A session now ends at most `--session-max` after sign-in (chart `auth.sessionMax`, default `168h`).
  Activity still slides the idle window, never past that point. Sessions open before the upgrade
  follow the same limit, counted from their own sign-in.

**A value typed at launch can no longer run code in an Ansible job** (security, audit SEC-36).

- Ansible templates its extra vars. A launch value such as `{{ lookup('pipe', 'cat …') }}` therefore ran
  inside the job, beside the template's SSH key and vault password, for anyone allowed to launch.
- A launch value holding `{{`, `{%` or `{#` is now refused, and the launch screen names the parameter.
  AWX refuses the same in survey answers. A default saved on the template is the author's and still passes.
- A runtime declares what to refuse in `spec.parameters.refuseAtLaunch`. The shipped Ansible
  descriptor does; a copy of it in `catalog.runtimes` needs the line too.

**With authentication off, a write from another site is refused** (security, audit SEC-37).

- With `auth.enabled=false`, the chart's default, a write had no CSRF check at all. Any page a krow
  user visited could post a form that created a job and launched it: code running in the cluster. A
  VPN or a proxy in front did not help, since the browser posting was already inside.
- Every write now needs an `Origin` or `Referer` matching the host it reached, as with authentication
  on. A browser sends one on every form and fetch. A script that posts to krow must send it too.
- Forge webhooks are signed and unaffected.

**Reading a large log no longer risks taking krow down** (audit PERF-8).

- Opening an archived log decoded all of it, then copied it, about twice the log per call. The run
  page, the API and the download all do this, and the run page does it once per container. A few
  people opening a 32 MiB log at once could push the pod past its 512 MiB limit and restart it.
- The log is now decoded as it is read. Reading a 24 MiB section allocates a few megabytes, not 49.

## 0.3.1 — 2026-11-18

A deployment still on the `:main` image goes straight to `v0.3.1`. Everything under 0.3.0 and 0.2.0
ships here too. Read the **Upgrade order** below first if your templates came from `Definition`
resources.

**One interface, rewritten** (templ + HTMX + Tailwind). It replaces the classic UI.

- Every screen is ported. Routes, form field names and POST bodies are unchanged, and so are the model,
  the store and the emitted manifests.
- The layout is full width, with a sidebar with icons. On a phone, the sidebar becomes a drawer that
  works without JavaScript.
- Tables have one line per row and open their object on a click. Actions are in a ⋯ menu and a
  right-click menu, and a POST action still asks for confirmation.
- Runs in progress show on the Overview, the Jobs list, the template row and the template page.
  They are read from `ActiveRuns` and refreshed every 5 s while there is one.
- A job's output has a Wrap switch. ⌘K or Ctrl+K opens a palette. The theme can be light, dark or the
  system's.
- The CSS is generated by the Tailwind standalone CLI (`hack/css.sh`), committed and embedded. Building
  still needs no node.
- **Removed:** the classic templates and `app.css`, the temporary skin switch (`krow_ui` cookie,
  `POST /ui/skin`), and Chroma highlighting.

**Labels on templates.**

- A template takes labels: short names typed on its form, separated by commas.
- They show on the list and on the template's page as links, and filter the list (`?label=`).
- They are on the template's envelope and not in its spec, so adding one changes nothing it does and
  moves no hash. Migration 0034 adds the column.
- They are returned by `/api/v1/jobs` as `labels`.
- The "suspended" badge that #62 missed now says "disabled".

**Job templates are edited on the screen, and only there.** The `Definition` and `Runtime` custom
resources are removed, with their reconcilers and their RBAC. `Project` and `Inventory` stay.

- Every template is editable: Edit, Disable, Delete, the schedule and the notifications work on all
  of them. The "declared by a custom resource" banner and the read-only mode are gone.
- Migration 0033 hands every template the Definition reconciler had created to the screen. It keeps
  the id, so the run history, the schedule and the CronJob stay attached, and the spec hash, so
  nothing is re-applied. Nothing else changes in the row.
- Runtimes come from the chart's catalogue (`catalog.runtimes`) and nowhere else.
- Repositories and inventories declared in git stay read-only, now with a small GitOps badge instead
  of a banner. The chart can declare them itself: new values `projects:` and `inventories:`, empty by
  default, rendered as `Project` and `Inventory` resources. The render refuses them when
  `crd.enabled` is off or when the cluster does not serve the kind.
- `--crd`, `--crd-namespace` and `--crd-organisation` keep their names and now cover `Project` and
  `Inventory` only. Old `crd.*` values still render.
- The API's `managedBy` on a job is always empty and stays in the response through v0.3.x.
  **Deprecated: removed in v0.4.**

**Upgrade order**, for an install whose templates came from `Definition` resources (an Argo CD app
of its own, say `krow-definitions`):

0. `kubectl get runtimes.krow.dev -A`. If it lists anything, a template using one of those runtimes
   stops resolving at step 2: the catalogue is now `catalog.runtimes` or the image's, nothing else.
   Copy each one into `catalog.runtimes` first, as a file `<name>.yaml` with `kind: Runtime`, whose
   `metadata` holds the name plus the `displayName`, `language`, `version`, `icon`, `color` and
   `deprecated` the CR carried under `spec`; the rest of the spec stays under `spec`.
   `catalog.runtimes` **replaces** the image's catalogue, so copy in from `catalog/` every runtime
   your templates still use as well. If it lists nothing, leave `catalog.runtimes` empty: the
   image's catalogue applies.
1. `kubectl apply -f deploy/helm/krow/crds/`. Helm never upgrades `crds/`, and a cluster may lack
   `projects.krow.dev` (audit INFRA-16).
2. Deploy this version. Check that the templates are editable and that their history is intact.
3. Delete the app that declared the resources **without cascade**:
   `argocd app delete krow-definitions --cascade=false`, or remove its
   `resources-finalizer.argocd.argoproj.io` first. A cascading delete would prune the `Project` and
   `Inventory` resources, and krow would delete the repository row and recreate it under a new id.
4. Move the repositories and inventories into the krow app's values (`projects:`, `inventories:`)
   and sync. Same names, so the krow app takes over the existing resources. Do it right after
   step 3: in between, no app manages those resources, which is harmless only as long as nothing
   prunes them.
5. Only then: `kubectl delete crd definitions.krow.dev runtimes.krow.dev`. Never delete
   `projects.krow.dev` or `inventories.krow.dev`.

**Survey answers reach Ansible typed, as they do from AWX.**

- The Ansible runtime passes each parameter as `--extra-vars={"name": value}`. A `bool` parameter
  arrives as `true` or `false`, an `int` as a number, and a `string` or `choice` as a string.
- Before, every value was a string, and the string `"false"` is true in Jinja. A playbook migrated
  from AWX that tested `{{ not prune_all_images }}` therefore pruned every image on every default run.
- A `bool` default must be true or false, and an `int` default a whole number. A save says which
  field is wrong, and the launch screen refuses a bool answer that is neither.
- **Behaviour change:** a playbook that compared a bool parameter to the *string* `"true"` must now
  compare to the boolean, or use `| bool`, which works either way. A CronJob keeps its old argv until
  its template is saved again.

**Publish the webhooks without the UI** (audit INFRA-8).

- `ingress.hooks` renders a second Ingress that carries `/hooks/` and nothing else, on a host of its
  own. A forge can deliver to an instance whose screens stay on the internal network, and it works with
  `ingress.enabled` off.
- The render refuses the block without `forge.github.webhookExistingSecret`, since every delivery would
  then get a 401. It also refuses it without a host, or without a NetworkPolicy that admits the ingress
  controller.

**Runs in progress can be listed.**

- `port.ActiveRuns` lists the Jobs krow emitted that still have an active pod, read from the cluster
  at request time and never stored. The screens read it through `Server.activeRuns`, which shows a
  run only to readers who may see its template.
- The demo kubelet now writes `status.active` while its simulated pod runs, so the demo can show a
  run in progress.
- The new interface displays them (see above).

**Removing a schedule, or deleting a template, removes its CronJob.**

- "Make it on-demand only", and any save that clears the schedule, now deletes the CronJob krow
  emitted for that template. It used to stay installed and keep firing while the page said on demand.
- Deleted with orphan propagation, so a run already in progress finishes and is archived. Its
  ConfigMaps are kept for as long as a Job references them.
- A CronJob that carries another template's id is left alone.
- **Deleting a template** removes its CronJob in the same way. Before, the CronJob stayed installed,
  although the confirmation already said it was removed. ConfigMaps that no live Job still mounts are
  pruned. A run in progress finishes, and the execution history and logs stay in the archive. When the
  CronJob cannot be removed (RBAC, apiserver), nothing is deleted and the page says why.
- A template with no schedule whose CronJob is still in the cluster shows a finding. This is the
  state a template unscheduled before this fix is left in. Saving it once removes the CronJob.

**The Activity Stream is pruned by the retention CronJob** (audit PERF-7).

- Every launch adds an entry, and nothing ever deleted one. The daily retention pass now deletes
  entries older than `retention.activityDays`: 365 by default, the horizon AWX keeps; 0 keeps them for
  ever. The flag is `-retain-activity-days`.
- On an upgrade with `--reuse-values` the value is absent, and the binary's own default of 365 applies.

**Correctness fixes from the 2026-11-17 audit.**

- Many messages on the template form showed `â€”` where a dash belonged. The file had been through a
  Windows-1252 round trip in August. Fixed, and a test now fails on any source file carrying such
  sequences (BUG-34).
- A webhook redelivery is recognised by the apiserver's typed "already exists" error rather than by
  matching its text. A change in wording can no longer answer the forge with a 503 and make it retry
  (MAINT-9).
- An environment variable with a value and no name is refused with the field named, instead of
  vanishing at save (BUG-12).
- A credential's edit screen says when its Secret is gone from the cluster, instead of showing dots
  for values that no longer exist (BUG-7).
- At startup, a CRD that was never applied is logged at Info and names the file to apply. A real
  failure to read it (RBAC, apiserver) stays a Warn (OBS-6).

**Four small security fixes** (audit SEC-22, SEC-23, SEC-32, SEC-33).

- A path that matches no route gets an ordinary 404. Before, it got a 403 saying "this is a bug in
  krow", and its full path was logged at Error. Every stale bookmark and every scanner hit that branch.
- The custom-runtime helper quotes any value that is not plain. A newline typed into a field could
  add YAML keys that the loader then accepted.
- The Inventories screen names only the jobs the reader may see, and counts the rest as
  "in other organisations". An inventory with no organisation used to show every organisation's job
  names to any viewer.
- A runner forge link (`--arc-repositories`) must be http or https. Any other scheme is skipped, so
  it can never become a clickable `javascript:` link.

**A template's page checks that its NetworkPolicy is in the cluster** (security, audit SEC-19).

- With `--job-network-policies` on, the page said a scheduled job's egress was enforced without looking.
  A CronJob applied before the flag was turned on has no policy until it is saved again, and the
  page claimed a restriction the cluster did not have.
- Such a job now shows a finding, and its Egress line says "recorded, not enforced: the
  NetworkPolicy is missing from the cluster — save to re-apply". A policy krow may not read is
  reported as unchecked, never as present.

**A single sign-on account is its provider's subject** (security, audit SEC-18).

- krow used to find an SSO account by its handle, a cleaned-up `preferred_username` or email. Two
  people the provider keeps apart could share one krow account and its memberships when their handles
  cleaned up to the same string (`a.b+x` and `A.B x` both became `a.b-x`).
- The account is now found by the provider's `sub`. A handle already held by another subject is refused.
- A user renamed at the provider keeps their account, under its original name.
- An email that the provider explicitly marks unverified can no longer name an account. When the claim
  is absent (Entra never sends it), the email is still accepted.
- **Upgrade:** an existing SSO account is bound to the first subject that signs in with its handle,
  which is the old behaviour one last time. Migration 0031 adds the column.

## 0.3.0 — 2026-11-17

**0.2.0 was prepared but never published, so this release includes it.** Everything listed under
0.2.0 below ships here too, starting with the AWX-style shell, name-based URLs, sortable lists,
Schedules, and the template page with its tabs and Manifest. A deployment moving off the `:main` image
goes straight to `v0.3.0`.

**Copy a template.**

- **Copy** on a template's page opens the new-template form filled from it. The display name says
  "(copy)" and the name is left blank, since a name cannot change after it is saved.
- The copy is saved like any new template, with every check.
- The copy of a scheduled template starts disabled, so two CronJobs never fire the same work before
  anybody has looked.

**An Activity Stream.**

- Administrators can see who changed what, and when, on `/activity-stream` (Views › Activity
  Stream). It can be filtered by account and by kind of object.
- Every change goes into it: templates, credentials, inventories, repositories, accounts,
  organisations, launches and forge webhooks. The guard records it, so no handler has to remember to.
- An entry holds the route, the object's name and the account, never the request body.
- Only what actually happened is recorded: a confirmation that asks first, or a form sent back with
  its errors, changes nothing and leaves no entry.
- Migration 0030 adds the table.

**Dependencies.**

- `golang.org/x/crypto` v0.59.0 (security: GO-2026-5932).
- Image digests for `alpine/ansible:2.21.0`, `bash:5.2`, `bash:5.3` and `alpine/git`, which clones the
  repositories. The chart's default `jobs.gitImage` moves with the last one.

**Every job says who launched it.**

- A launch from the screens records the signed-in account, and a webhook launch records its forge
  (for example "github webhook"). A scheduled run records nobody.
- The name is an annotation on the pod, read back by the archive. It is not part of the spec, so
  the hash does not move.
- It appears on the job's page, in the jobs lists, and in the API as `launchedBy`.
- Archive migration 0005 adds the column. Earlier runs show "—".

**AWX's words.**

- The screens now use AWX's vocabulary. A **Template** is what you author and launch (it was "Job"),
  and a **Job** is one run of it (it was "Execution").
- The pre-filled forms are now **Presets**, and "Run now" is **Launch**.
- URLs do not change: `/jobs` lists templates, `/executions` lists jobs, `/templates` lists presets.
  The README maps each word to its URL and its name in the code.

**A read-only JSON API.**

- `GET /api/v1/{jobs,executions,repositories,credentials,inventories,runtimes}`, and
  `GET /api/v1/executions/<id or Job name>/logs`, which streams the stored output as text.
- It uses the same sign-in as the screens. Not signed in, it answers 401 JSON instead of
  redirecting.
- It also uses the same organisation scope: a reader with no membership gets empty lists.
- Credentials are metadata only. Nothing is written through the API.

**The screens use the console's words.**

- Job instead of Definition, Execution instead of occurrence (the Activity screen is now
  Executions), Disable and Enable instead of Suspend and Resume, Delete instead of Forget, and Stop.
- Only the screens change. URLs, the API of the custom resources (`Definition` stays the kind),
  the database and the logs keep their names. The README has a table mapping one set of words to the
  other.

**Notifications are set from the job's tab, and their targets from the chart.**

- A job's Notifications tab now changes when to notify and which target, for an author. The same
  rules as the edit form apply: only a target the instance has, and a job declared in git is changed
  in git.
- New chart value `notify.targets`: a name and the Secret that holds the webhook URL
  (`existingSecret`, plus `existingSecretKey`, default `url`). The target named `default` becomes
  `KROW_NOTIFY_URL`, and the others `KROW_NOTIFY_<NAME>_URL`. The URL is never written as a value.
  Allow egress to it with `networkPolicy.extraEgressRules`.

**Confirmations are a dialog, and a delete asks for the name.**

- What used to be a confirmation page is now a dialog over the page you clicked on. Without
  JavaScript the page still asks, and the server-side token and the list of exempt routes are
  unchanged.
- Deleting a job, an inventory, a repository, a credential, an account or an organisation asks you
  to type its name. The server checks the name, so a form that skips the dialog still has to carry it.
- A credential is deleted through the same flow and still names the jobs it would break. The old
  two-press `?arm=` row is gone.

**The job form folds, and a launch asks in one place.**

- Each step of the job form is a section that can be collapsed.
- A new **Survey** step gathers the questions and the runtime options a launch may change. The
  options used to sit among the runtime's controls.
- The launch screen asks for both in a single Survey section.
- Field names are unchanged, so what is saved, and the spec hash, stays the same. A round-trip test
  covers it.

**A run has one page, live or archived.**

- `/executions/<Kubernetes Job name>` shows a run that is still going: its output streams on the
  page, with Stop. When the run ends, the page reloads into the archived record at the same address.
- The old live address, `/jobs/<name>/live?job=…`, redirects there.
- The archived page adds the cloned revision and the log state to its details. Relaunch with the
  same values, the Ansible host summary and the download are unchanged.
- **Security:** who may follow a running Job is now decided by the definition named on the Job's
  own label. Before, a reader of one job could follow any other Job in the namespace by naming it
  in `?job=`.

## 0.2.0 — 2026-11-13

**A job's page has tabs.**

- Details, Survey, Schedule & triggers, Executions, Notifications and Manifest. Each tab is its own
  address (`?tab=`), and Details is the default.
- **Manifest** shows the YAML an apply would send for the job: the CronJob, or for an on-demand job
  the Job a launch with the defaults would create, with its ConfigMaps and ServiceAccount. It is
  computed each time the tab opens, never stored, and nothing is sent.
- The header carries the actions (Run now, Edit, Suspend/Resume, Delete) and the badges (suspended,
  managed by Git, drift).

**Addresses by name, sortable lists, and a Schedules view.**

- A job is at `/jobs/<name>` and a run at `/executions/<Kubernetes Job name>`. A job's id still works
  and redirects to its name; so does a run's archive id.
- When a Job retried, its page opens the newest attempt and links the others (`?pod=`).
- The old addresses redirect with a 301: `/definitions/…` to `/jobs/…`, and `/activity` to
  `/executions`. Only GET requests redirect. A form still open on an old address must be reloaded.
- `/hooks/*` is unchanged. **Webhooks already set up on a forge keep working.**
- Jobs, Activity, Repositories, Credentials, Inventories and Runtimes sort by clicking a column
  header (`?sort=&order=`). Runtimes is now a table.
- **Schedules** (`/schedules`) lists every scheduled job with its cron, time zone and next run, plus
  a Suspend/Resume button.
- A job can no longer be named `new`, because that is the address of the form.

**Organisations no longer carry settings of their own.**

- The two per-organisation controls on *Admin › Organisations* are removed: "require a NetworkPolicy"
  and "package cache claim".
- Migration 0029 drops their columns.
- `--job-network-policies` is now the only switch for NetworkPolicies.
- A job still names its own cache PVC. The chart's `cache` block still creates claims to name.
- **If you used either control:** set the flag on the instance, or name the claim on each job.
  Existing CronJobs keep their manifest until they are next applied.

**Runners: one view instead of a screen, and one subchart instead of three.**

- The admin-only Runners screen is now the **Runner pods** view of Activity
  (`/activity?source=runners`). `/runners` redirects there with its filter. The navigation loses an
  entry.
- The chart no longer vendors ARC's runner scale sets (`arcRunnerSet`, `arcRunnerSetSecond`).
  - Install each scale set with GitHub's `gha-runner-scale-set` chart into `arc.namespace`.
  - List each one in `arc.repositories` for its repository link. Links are no longer derived from the
    removed blocks.
  - A leftover `arcRunnerSet:` block is ignored, so **a scale set installed through it is uninstalled
    on the next upgrade**: reinstall it with GitHub's chart first.
- ARC's controller subchart (`arcController.install`) is unchanged.

**Removed: `--crd-authoring` (`crd.authoring`).** The screens no longer write Definition, Runtime,
Project or Inventory resources, and the chart grants only read verbs on them.

- **If you never set it, nothing changes.**
- **If you set it**, the binary now refuses `-crd-authoring` and `KROW_CRD_AUTHORING` at startup with
  an explanation. Drop it from `extraEnv` or args. The chart value is ignored: `--reuse-values`
  upgrades still render, and NOTES.txt warns.
- Objects it published stay in the cluster and are read-only on the screens, like anything declared in
  git. Change them there. Deleting such a resource removes the row through the reconciler.
- *Make a runtime reusable* still generates the catalog file. It no longer offers to apply it.

Why: a screen and a GitOps controller both writing one object is a fight krow could not detect.

**Upgrading runs one migration (0028) that drops what nothing reads**: the `runtime_digest_proposal`
table, never written by any code path, and the `definition.inventory` column that 0017 left in place
as a safety copy when inventories became objects. Nothing you can see changes.

**Fixed on the screens.**

- A viewer is no longer offered Run, Edit, Suspend, Delete or a schedule form on a job, any action on a
  repository, or Edit and Forget on credentials and inventories. Each of those ended in a refusal; the
  guard is unchanged.
- An operator still sees Run and Suspend, and nothing an author does.
- Runtimes › *Use this* opens the job form with that runtime chosen. It used to open the form with the
  first runtime in the list.
- The confirmation for editing a repository now says what happens. Jobs saved on a screen keep the
  values they copied. Jobs declared in git pick the change up at their next reconcile.

## 0.1.0 — 2026-09-08

**The first release.** Nothing before this was published: there was no tag, no image and no LICENSE,
so there is no list of changes against a version anybody ran. Read the README for what it is.

What you get: a compiler from intent to Kubernetes manifests, with an execution archive.
`CronJob` and `Job` from a definition you author on a screen or apply as a custom resource, runtimes
as data in `catalog/`, credentials as Secrets krow writes and can never read back, an archive of
every run, and per-organisation scoping. **Kubernetes executes; krow executes nothing** — delete the
database and every scheduled job keeps running unchanged.

Two things to know before installing. Publishing is new, so this version has had no soak time outside
its author's clusters; and `internal/archive` is shared with KubeCron, which is why its schema moves
independently of the product's.

**Installing.** `helm install` handles everything, custom resources included. **Upgrading an
instance already running from `:main` needs one manual step**, and it is Helm's documented behaviour
rather than something the chart can work around: files under `crds/` are installed on a first install
and **never upgraded**. So apply them by hand, which is safe to repeat:

```sh
kubectl apply -f deploy/helm/krow/crds/
```

Until you do, krow logs that it cannot watch the kinds it does not have and carries on — an instance
whose jobs, repositories and fleets were all created on its screens is a working instance.

**The development record is in
[docs/archive/CHANGELOG-0.1.0-development.md](docs/archive/CHANGELOG-0.1.0-development.md).** It says
which alternative was rejected and which failure the code is shaped around, including for code no one
outside this repository ever ran. Useful, and too long to be a release page.
