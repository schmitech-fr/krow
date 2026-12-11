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

// ProjectStore is what the reconciler needs from the library. Narrow on purpose: this package knows
// nothing about SQLite, and a wider interface would be an invitation to reach for the rest.
type ProjectStore interface {
	GetProjectByName(ctx context.Context, namespace, name string, scope model.Scope) (model.Project, error)
	CreateProject(ctx context.Context, p model.Project) (model.Project, error)
	UpdateProject(ctx context.Context, p model.Project) error
	DeleteProject(ctx context.Context, id string) error
	DefinitionsUsingProject(ctx context.Context, namespace, name string) ([]string, error)
	// GetCredentialByName resolves the credential a repository names, so a CR referencing one that
	// is not registered is refused here rather than at the first clone. The screen makes the same
	// check — see ui.checkProjectCredential — and a CR that skipped it would be a second, laxer
	// definition of a valid repository.
	GetCredentialByName(ctx context.Context, namespace, name string, scope model.Scope) (model.Credential, error)
}

// ProjectMirror writes a repository's non-secret configuration into a ConfigMap.
//
// Optional and best effort, exactly as it is on the screen: the row is the source of truth and the
// mirror is what makes the library legible from `kubectl`. It is an interface here rather than
// library.Mirror so this package keeps its dependency list short, and nil-able so a reconciler in a
// test needs no cluster.
type ProjectMirror interface {
	PutProject(ctx context.Context, p model.Project) error
}

// ProjectFollowers is the templates following a repository (package follow), as the reconciler sees
// them: a check before a CR is stored, and the move after. Nil-able, so a reconciler in a test needs
// no definitions.
type ProjectFollowers interface {
	// CheckRevision refuses a repository with no revision while templates follow it.
	CheckRevision(ctx context.Context, p model.Project) error
	// Follow moves those templates to the stored repository and re-applies them.
	Follow(ctx context.Context, p model.Project)
}

// ProjectSyncer starts a repository's sync Job when its variables are not current (apply.RepoSyncer).
// Nil-able, so a reconciler in a test needs no cluster.
type ProjectSyncer interface {
	Sync(ctx context.Context, p model.Project, force bool) (bool, error)
}

// ProjectReconciler keeps the library's repositories in step with the Project CRs.
//
// Per object, like the Definition and Inventory reconcilers and unlike the Runtime one: a repository
// has an identity, is referenced by name, and is a row rather than a value — so replacing the whole
// set on every event would mean deleting and recreating rows that definitions record as their
// provenance.
type ProjectReconciler struct {
	Client dynamic.Interface
	Store  ProjectStore
	Mirror ProjectMirror
	// Followers re-resolves the templates following each stored repository: a CR changing its
	// revision is how a GitOps repository bump reaches the CronJobs.
	Followers ProjectFollowers
	// Syncer reads the repository's host_vars and group_vars again when its revision moved. Never
	// forced: an informer resync of an unchanged CR starts nothing.
	Syncer ProjectSyncer
	// Namespace is the jobs namespace the library is keyed on — the same one the screens use, so a
	// CR-declared repository and a screen-declared one land in one list rather than two.
	Namespace string
	// Organisation owns every repository this reconciler stores. Configuration, not a field of the
	// CR, for the reason Project.ToModel gives.
	Organisation string
	// WatchNamespace is where Project CRs are read from — krow's own namespace, like Definitions.
	WatchNamespace string
	Logger         *slog.Logger
	Resync         time.Duration

	// refused is what a screen reads to say which custom resources krow would not store, and why.
	// In memory and rebuilt from the informer — see refused.go for why it is neither a stored row
	// nor state anything depends on.
	refused refusals

	now func() time.Time
}

// NewProject returns a ProjectReconciler with the conventional defaults.
func NewProject(client dynamic.Interface, store ProjectStore, mirror ProjectMirror,
	namespace, watchNamespace, organisation string, logger *slog.Logger) *ProjectReconciler {
	return &ProjectReconciler{
		Client: client, Store: store, Mirror: mirror,
		Namespace: namespace, WatchNamespace: watchNamespace, Organisation: organisation,
		Logger: logger,
		Resync: DefaultResync,
		now:    func() time.Time { return time.Now().UTC() },
	}
}

// Prime stores every Project CR once, synchronously, before the Definition reconciler starts.
//
// The same ordering argument as RuntimeReconciler.Prime and InventoryReconciler.Prime, and it is
// this one that the definition path depends on most directly: since 2026-08-03 a git-sourced
// definition takes its clone URL from a library row and from nothing else, so a Definition CR naming
// a repository that is not stored yet is refused outright — "unknown repository" on every restart,
// healing ten minutes later. A self-healing wrong answer is the worst kind: nobody watching for ten
// minutes ever sees it heal.
func (r *ProjectReconciler) Prime(ctx context.Context) error {
	list, err := r.Client.Resource(ProjectGVR).Namespace(r.WatchNamespace).
		List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list Project resources in %s: %w", r.WatchNamespace, err)
	}
	for i := range list.Items {
		if err := r.Reconcile(ctx, &list.Items[i]); err != nil {
			r.Logger.Warn("could not prime a Project",
				"project", list.Items[i].GetName(), "err", err)
		}
	}
	return nil
}

// Run watches Projects until the context is cancelled.
func (r *ProjectReconciler) Run(ctx context.Context) error {
	resync := r.Resync
	if resync <= 0 {
		resync = DefaultResync
	}
	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(
		r.Client, resync, r.WatchNamespace, nil)
	informer := factory.ForResource(ProjectGVR).Informer()

	if err := informer.SetWatchErrorHandler(func(_ *cache.Reflector, err error) {
		// Logged, never fatal — the same call as the Runtime and Inventory watches. `crds/` is
		// installed on first install and never upgraded by helm, so an instance whose cluster
		// predates this CRD is an ordinary state, and one whose repositories were all registered on
		// the screen is a working krow.
		r.Logger.Error("cannot watch Project resources; is the CRD installed? "+
			"(kubectl apply -f deploy/helm/krow/crds/krow.dev_projects.yaml). Repositories "+
			"registered on the screen are unaffected", "err", err)
	}); err != nil {
		return fmt.Errorf("install the Project watch error handler: %w", err)
	}

	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { r.onChange(ctx, obj) },
		UpdateFunc: func(_, obj any) { r.onChange(ctx, obj) },
		DeleteFunc: func(obj any) { r.OnDelete(ctx, obj) },
	}); err != nil {
		return fmt.Errorf("register the Project handler: %w", err)
	}

	go informer.Run(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
		return ctx.Err()
	}
	// Announced, like the three watches beside it: a component that watches silently is one whose
	// absence is indistinguishable from its presence.
	r.Logger.Info("watching Project resources", "namespace", r.WatchNamespace)
	<-ctx.Done()
	return nil
}

func (r *ProjectReconciler) onChange(ctx context.Context, obj any) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		r.Logger.Warn("a Project event carried something that is not an object")
		return
	}
	if err := r.Reconcile(ctx, u); err != nil {
		r.Logger.Warn("could not reconcile a Project", "project", u.GetName(), "err", err)
	}
}

// Reconcile stores one Project CR.
func (r *ProjectReconciler) Reconcile(ctx context.Context, u *unstructured.Unstructured) error {
	cr, err := ProjectFromUnstructured(u)
	if err != nil {
		return r.report(ctx, u, ProjectStatus{Message: err.Error()})
	}
	p := cr.ToModel(r.Namespace, r.Organisation)

	// The same validator the screen runs, on the same spec. A second set of rules here would be a
	// second definition of what a legal repository is, and the two would diverge on the first
	// change. Note what ProjectSpec.Validate already covers and an OpenAPI schema could not: the
	// clone URL goes through model.CheckCloneURL, which is what refuses `ext::sh -c …` and a URL
	// carrying a token, and an ssh:// URL is refused without a host key keyed on the host in it.
	if err := model.ValidateName(p.Name, p.Namespace); err != nil {
		return r.report(ctx, u, ProjectStatus{Message: err.Error()})
	}
	if err := p.Spec.Validate(); err != nil {
		return r.report(ctx, u, ProjectStatus{Message: err.Error()})
	}
	if err := r.checkCredential(ctx, p); err != nil {
		return r.report(ctx, u, ProjectStatus{Message: err.Error()})
	}
	if r.Followers != nil {
		if err := r.Followers.CheckRevision(ctx, p); err != nil {
			return r.report(ctx, u, ProjectStatus{Message: "defaultRevision: " + err.Error()})
		}
	}

	stored, err := r.upsert(ctx, p)
	if err != nil {
		return r.report(ctx, u, ProjectStatus{Message: err.Error()})
	}
	r.mirror(ctx, stored)
	if r.Syncer != nil {
		if _, err := r.Syncer.Sync(ctx, stored, false); err != nil {
			r.Logger.Warn("start a repository sync", "project", stored.Name, "err", err)
		}
	}
	if r.Followers != nil {
		r.Followers.Follow(ctx, stored)
	}

	return r.report(ctx, u, ProjectStatus{
		Stored: true, ProjectID: stored.UID, ObservedGeneration: u.GetGeneration(),
	})
}

// checkCredential refuses a repository naming a credential that cannot clone it.
//
// Refused rather than reported, unlike an inventory's host key coverage, and the difference is what
// each failure costs. An inventory with no host keys is a legitimate intermediate state — the next
// commit may fill it in — and refusing it would leave every definition against that fleet
// unappliable for the sake of a warning. A repository pointing at a credential that does not exist
// cannot be stored usefully at all: ui.LibraryResolver would have nothing to resolve, so every
// definition authored from it is refused anyway, one layer further from the mistake.
func (r *ProjectReconciler) checkCredential(ctx context.Context, p model.Project) error {
	ref := p.Spec.CredentialRef
	if ref == "" {
		// A public repository over https. Legitimate and common.
		return nil
	}
	// Scoped to the organisation this reconciler stores into, and the first version of this was
	// wrong in a way worth recording. It read with `AllOrganisations()`, arguing that refusing a
	// credential an administrator had registered elsewhere was a policy call this component should
	// not make. But nothing downstream is that permissive: `ui.LibraryResolver` resolves a
	// definition's credential within the definition's own scope, so a wide read here accepted a
	// repository whose credential no job authored from it could ever use — stored, `status.stored:
	// true`, green on the Repositories screen, and every definition from it refused one layer away
	// with "no credential named … is registered". That is precisely the mistake this check exists
	// to catch, moved one step further from its cause.
	cred, err := r.Store.GetCredentialByName(ctx, p.Namespace, ref, model.ScopeOf(r.Organisation))
	switch {
	case errors.Is(err, port.ErrNotFound):
		return fmt.Errorf("credentialRef: no credential named %q is registered. Register it first — "+
			"a credential is a Secret krow created, so it cannot be declared as a custom resource; "+
			"use the Credentials screen, or leave this empty for a public repository", ref)
	case err != nil:
		return fmt.Errorf("credentialRef: could not read credential %q: %w", ref, err)
	case !cred.Spec.Type.UsableForGit():
		return fmt.Errorf("credentialRef: %q is a %s credential, which cannot authenticate a git "+
			"clone. Use a git-token or an ssh credential", ref, cred.Spec.Type)
	}
	return nil
}

// upsert creates or updates the library row for a CR.
//
// A CR never adopts a repository somebody registered on the screen. The two doors would otherwise
// fight: an Argo sync would overwrite a URL corrected on the form, silently and every ten minutes,
// and the person who made the correction would have no way to see why it kept reverting. The
// refusal names the conflict instead, which is something somebody can act on — rename the CR, or
// forget the screen-made row and let git own it.
func (r *ProjectReconciler) upsert(ctx context.Context, p model.Project) (model.Project, error) {
	existing, err := r.Store.GetProjectByName(ctx, p.Namespace, p.Name, model.AllOrganisations())
	switch {
	case errors.Is(err, port.ErrNotFound):
		return r.Store.CreateProject(ctx, p)
	case err != nil:
		return model.Project{}, fmt.Errorf("read repository %s: %w", p.Name, err)
	}
	if existing.ManagedBy != p.ManagedBy {
		return model.Project{}, fmt.Errorf(
			"a repository named %q already exists and this custom resource does not declare it "+
				"(it is %s). Two owners for one repository means an Argo sync silently reverting a "+
				"correction made on the screen every ten minutes. Rename the custom resource, or "+
				"forget the existing repository and let git own it",
			p.Name, managedByLabel(existing.ManagedBy))
	}
	existing.Spec = p.Spec
	// Not carried from the CR, for the reason Project.ToModel gives: a host key committed to git was
	// not fetched by krow. **Nor cleared** — see InventoryReconciler.upsert, which had the same line
	// and where it was actively destructive: once the screen publishes, a repository scanned on the
	// form becomes CR-declared by that save, and the informer event it causes would wipe the stamp
	// it had just written. Harmless here today only because no screen sets this field yet, which is
	// a reason to fix it now rather than a reason to leave it.
	_ = existing.HostKeysScannedAt
	if err := r.Store.UpdateProject(ctx, existing); err != nil {
		return model.Project{}, fmt.Errorf("update repository %s: %w", p.Name, err)
	}
	return existing, nil
}

// OnDelete removes the library row when its CR goes away.
//
// Exported because it is the half of the contract Reconcile does not cover, and the half whose
// failures are silent: a row that outlives its resource is one the screen still offers and no
// object declares. An informer handler that only a running informer can reach is one nothing tests.
//
// It does **not** refuse while a definition still names the repository, and that is the deliberate
// difference from InventoryReconciler.onDelete. A definition *copies* a repository's URL, revision
// and resolved credential into its own spec when it is saved — which is what makes an emitted
// manifest reproducible — so every job already in the cluster keeps cloning exactly what it cloned
// yesterday. A definition *references* an inventory, and a play with no inventory does not fail: it
// runs against an implicit localhost and reports success having touched nothing, which is why that
// one refuses and this one does not.
//
// What is lost is the ability to author a *new* job from that repository, so the definitions are
// named in the log: the same list the Repositories screen shows as a warning before deleting.
func (r *ProjectReconciler) OnDelete(ctx context.Context, obj any) {
	if tomb, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tomb.Obj
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return
	}
	// Whatever else happens, the object is gone, so its refusal must go with it. Without this a
	// Project CR that was refused and then deleted stays in the panel for the life of the process,
	// naming an object `kubectl get` no longer returns.
	r.refused.accept(u.GetNamespace(), u.GetName())

	p, err := r.Store.GetProjectByName(ctx, r.Namespace, u.GetName(), model.AllOrganisations())
	if err != nil {
		return
	}
	if p.ManagedBy != u.GetNamespace()+"/"+u.GetName() {
		// Somebody else's row with the same name. Leaving it is the whole point of upsert's refusal.
		return
	}
	if used, err := r.Store.DefinitionsUsingProject(ctx, p.Namespace, p.Name); err == nil && len(used) > 0 {
		r.Logger.Info("a Project custom resource was deleted while jobs record it as their "+
			"provenance. Those jobs keep running — a definition copies the clone URL into its own "+
			"spec — but none of them can be edited into a new one from this repository",
			"project", p.Name, "definitions", used)
	}
	if err := r.Store.DeleteProject(ctx, p.UID); err != nil {
		r.Logger.Warn("could not delete the repository of a removed custom resource",
			"project", p.Name, "err", err)
	}
}

// mirror writes the ConfigMap copy of the library, best effort.
//
// The same treatment as ui.materialiseProject, including the verb: library.Mirror issues create and
// patch and never update, because the chart grants those two and deliberately not the third — a
// mismatch there is how the cluster's copy of the library described every repository as it was first
// registered, silently, for a month.
func (r *ProjectReconciler) mirror(ctx context.Context, p model.Project) {
	if r.Mirror == nil {
		return
	}
	switch err := r.Mirror.PutProject(ctx, p); {
	case err == nil:
	case errors.Is(err, port.ErrClusterUnavailable):
		r.Logger.Info("repository stored but not mirrored: no cluster", "project", p.Name)
	default:
		r.Logger.Error("mirror a repository to a ConfigMap", "project", p.Name, "err", err)
	}
}

// ProjectStatus is what the reconciler writes back to `.status`.
type ProjectStatus struct {
	Stored             bool
	ProjectID          string
	Message            string
	ObservedGeneration int64
}

func (r *ProjectReconciler) report(ctx context.Context, u *unstructured.Unstructured, st ProjectStatus) error {
	now := r.now()
	obj := u.DeepCopy()
	status := map[string]any{
		"stored":     st.Stored,
		"observedAt": now.Format(time.RFC3339),
	}
	if st.ObservedGeneration != 0 {
		status["observedGeneration"] = st.ObservedGeneration
	}
	for k, v := range map[string]string{"projectID": st.ProjectID, "message": st.Message} {
		if v != "" {
			status[k] = v
		}
	}
	// The snapshot before the apiserver write, and deliberately: a status write that fails is
	// logged and swallowed below, and the screen must still be able to say why the repository is
	// missing. Making the explanation depend on the same call that is already failing is how a
	// cluster problem becomes two.
	r.refused.record(u.GetNamespace(), u.GetName(), st.Message, st.Stored, now)

	if err := unstructured.SetNestedMap(obj.Object, status, "status"); err != nil {
		return fmt.Errorf("build status for %s: %w", u.GetName(), err)
	}

	_, err := r.Client.Resource(ProjectGVR).Namespace(u.GetNamespace()).
		UpdateStatus(ctx, obj, metav1.UpdateOptions{})
	switch {
	case err == nil:
	case apierrors.IsNotFound(err), apierrors.IsConflict(err):
		// Gone, or changed under us. The next event carries the new object.
	default:
		r.Logger.Warn("could not write the status of a Project; the row itself is unaffected",
			"project", u.GetNamespace()+"/"+u.GetName(), "err", err)
	}
	// The reconcile's own outcome is the message, not the status write — returning an error for a
	// validation failure would make the informer log it as a retryable fault every ten minutes when
	// what it needs is a person editing the CR.
	if st.Message != "" && !st.Stored {
		r.Logger.Info("a Project was not stored", "project", u.GetName(), "reason", st.Message)
	}
	return nil
}
