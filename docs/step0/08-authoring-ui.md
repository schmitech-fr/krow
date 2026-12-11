# 8 — The authoring UI

The screen where a job gets created. Added after Step 0 was reviewed, because the
read side alone left no way to answer "how does a person actually make one of these".

## The shape: one form, not three wizards

The obvious design is a wizard per code source — paste a script / clone a repo / use
the image. It is the wrong shape, and the reason is in the model: the code source and
the runtime are **orthogonal axes**. Three wizards would each have to carry the
runtime picker, the parameters, the limits and the schedule, and the day one of them
drifts from the others you have three products.

So there is one form with six numbered steps, and the two axes are radio groups whose
panels switch **in CSS**:

```css
.form:has(#code-snippet:checked) .pane-snippet,
.form:has(#code-git:checked)     .pane-git,
.form:has(#sched-cron:checked)   .pane-cron { display: block; }
```

Two consequences worth keeping. The whole form is a single POST with no client-side
state to lose on a validation failure. And it works with JavaScript disabled — which
matters more here than on a marketing page, because the alternative is an operator
who cannot suspend a job.

HTMX is used for two things only, both of which degrade to nothing: appending a blank
row to the repeatable tables, and the schedule preview.

### The git panel asks for one thing: which repository

Added 2026-08-03, replacing three fields with a picker. A git-sourced job used to take a
free-text clone URL, a branch to ask a forge about and a commit; picking a library
repository merely pre-filled them. All three are gone as inputs, and the reasoning is the
same one that removed the Secret-name field: a value beside the picker that had just filled
it in is an invitation to make the two disagree, and what a job clones is not a good place
for that.

- The **URL** is not read from the POST body at all. `ui.LibraryResolver` derives it from the
  chosen repository, exactly as it derives a Secret name from a chosen credential, so a
  crafted request has nowhere to put one. It is still *shown*, because a name in a dropdown
  is not an answer to "what does this job clone".
- The **revision** is resolved, not typed. A library repository declares a branch — it is
  tracked, not frozen — and a spec must hold a commit, so picking a repository asks the forge
  what that branch points at and the save stores the commit. The box comes back only when
  krow cannot answer: no forge configured (the ordinary state of an air-gapped install), a
  forge that refused, or a repository with no default revision. Each of those says which of
  those three it is.
- **Saving never moves a commit that is already pinned.** Re-resolving on every save would
  mean editing a schedule silently changed what code runs. Re-picking the repository is the
  act that re-pins.

With JavaScript disabled nothing re-renders, and the panel still works because both derived
values are produced on the save path rather than by the fragment. The one trap that needs is
the hidden `gitProjectWas`: changing the picker without a re-render leaves the *previous*
repository's commit in the body, and pinning a new URL at a commit it has never contained is
a clone that fails with "reference is not a tree". The save compares the two and drops the
stale revision.

A job saved before this change whose URL is in no library row keeps running untouched, and
the panel says so — naming the URL — rather than letting the `<select>` silently select
whichever repository sorts first.

### Repeatable rows have no checkboxes, on purpose

Parameters, variables and secret references are rows paired **positionally** from
`r.PostForm["param.name"]`, `r.PostForm["param.type"]` and so on. That only works if
every column submits exactly one value per row — and an unchecked checkbox is simply
*absent* from the POST body. One unchecked "required" box would shift every later
row's values onto the wrong row, silently.

So "required" is a `<select>` with `optional`/`required`. It looks like a small
styling decision and it is a correctness one.
`TestRepeatedRowsPairPositionally` submits a blank row between two filled ones and
asserts nothing shifted.

## On-demand is the default, and the schedule is one field

The model already had the right shape for this: `Schedule *ScheduleSpec`, nullable.
So there is no "job type", no mode, and no state machine.

- **No schedule** → on-demand. Nothing is installed in the cluster until someone
  launches it. `Run now` prompts for parameters and creates one Job.
- **A schedule** → one CronJob, applied once. kube-controller-manager triggers the
  occurrences from then on.

Converting is a plain spec update, which is why it works in **both** directions and
cannot get stuck halfway. The detail page carries an inline cron field and one
button: *Turn into a scheduled job* / *Make it on-demand only*.

`TestScheduleIsANullableFieldNotAMode` asserts the property the conversion depends
on: the same form submitted in both modes produces specs whose hashes differ **only**
by the schedule. If adding a schedule changed anything else, converting an existing
job would silently alter it.

The step-4 copy states the consequence rather than the mechanism, because this is the
one choice on the form that changes the availability regime:

> On demand — *Launching needs krow to be running at that moment. A run already
> launched is an ordinary Job and finishes normally whatever happens to krow.*
>
> On a schedule — *Once saved, this survives krow being stopped: the CronJob is in
> the cluster and kube-controller-manager triggers it.*

### The preview uses the restricted parser

The cron field previews the next three runs as you type, through
`internal/krow/cronspec` — which builds the parser explicitly:

```go
cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
```

`robfig/cron`'s default parser accepts an optional **seconds** field and the CronJob
controller does not. A preview computed by the laxer parser is worse than no preview:
it shows plausible run times for an expression the apiserver will reject, or — worse
— makes someone believe `*/30 * * * * *` runs every 30 seconds.

The preview renders in the schedule's own `timeZone`, never the product's, or the UI
would disagree with the cluster twice a year at DST boundaries. Typing
`*/15 9-18 * * 1-5` on a Saturday previews the following Monday, which is the kind of
mistake a preview exists to catch.

Note that "about every 15m" is deliberately hedged: the gap between two consecutive
runs is not the period for anything irregular. `0 3 * * 1-5` is 24h on a Tuesday and
72h on a Friday.

## Validation: one pass, one place, per-field messages

`model.DefinitionSpec.Validate()` returns a `*ValidationError` holding every problem
at once, each tagged with the field name the form uses. A form that reports the first
error, then the second on resubmit, then the third, is a form people abandon.

Three sources, deliberately separate because they know different things:

| Source | Knows |
|---|---|
| `Form.Spec()` | what parsed — `"one day"` is not a number of seconds |
| `model.Validate` | the rules — every rule, and nothing about the catalog or the cluster |
| `ui.validate` | the two things the model structurally cannot see |

The model package imports no catalog and no cron parser, so two checks live in the
handler: **does this runtime exist**, and **does this expression actually parse**.
`checkNameFree` is there too, turning the store's UNIQUE constraint into a field
message rather than a 500 that loses the form.

A rejected save re-renders the form with the user's own text and a `422`. Never a
redirect: a form that clears itself on error is a form that gets abandoned mid-way.

Messages say what to do, not that something is wrong:

```
code.git.revision   "main" looks like a branch. Pin a full 40-character commit SHA
                    or an annotated tag, or the same definition will run different
                    code on different days.
runtime.image       must be pinned by digest, e.g. registry/repo@sha256:… — a tag
                    can move under you
resources.memoryLimit  "1 GB" is not a Kubernetes quantity (e.g. 100m, 1, 256Mi, 2Gi)
schedule.cron       six fields given. Kubernetes cron has five (minute hour
                    day-of-month month day-of-week) and no seconds field
serviceAccountName  cannot be "krow": that is krow's own identity, and a job holding
                    it could create more jobs
```

`TestDefaultsSatisfyValidate` is the guard that keeps `Defaults()` and `Validate()`
from drifting: every value the defaults fill in is one Validate would otherwise
reject, across all five shapes of definition. A default that stops being acceptable
fails in CI rather than at a user's first save.

### The dependency manager is derived, never asked

The one genuinely non-orthogonal pair among the six code × runtime combinations:
dependencies need a runtime that declares a package manager. Rather than adding a
"package manager" field for the user to get wrong, the manager is read from the
selected runtime descriptor. Choose `python-3.12` and list `requests==2.32.3`, and
`pip` is implied. Choose a runtime that declares none, and the message says so:

> the bash-5.2 runtime declares no package manager, so these cannot be installed.
> Pick a runtime that does, or use a custom image with them already inside.

## What the form cannot do, and says so

**Nothing is applied.** The emitter is not written. Definitions are stored — really
stored, same schema, same hash, same store — and the cluster side is a stub:

```go
type Applier interface {
	Apply(ctx, d Definition) (Applied, error)
	Launch(ctx, d Definition, params ParameterValues) (Launched, error)
}
```

Both implementations exist. `apply.Cluster` is the real one; `apply.Unavailable` refuses and
names the reason, and whichever is wired, the reason is rendered as a bar on every page. In
demo mode:

> Demo mode: everything here is real except the cluster. Definitions are stored, manifests are
> compiled and applied to an in-process fake Kubernetes you can inspect — but nothing schedules
> and nothing runs. Every run in the history was generated, including the ones you launch
> yourself.

That sentence is the point of the design, not a placeholder to remove later. A `Run` button
that returns 200 and does nothing is worse than no button, because the operator concludes the
job ran — so demo mode does the opposite of nothing and says exactly what it did. The launch
creates a real Job in the fake cluster and records the occurrence a kubelet would have
produced, and the run's own output says no container ran. CI asserts both, so neither the
success nor the disclosure can regress into silence.

Choosing between the two appliers is `newApplier` in `cmd/krow/main.go`; no handler knows
which it got.

## Two smaller decisions

**Every mutation is a POST.** Not for REST's sake: a GET that changes state is a GET
a browser prefetcher, a link checker or a bookmark will eventually fire on its own,
and one of these mutations creates a Job.

**Deleting a definition leaves the CronJob running.** Stopping scheduled work has to
be an explicit act, not a side effect of tidying a list. The archive keeps its rows
either way — history is not owned by the thing that happened to create it. Suspend is
the stop button, and it is a Kubernetes field, so a job suspended before krow goes
down stays suspended.

**Concurrent edits conflict rather than merge.** The form echoes the generation in a
hidden field; `Update` guards on it. On a conflict the UI says someone else saved,
keeps the user's text, and refuses to overwrite — guessing which change wins is how
an edit silently disappears.

## Identity is fixed after creation

Name and namespace render disabled on the edit form and resubmit hidden. The name is
baked into every emitted object's name, so allowing a rename would orphan the
CronJob that still carries the old one. Renaming means creating a new definition —
which is honest about what actually has to happen in the cluster.
