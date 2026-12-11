// Package crd is the GitOps door for the library: a Project or an Inventory applied as a Kubernetes
// object, stored by krow as the row the screen would have stored.
//
// Two kinds, and only these two. A repository and a fleet are infrastructure facts — a URL, a host
// list, public host keys — that a team already keeps in git next to the rest of its cluster. A job
// template is not: it is the thing people tune on the screen, and since 2026-11-17 it is authored
// there and only there. The Definition and Runtime CRDs were removed then; migration
// schema/krow/0033_adopt_definitions.sql handed every row the Definition reconciler had created to
// the screen, keeping its id and therefore its history, schedule and CronJob.
//
// Two properties shape everything here.
//
// **The CR is an input, not a second store.** Each reconciler converts, validates and writes through
// the same store the screen uses, with no second set of rules, and refuses rather than adopts a row
// the screen created.
//
// **Nothing here is on the critical path of an execution.** A repository or an inventory is read when
// a job is *applied*, not when it runs. If these reconcilers stop, or the CRDs are uninstalled, every
// CronJob already applied keeps firing.
package crd

import "time"

// Group and Version identify the CRs. They match deploy/helm/krow/crds/.
const (
	Group   = "krow.dev"
	Version = "v1alpha1"
)

// DefaultResync is the informers' period.
//
// Ten minutes, matching the archiving watcher. It is the retry interval for a reconcile that failed
// on a transient error, and the ceiling on how long a row can disagree with its CR — neither of which
// is urgent, because a job that has already been applied keeps running whatever this loop is doing.
const DefaultResync = 10 * time.Minute
