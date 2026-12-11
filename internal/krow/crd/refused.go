package crd

import (
	"cmp"
	"slices"
	"strings"
	"sync"
	"time"
)

// A library custom resource that krow refused, kept so a screen can say so.
//
// The gap this closes, in the words of the person who hit it: "I added a job, the secret was not
// there yet, there was an error in the logs and I saw nothing in the UI." That is exactly what
// happened — a CR that fails validation is never stored, so it exists in `kubectl get` and in krow's
// log and nowhere else. Somebody who applied an object and cannot find it has no way to learn why
// from the product. (The words were said about a Definition CR, a kind krow no longer reads; the
// Project and Inventory reconcilers keep the answer.)
//
// Two things this is deliberately not.
//
// **It is not a stored row.** Writing the invalid spec to the database so it shows up in the
// list would put a job in the store that references a credential nobody registered — validation
// exists precisely to keep that out, and a row that cannot legally be launched is a row every other
// screen then has to special-case.
//
// **It is not state on the path of a running job.** The snapshot lives in memory and is rebuilt
// from what the informer delivers, so it survives nothing and needs to survive nothing: on restart
// the first pass re-reads every CR and re-derives it. Losing it costs a screen its explanation
// until the next resync, and costs no job anything.
type Refusal struct {
	// Namespace and Name identify the custom resource, which is what somebody has to go and edit.
	Namespace string
	Name      string
	// Reason is the message krow already writes to .status.message — the validator's own wording,
	// which names the field and what to do.
	Reason string
	// Since is when this refusal was first seen, not when it was last re-checked. A refusal that has
	// stood for three days reads differently from one thirty seconds old, and the second is usually
	// somebody mid-edit.
	Since time.Time
}

// refusals is the snapshot, keyed by namespace/name.
type refusals struct {
	mu   sync.RWMutex
	byID map[string]Refusal
}

// refuse records that a CR was not turned into a definition, keeping the original timestamp when
// the same object is refused again for the same reason.
//
// Keeping Since is the point: the reconciler re-reads every CR on each resync, so a naive write
// would reset the age every ten minutes and the screen would report every long-standing refusal as
// brand new.
func (r *refusals) refuse(namespace, name, reason string, now time.Time) {
	key := namespace + "/" + name
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byID == nil {
		r.byID = map[string]Refusal{}
	}
	if was, ok := r.byID[key]; ok && was.Reason == reason {
		return
	}
	r.byID[key] = Refusal{Namespace: namespace, Name: name, Reason: reason, Since: now}
}

// accept clears any refusal for this object. Called on every successful reconcile, including the
// one where the missing credential is finally registered — which is the moment the screen has to
// stop complaining without anybody pressing anything.
func (r *refusals) accept(namespace, name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.byID, namespace+"/"+name)
}

// snapshot returns the current refusals, oldest first.
//
// Oldest first because the list is a work queue for a human: the one that has been broken longest
// is the one nobody has noticed. A copy, so a caller iterating it cannot be racing a reconcile.
func (r *refusals) snapshot() []Refusal {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Refusal, 0, len(r.byID))
	for _, v := range r.byID {
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b Refusal) int {
		return cmp.Or(a.Since.Compare(b.Since), strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name))
	})
	return out
}

// Refused is the same question asked of each library reconciler.
//
// One method per kind rather than one shared type, because the *screens* are what differ: a refused
// Project belongs above Repositories and a refused Inventory above Inventories. Each screen asks its
// own reconciler, so nothing has to carry a kind around and no screen can list another kind's
// refusals.
//
// They were missing until 2026-09-08, which re-created for them exactly the gap this file's header
// records in the words of the person who hit it: *"I added a job, the secret was not there yet, there
// was an error in the logs and I saw nothing in the UI."* A Project CR refused for a dangling
// credential, or for an ssh URL with no host key, reported itself to `.status.message` and to the log
// and to nothing a person looks at.
// Refused reports the Project custom resources krow would not store.
func (r *ProjectReconciler) Refused() []Refusal { return r.refused.snapshot() }

// Refused reports the Inventory custom resources krow would not store.
func (r *InventoryReconciler) Refused() []Refusal { return r.refused.snapshot() }

// record folds a reconcile's outcome into the snapshot.
//
// One funnel for the two library reconcilers, called from their `report`, which is the single place
// that already knows both halves. The condition is `!stored` and not "there is a message": an
// inventory that stored *and* carries a warning — hosts with no host key — is not a refusal, and
// listing it as one would put a working fleet in the panel that means "this does not exist".
func (r *refusals) record(namespace, name, message string, stored bool, now time.Time) {
	if stored {
		r.accept(namespace, name)
		return
	}
	if message == "" {
		// Not stored and no reason is a bug rather than a refusal, and inventing a reason here would
		// put an empty row on a screen. The caller's own log line is the trace.
		return
	}
	r.refuse(namespace, name, message, now)
}
