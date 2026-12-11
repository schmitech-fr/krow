## What this changes

<!-- One or two sentences. What is different after this than before it. -->

## Why

<!-- The problem, not the patch. If it fixes a bug, what did the bug look like from
     outside? If it is a feature, which situation calls for it? -->

## The gate

> If the product were switched off, must this behaviour keep working?

<!-- **Yes** → it is a Kubernetes manifest field and krow implements none of its logic.
     **No**  → it is product code and stores nothing on the critical path of a running job.

     Delete this section only if the change touches neither behaviour nor storage
     (documentation, comments, formatting). -->

## How it was verified

<!-- Not "tests pass" — what you actually checked. Which test fails without the change?
     Did you run it against --demo? If it changes an emitted manifest, paste the golden
     diff, because that is the change to what reaches a cluster. -->

- [ ] A test fails before this change and passes after it
- [ ] `gofmt -l .` prints nothing, `go vet ./...` and `go test ./...` pass
- [ ] `go tool templ generate` produces no diff (if any `.templ` changed)
- [ ] Checked against [DEFINITION_OF_DONE.md](../blob/main/DEFINITION_OF_DONE.md)

## Anything that would make this wrong

<!-- The assumption you are least sure of. This is the most useful section in the template:
     it tells a reviewer where to look. "Nothing" is a valid answer for a typo fix. -->

## Breaking?

<!-- Anything that changes a stored schema, a manifest krow emits, or a flag. A change to
     an emitted object's *name* is breaking: the old object stays in the cluster under the
     old name and nothing will ever delete it. -->

- [ ] Not breaking
- [ ] Breaking — described above, and the commit carries `!` or a `BREAKING CHANGE:` footer
