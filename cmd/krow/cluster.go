// Cluster-facing wiring: the applier, the secret writer, the catalogue watch and the
// lookups the emitter needs from the store.

package main

import (
	"context"
	"errors"
	"fmt"
	"krow/internal/archive/sqlitearchive"
	"krow/internal/krow/apply"
	"krow/internal/krow/catalog"
	"krow/internal/krow/demo"
	"krow/internal/krow/emit"
	"krow/internal/krow/fakecluster"
	"krow/internal/krow/library"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
	"krow/internal/krow/repovars"
	"krow/internal/krow/resolve"
	"krow/internal/krow/secretwrite"
	"krow/internal/krow/store"
	"krow/internal/kube"
	"log/slog"
	"os"
	"strings"
	"time"
)

// newApplier returns the cluster write path and the sentence the UI shows about it.
//
// The note is not decoration. Definitions save to SQLite regardless, so without it a
// user would create a scheduled job, see it listed, and reasonably conclude it will
// run tonight. Saying which half worked is the difference between an incomplete
// product and a misleading one.
func newApplier(cfg config, clients *kube.Clients, cat *catalog.Loader,
	inventory func(context.Context, string, string) (model.InventorySpec, error),
	logger *slog.Logger) (port.Applier, string) {
	switch {
	case clients == nil:
		return apply.Unavailable{Reason: "no Kubernetes client"},
			"No Kubernetes client: templates are stored but not installed."
	case fakecluster.IsFake(clients):
		// The real applier, against the fake cluster. The note is the whole difference
		// between a demo and a lie: the objects really are applied and really can be
		// inspected, and nothing will ever run them.
		resolver := resolve.New(cat.Get)
		builder := emit.New(cfg.gitImage)
		builder.RegistryMirror = cfg.registryMirror
		builder.ImagePullSecrets = splitCommaList(cfg.imagePullSecrets)
		builder.NetworkPolicies = cfg.jobNetworkPolicies
		c := apply.New(clients.Typed, resolver, builder, cat.Get, logger)
		c.Inventory = inventory
		// The fake metadata client, which holds the demo's cache claims: seedDemoCacheClaims writes
		// them there, labelled for the organisation that owns the demo's templates.
		c.Metadata = clients.Metadata
		return c,
			"Demo mode: everything here is real except the cluster. Templates are stored, " +
				"manifests are compiled and applied to an in-process fake Kubernetes you can " +
				"inspect — but nothing schedules and nothing runs. Every run in the history was " +
				"generated, including the ones you launch yourself."
	default:
		// The real path: resolve images from the catalog, compile the definition into
		// manifests, server-side apply them. No note — this one works.
		resolver := resolve.New(cat.Get)
		builder := emit.New(cfg.gitImage)
		builder.RegistryMirror = cfg.registryMirror
		builder.ImagePullSecrets = splitCommaList(cfg.imagePullSecrets)
		builder.NetworkPolicies = cfg.jobNetworkPolicies
		c := apply.New(clients.Typed, resolver, builder, cat.Get, logger)
		c.Inventory = inventory
		// Metadata only: the cache-claim check (SEC-43) needs a PVC's labels, and the Role grants `get`
		// on persistentvolumeclaims for exactly that.
		c.Metadata = clients.Metadata
		return c, ""
	}
}

// inventoryLookup is the applier's library lookup: which fleet does this definition run against.
//
// A closure over the store for the same reason forcedNetworkPolicy is one — internal/krow/apply
// knows nothing about SQLite and needs one answer by (namespace, name).
//
// Read with model.AllOrganisations, and the reasoning is worth stating precisely rather than waving
// at, because two of the three callers have no session to scope by.
//
//   - From a save, the scope check has already happened: ui.checkInventory resolves the reference
//     within the caller's own scope and refuses one they cannot see, so by the time apply runs the
//     decision is made. Scoping again here would be re-asking a question already answered.
//   - From the CR reconciler and from the re-apply at startup there is no caller at all. Scoping
//     would mean inventing an identity for them, and the honest reading is that a `Definition` CR
//     may name any registered inventory.
//
// What that last case does *not* leak is worth being exact about, since it is the one that looks
// like a hole. Writing a CR needs write access to the jobs namespace, and anybody with that can
// already read every inventory ConfigMap in it directly — an inventory is a host list and a set of
// public host keys, with nothing in it a Secret would be protecting. So this widens no disclosure.
// It does mean a CR-declared job can target another organisation's fleet, which is the documented
// model rather than an exception: `model.LabelOrganisation` is attribution and not isolation, and
// every job krow emits lands in one shared namespace. Per-organisation namespaces are the change
// that would make this a boundary, and they are not built.
//
// A repository-sourced inventory is filled from its repository's sync ConfigMap (repovars.Resolve):
// the file the job mounts is the one the last sync read. apply refuses it until a sync has.
func inventoryLookup(defs *store.Store, vars repovars.Reader) func(context.Context, string, string) (model.InventorySpec, error) {
	return func(ctx context.Context, namespace, name string) (model.InventorySpec, error) {
		inv, err := defs.GetInventoryByName(ctx, namespace, name, model.AllOrganisations())
		if err != nil {
			return model.InventorySpec{}, err
		}
		if inv.Spec.Source == nil {
			return inv.Spec, nil
		}
		st, err := vars.Read(ctx, namespace, inv.Spec.Source.Project)
		if err != nil {
			return model.InventorySpec{}, err
		}
		return repovars.Resolve(inv.Spec, st), nil
	}
}

// newSecretAndMirror builds the two cluster-facing library paths.
//
// The secret writer is the narrowest thing in the product and the log line below is
// deliberate: an operator turning option B on should be able to see, in the startup
// log, that they did. A capability that weakens a stated guarantee should not be
// silent.
func newSecretAndMirror(cfg config, clients *kube.Clients, logger *slog.Logger) (port.SecretWriter, port.Materialiser) {
	if clients == nil {
		const reason = "no cluster is attached"
		return secretwrite.Disabled{Reason: reason}, library.Unavailable{Reason: reason}
	}
	mirror := library.New(clients.Typed, cfg.jobsNamespace)
	if fakecluster.IsFake(clients) {
		// Enabled in demo mode without the flag. The values reach an in-process fake
		// apiserver and leave the process by no route at all, so the sentence the flag
		// exists to protect — "krow never stores or reads the value of a secret; at your
		// explicit request it forwards one, once" — is not weakened by a forward that
		// terminates in memory.
		logger.Info("demo mode: the credential form can write Secrets. " +
			"They go to the in-process fake apiserver and no further.")
		return secretwrite.New(clients.Typed, true), mirror
	}
	if !cfg.allowSecretCreation {
		return secretwrite.Disabled{
			Reason: "krow was started without --allow-secret-creation",
		}, mirror
	}
	// Deliberately does not claim RBAC prevents reading the value back, because it does not.
	// The role grants list on secrets — which the library needs to show credentials — and a
	// Kubernetes list returns whole objects, data included. Withholding get buys nothing next
	// to that, and RBAC has no verb for "metadata only".
	//
	// What actually holds is in the code: every Secret read goes through the metadata-only
	// client, whose PartialObjectMetadata type has no Data field, and a test fails the build if
	// typed Secret handling appears outside internal/krow/secretwrite. That is a real
	// guarantee, and it is a different one — worth stating accurately to whoever turned this
	// flag on and is deciding what it costs them.
	logger.Warn("secret creation is ENABLED: the UI can write a Secret from values typed into a form. "+
		"No code path reads a value back — Secrets are reached through the metadata-only client, "+
		"enforced by test. Note this is a property of the code, not of RBAC: the list verb the "+
		"library needs would return values to a client that asked for them. "+
		"See docs/step0/README.md gray area 1.",
		"namespace", cfg.jobsNamespace)
	return secretwrite.New(clients.Typed, true), mirror
}

// seedDemoCacheClaims provisions, in the fake cluster, every cache claim a seeded template names,
// labelled for organisation. On every start, like the re-apply it precedes: the fake lives and dies with
// the process.
func seedDemoCacheClaims(ctx context.Context, clients *kube.Clients, namespace, organisation string) error {
	for _, claim := range demo.CacheClaims() {
		if err := fakecluster.AddClaim(ctx, clients, namespace, claim,
			map[string]string{model.LabelOrganisation: organisation}); err != nil {
			return err
		}
	}
	return nil
}

// seedDemo populates an empty archive. It refuses a non-empty one, so pointing
// --demo at a real data directory is a no-op rather than a disaster.
// organisation is where the seeded definitions and library land: the default one, so the demo shows
// the state a real install has rather than the unowned rows an early version of the seeder produced.
func seedDemo(ctx context.Context, defs *store.Store, arc *sqlitearchive.Store, cfg config,
	organisation string, logger *slog.Logger) error {
	err := demo.Seed(ctx, defs, arc, cfg.demoDays, organisation)
	switch {
	case errors.Is(err, demo.ErrNotEmpty):
		logger.Info("demo mode: archive already populated, leaving it alone")
		return nil
	case err != nil:
		return fmt.Errorf("seed demo data: %w", err)
	}
	logger.Warn("demo mode: the archive, the definitions and the library all hold generated data. "+
		"Nothing in the history happened.",
		"days", cfg.demoDays)
	return nil
}

// crdOwner resolves --crd-organisation to the organisation id CR-declared library rows are stamped with.
//
// A name in, an id out, because the two audiences differ: an operator writes a name into a values file
// and the column holds an id. The default name resolves to the row the caller already ensured, so the
// flag left alone costs no query and cannot fail.
//
// Anything else must already exist, and a name that does not fails the start. That is the deliberate
// half: the alternative is creating an organisation from a flag — which would turn a typo into a second
// team nobody is a member of, quietly owning every repository arriving from git — or carrying on with
// no owner at all, which is the defect this whole change is about. An operator who wants a new
// organisation makes one on the Organisations screen, where memberships are set in the same visit.
func crdOwner(ctx context.Context, cfg config, defs *store.Store, fallback model.Organisation) (string, error) {
	name := strings.TrimSpace(cfg.crdOrganisation)
	if name == "" || name == fallback.Name {
		return fallback.UID, nil
	}
	org, err := defs.OrganisationByName(ctx, name)
	if err != nil {
		return "", fmt.Errorf("--crd-organisation names %q and no such organisation exists. Create it "+
			"on the Organisations screen (and add the accounts that should see those jobs), or leave "+
			"the flag unset to use %q: %w", name, model.DefaultOrganisation, err)
	}
	return org.UID, nil
}

// crdWatchNamespace decides where Project and Inventory CRs are read from.
//
// The empty string is not a usable default here, and that is the whole reason this function exists:
// the dynamic informer reads "" as *every namespace*, so a flag left unset would silently widen a
// namespaced watch into a cluster-wide one — and the RBAC the chart installs is a Role, so the watch
// would then fail with a forbidden that names nothing useful.
//
// The service account's own namespace is the right default and is readable from the projected token
// directory. Outside a cluster there is no such file, and the jobs namespace is the honest fallback:
// it is the one namespace the operator definitely chose.
func crdWatchNamespace(cfg config, logger *slog.Logger) string {
	if cfg.crdNamespace != "" {
		return cfg.crdNamespace
	}
	const projected = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
	if body, err := os.ReadFile(projected); err == nil {
		if ns := strings.TrimSpace(string(body)); ns != "" {
			return ns
		}
	}
	logger.Info("no --crd-namespace and no projected service-account namespace; "+
		"reading Project and Inventory resources from the jobs namespace",
		"namespace", cfg.jobsNamespace)
	return cfg.jobsNamespace
}

func watchCatalog(ctx context.Context, cat *catalog.Loader, logger *slog.Logger) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			changed, err := cat.Reload()
			if err != nil {
				// A bad edit to one runtime file must not take out the runtimes that
				// were fine, so the previous catalog stays in place and we say why.
				logger.Error("catalog reload failed, keeping previous catalog", "err", err)
				continue
			}
			if changed {
				logger.Info("catalog reloaded", "runtimes", len(cat.List()))
			}
		}
	}
}

// newRepoSyncer is the repository sync trigger: it creates the sync Job and reads its Jobs back. Nil
// without a cluster; with one and no --repo-sync-image, Sync answers apply.ErrRepoSyncOff and the
// screens show every repository as not synced.
func newRepoSyncer(cfg config, clients *kube.Clients, creds apply.CredentialLookup, inventories apply.InventoryPaths) *apply.RepoSyncer {
	if clients == nil {
		return nil
	}
	builder := emit.New(cfg.gitImage)
	builder.RegistryMirror = cfg.registryMirror
	builder.ImagePullSecrets = splitCommaList(cfg.imagePullSecrets)
	return &apply.RepoSyncer{
		Client: clients.Typed, Builder: builder, Credentials: creds,
		Image: cfg.repoSyncImage, ServiceAccount: cfg.repoSyncServiceAccount, Inventories: inventories,
	}
}

// repoVarsReader reads the sync Jobs' ConfigMaps; with no cluster it reads nothing, and every
// repository then shows as never synced.
func repoVarsReader(clients *kube.Clients, namespace string) repovars.Reader {
	if clients == nil {
		return repovars.Reader{Namespace: namespace}
	}
	return repovars.Reader{Client: clients.Typed, Namespace: namespace}
}

// sourceSyncer starts the sync of a repository an inventory reads its hosts from, when one is due:
// the inventory reconciler's crd.InventorySourceSyncer.
type sourceSyncer struct {
	defs   *store.Store
	sync   *apply.RepoSyncer
	logger *slog.Logger
}

func (s sourceSyncer) SyncSource(ctx context.Context, namespace, project string) {
	p, err := s.defs.GetProjectByName(ctx, namespace, project, model.AllOrganisations())
	if err != nil {
		s.logger.Warn("inventory source: read the repository", "project", project, "err", err)
		return
	}
	started, err := s.sync.Sync(ctx, p, false)
	switch {
	case err != nil:
		s.logger.Warn("inventory source: start a repository sync", "project", project, "err", err)
	case started:
		s.logger.Info("started a repository sync for an inventory", "project", project)
	}
}
