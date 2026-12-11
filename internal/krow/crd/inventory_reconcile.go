package crd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// InventoryStore is what the reconciler needs from the library. Narrow on purpose: this package
// knows nothing about SQLite, and a wider interface would be an invitation to reach for the rest.
type InventoryStore interface {
	GetInventoryByName(ctx context.Context, namespace, name string, scope model.Scope) (model.Inventory, error)
	CreateInventory(ctx context.Context, inv model.Inventory) (model.Inventory, error)
	UpdateInventory(ctx context.Context, inv model.Inventory) error
	DeleteInventory(ctx context.Context, id string) error
	DefinitionsUsingInventory(ctx context.Context, namespace, name string) ([]string, error)
}

// InventorySourceSyncer starts the sync of a repository an inventory reads its hosts from, if one is
// due (apply.RepoSyncer.Sync without force). Best effort: the inventory is stored either way, and its
// page says it is not synced.
type InventorySourceSyncer interface {
	SyncSource(ctx context.Context, namespace, project string)
}

// InventoryReconciler keeps the library's inventories in step with the Inventory CRs.
//
// Per object, like the Definition reconciler and unlike the Runtime one: an inventory has an
// identity, is referenced by name, and is a row rather than a value — so replacing the whole set on
// every event would mean deleting and recreating rows that definitions point at.
type InventoryReconciler struct {
	Client dynamic.Interface
	Store  InventoryStore
	// Namespace is the jobs namespace the library is keyed on — the same one the screens use, so a
	// CR-declared inventory and a screen-declared one land in one list rather than two.
	Namespace string
	// Organisation owns every inventory this reconciler stores. Configuration, not a field of the CR,
	// for the reason in Definition.ToModel: '' is a row no scope admits.
	Organisation string
	// WatchNamespace is where Inventory CRs are read from — krow's own namespace, like Definitions.
	WatchNamespace string
	Logger         *slog.Logger
	Resync         time.Duration
	// Sources starts a sync of the repository a stored inventory takes its hosts from, when that
	// repository's last sync did not read the file. Nil syncs nothing: the repository's Sync button
	// still does.
	Sources InventorySourceSyncer

	// refused is what a screen reads to say which custom resources krow would not store, and why.
	// See refused.go. Note the asymmetry this kind introduces: an inventory can store *and* carry a
	// message — hosts with no host key — and that is a warning on a working fleet rather than a
	// refusal, which is why refusals.record keys on `stored` and not on the message.
	refused refusals

	now func() time.Time
}

// NewInventory returns an InventoryReconciler with the conventional defaults.
func NewInventory(client dynamic.Interface, store InventoryStore,
	namespace, watchNamespace, organisation string, logger *slog.Logger) *InventoryReconciler {
	return &InventoryReconciler{
		Client: client, Store: store,
		Namespace: namespace, WatchNamespace: watchNamespace, Organisation: organisation,
		Logger: logger,
		Resync: DefaultResync,
		now:    func() time.Time { return time.Now().UTC() },
	}
}

// Prime stores every Inventory CR once, synchronously, before the Definition reconciler starts.
//
// The same ordering argument as RuntimeReconciler.Prime, and here it is sharper. A Definition naming
// an inventory that is not in the library yet fails its apply with "inventory X: not found" — so
// starting the definition reconciler first would mean every restart began by reporting a fault on
// perfectly good jobs and healing itself ten minutes later. A self-healing wrong answer is the worst
// kind: nobody watching for ten minutes ever sees it heal.
func (r *InventoryReconciler) Prime(ctx context.Context) error {
	list, err := r.Client.Resource(InventoryGVR).Namespace(r.WatchNamespace).
		List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list Inventory resources in %s: %w", r.WatchNamespace, err)
	}
	for i := range list.Items {
		if err := r.Reconcile(ctx, &list.Items[i]); err != nil {
			r.Logger.Warn("could not prime an Inventory",
				"inventory", list.Items[i].GetName(), "err", err)
		}
	}
	return nil
}

// Run watches Inventories until the context is cancelled.
func (r *InventoryReconciler) Run(ctx context.Context) error {
	resync := r.Resync
	if resync <= 0 {
		resync = DefaultResync
	}
	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(
		r.Client, resync, r.WatchNamespace, nil)
	informer := factory.ForResource(InventoryGVR).Informer()

	if err := informer.SetWatchErrorHandler(func(_ *cache.Reflector, err error) {
		// Logged, never fatal — the same call as the Runtime watch. An instance running against a
		// cluster where only the Definition CRD was installed still has every inventory registered
		// through the screen, and that is a working krow.
		r.Logger.Error("cannot watch Inventory resources; is the CRD installed? "+
			"(deploy/helm/krow/crds). Inventories registered on the screen are unaffected", "err", err)
	}); err != nil {
		return fmt.Errorf("install the Inventory watch error handler: %w", err)
	}

	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { r.onChange(ctx, obj) },
		UpdateFunc: func(_, obj any) { r.onChange(ctx, obj) },
		DeleteFunc: func(obj any) { r.OnDelete(ctx, obj) },
	}); err != nil {
		return fmt.Errorf("register the Inventory handler: %w", err)
	}

	go informer.Run(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
		return ctx.Err()
	}
	// Announced, like the Definition and Runtime watches beside it, and its absence cost an
	// afternoon: with no such line the only way to tell a running reconciler from one that was never
	// wired was to read the binary's source. A component that watches silently is a component whose
	// absence is indistinguishable from its presence.
	r.Logger.Info("watching Inventory resources", "namespace", r.WatchNamespace)
	<-ctx.Done()
	return nil
}

func (r *InventoryReconciler) onChange(ctx context.Context, obj any) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		r.Logger.Warn("an Inventory event carried something that is not an object")
		return
	}
	if err := r.Reconcile(ctx, u); err != nil {
		r.Logger.Warn("could not reconcile an Inventory", "inventory", u.GetName(), "err", err)
	}
}

// Reconcile stores one Inventory CR.
func (r *InventoryReconciler) Reconcile(ctx context.Context, u *unstructured.Unstructured) error {
	cr, err := InventoryFromUnstructured(u)
	if err != nil {
		return r.report(ctx, u, InventoryStatus{Message: err.Error()})
	}
	inv := cr.ToModel(r.Namespace, r.Organisation)

	// The same validator the screen runs, on the same spec. A second set of rules here would be a
	// second definition of what a legal inventory is, and the two would diverge on the first change.
	if err := model.ValidateName(inv.Name, inv.Namespace); err != nil {
		return r.report(ctx, u, InventoryStatus{Message: err.Error()})
	}
	if err := inv.Spec.Validate(); err != nil {
		return r.report(ctx, u, InventoryStatus{Message: err.Error()})
	}

	stored, err := r.upsert(ctx, inv)
	if err != nil {
		return r.report(ctx, u, InventoryStatus{Message: err.Error()})
	}

	// The coverage, reported rather than refused. A fleet whose host keys have not been scanned is a
	// legitimate intermediate state — the file may be about to be filled in by the next commit — and
	// refusing to store it would leave every definition referencing it unappliable for the sake of a
	// warning. What must not happen is silence: a definition against an uncovered inventory fails
	// against every host, so the status says so and the screen shows it on the row.
	if src := stored.Spec.Source; src != nil && r.Sources != nil {
		r.Sources.SyncSource(ctx, stored.Namespace, src.Project)
	}
	st := InventoryStatus{Stored: true, InventoryID: stored.UID, ObservedGeneration: u.GetGeneration()}
	if missing, cerr := stored.Spec.Coverage(); cerr == nil && len(missing) > 0 {
		st.Message = fmt.Sprintf("stored, but %d of its hosts have no host key: %v. "+
			"A play with host key checking on fails against those.", len(missing), missing)
	}
	return r.report(ctx, u, st)
}

// upsert creates or updates the library row for a CR.
//
// A CR never adopts an inventory somebody registered on the screen. The two doors would otherwise
// fight: an Argo sync would overwrite a fleet list edited on the form, silently and every ten
// minutes, and the person who made the edit would have no way to see why it kept reverting. The
// refusal names the conflict instead, which is a thing somebody can act on — rename the CR, or
// forget the screen-made row and let git own it.
func (r *InventoryReconciler) upsert(ctx context.Context, inv model.Inventory) (model.Inventory, error) {
	existing, err := r.Store.GetInventoryByName(ctx, inv.Namespace, inv.Name, model.AllOrganisations())
	switch {
	case errors.Is(err, port.ErrNotFound):
		return r.Store.CreateInventory(ctx, inv)
	case err != nil:
		return model.Inventory{}, fmt.Errorf("read inventory %s: %w", inv.Name, err)
	}
	if existing.ManagedBy != inv.ManagedBy {
		return model.Inventory{}, fmt.Errorf(
			"an inventory named %q already exists and this custom resource does not declare it "+
				"(it is %s). Two owners for one fleet list means an Argo sync silently reverting an "+
				"edit made on the screen every ten minutes. Rename the custom resource, or forget "+
				"the existing inventory and let git own it",
			inv.Name, managedByLabel(existing.ManagedBy))
	}
	existing.Spec = inv.Spec
	// Scanned-at is not carried from the CR, because a host key file written in git was not fetched
	// by krow and a date over something somebody committed by hand is worse than no date.
	//
	// **But it is no longer cleared, and that changed on 2026-09-08.** The old rule held while only
	// git-declared inventories had custom resources. Once the screen publishes one, a fleet scanned
	// and saved on the form becomes CR-declared by that very save — and the informer event it
	// causes arrives seconds later and would wipe the stamp it had just written. Press **Scan
	// hosts**, save, and the list reports the host keys as never scanned. `ScannedAt` exists
	// precisely so that "pasted" and "scanned three weeks ago" do not look alike, and clearing it
	// here destroyed that distinction for every published fleet.
	//
	// Leaving the stored value alone is the honest answer to both cases at once: a scan krow
	// performed is a fact about this instance and survives, and a file that arrived from git was
	// never scanned so there is nothing to preserve — the column stays NULL, which is what the
	// screen renders as "never".
	_ = existing.ScannedAt
	if err := r.Store.UpdateInventory(ctx, existing); err != nil {
		return model.Inventory{}, fmt.Errorf("update inventory %s: %w", inv.Name, err)
	}
	return existing, nil
}

// OnDelete removes the library row when its CR goes away — and refuses while a job still names it.
//
// Exported because it is the half of the contract Reconcile does not cover, and the half whose
// failures are silent: a row that outlives its resource is one the screen still offers and no
// object declares. An informer handler that only a running informer can reach is one nothing tests.
//
// The refusal is the same one the screen makes and for the same reason: a definition *references* an
// inventory rather than copying it, so deleting one leaves a job with no hosts, and ansible with no
// inventory does not fail. It runs against an implicit localhost and reports success. Here the
// refusal can only be logged, since the CR is already gone from the cluster — so it is logged at
// error, and the row stays until the definitions are re-pointed.
func (r *InventoryReconciler) OnDelete(ctx context.Context, obj any) {
	if tomb, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tomb.Obj
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return
	}
	// The object is gone, so its refusal goes with it — see ProjectReconciler.OnDelete.
	r.refused.accept(u.GetNamespace(), u.GetName())

	inv, err := r.Store.GetInventoryByName(ctx, r.Namespace, u.GetName(), model.AllOrganisations())
	if err != nil {
		return
	}
	if inv.ManagedBy != u.GetNamespace()+"/"+u.GetName() {
		// Somebody else's row with the same name. Leaving it is the whole point of upsert's refusal.
		return
	}
	used, err := r.Store.DefinitionsUsingInventory(ctx, inv.Namespace, inv.Name)
	switch {
	case err != nil:
		r.Logger.Error("an Inventory custom resource was deleted and krow could not check which jobs "+
			"run against it, so the inventory was kept", "inventory", inv.Name, "err", err)
		return
	case len(used) > 0:
		r.Logger.Error("an Inventory custom resource was deleted while jobs still run against it, so "+
			"the inventory was kept. A job with no inventory does not fail — ansible runs against an "+
			"implicit localhost and reports success having touched nothing. Re-point these jobs first",
			"inventory", inv.Name, "definitions", used)
		return
	}
	if err := r.Store.DeleteInventory(ctx, inv.UID); err != nil {
		r.Logger.Warn("could not delete the inventory of a removed custom resource",
			"inventory", inv.Name, "err", err)
	}
}

// InventoryStatus is what the reconciler writes back to `.status`.
type InventoryStatus struct {
	Stored             bool
	InventoryID        string
	Message            string
	ObservedGeneration int64
}

func (r *InventoryReconciler) report(ctx context.Context, u *unstructured.Unstructured, st InventoryStatus) error {
	now := r.now()
	obj := u.DeepCopy()
	status := map[string]any{
		"stored":     st.Stored,
		"observedAt": now.Format(time.RFC3339),
	}
	if st.ObservedGeneration != 0 {
		status["observedGeneration"] = st.ObservedGeneration
	}
	for k, v := range map[string]string{"inventoryID": st.InventoryID, "message": st.Message} {
		if v != "" {
			status[k] = v
		}
	}
	// Before the apiserver write, for the reason ProjectReconciler.report gives: the explanation a
	// screen shows must not depend on the call that is already failing.
	r.refused.record(u.GetNamespace(), u.GetName(), st.Message, st.Stored, now)

	if err := unstructured.SetNestedMap(obj.Object, status, "status"); err != nil {
		return fmt.Errorf("build status for %s: %w", u.GetName(), err)
	}

	_, err := r.Client.Resource(InventoryGVR).Namespace(u.GetNamespace()).
		UpdateStatus(ctx, obj, metav1.UpdateOptions{})
	switch {
	case err == nil:
	case apierrors.IsNotFound(err), apierrors.IsConflict(err):
		// Gone, or changed under us. The next event carries the new object.
	default:
		r.Logger.Warn("could not write the status of an Inventory; the row itself is unaffected",
			"inventory", u.GetNamespace()+"/"+u.GetName(), "err", err)
	}
	// The reconcile's own outcome is the message, not the status write — returning an error for a
	// validation failure would make the informer log it as a retryable fault every ten minutes when
	// what it needs is a person editing the CR.
	if st.Message != "" && !st.Stored {
		r.Logger.Info("an Inventory was not stored", "inventory", u.GetName(), "reason", st.Message)
	}
	return nil
}

// managedByLabel renders the owner of an existing row for a refusal message.
func managedByLabel(managedBy string) string {
	if managedBy == "" {
		return "registered on the screen"
	}
	return "declared by " + managedBy
}
