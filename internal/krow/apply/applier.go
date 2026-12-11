package apply

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"

	"krow/internal/krow/emit"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
	"krow/internal/ulid"
)

func now() time.Time { return time.Now().UTC() }

// Cluster is the real apply path: resolve images, build manifests, send them.
//
// The order below is a correctness property rather than a style: prerequisites first,
// workload last. A partial apply then leaves ConfigMaps without a workload — harmless
// and re-appliable — rather than a workload referencing objects that do not exist,
// which the kubelet reports as a pod stuck in ContainerCreating with a message nobody
// connects back to this action.
//
// Nothing here waits for a workload to run. Blocking until a Job finishes would put a
// product goroutine on the critical path of an execution, which is the tripwire the
// whole design is built around. The archive learns what happened from the watcher,
// independently.
type Cluster struct {
	Client   kubernetes.Interface
	Resolver port.ImageResolver
	Builder  port.ManifestBuilder
	// Capture archives a running job's pods, with their output, just before Cancel deletes them.
	//
	// Nil is supported: the delete still happens and port.Cancelled reports that nothing was
	// captured. See CaptureFunc for why this is a value rather than an interface.
	Capture CaptureFunc
	Catalog func(name string) (model.RuntimeDescriptor, bool)
	// FieldManager is the server-side-apply owner name. It appears in managedFields,
	// which is how drift detection later identifies a competing controller.
	FieldManager string
	// LookupAddrs resolves an inventory hostname to addresses. Nil means the process resolver;
	// injectable so tests need no DNS.
	LookupAddrs func(ctx context.Context, host string) ([]string, error)
	// Inventory resolves the library inventory a definition names into its host list and host keys.
	//
	// A closure over the store rather than the store itself: this package must go on knowing nothing
	// about SQLite, screens or organisations — it needs one lookup by (namespace, name).
	//
	// Nil is not "no inventory". A definition that names one and cannot have it resolved fails the
	// apply, loudly: the alternative is a CronJob emitted with no host list, which does not fail —
	// ansible-playbook runs against an implicit localhost and reports success having touched
	// nothing, and that is the single worst outcome this product can produce.
	Inventory func(ctx context.Context, namespace, name string) (model.InventorySpec, error)
	// Metadata is the metadata-only client CheckCacheClaim reads a PVC's labels through. Nil refuses
	// any definition that names a cache claim, rather than mounting one nobody could vouch for.
	Metadata metadata.Interface

	Logger *slog.Logger
}

var _ port.Applier = (*Cluster)(nil)

// FieldManagerName is the identity krow claims in managedFields. Named, because
// failure mode 7 reads it back to tell a GitOps controller's writes from ours.
const FieldManagerName = "krow"

// New returns a Cluster applier.
func New(client kubernetes.Interface, resolver port.ImageResolver, builder port.ManifestBuilder,
	catalog func(string) (model.RuntimeDescriptor, bool), logger *slog.Logger) *Cluster {
	return &Cluster{
		Client: client, Resolver: resolver, Builder: builder, Catalog: catalog,
		FieldManager: FieldManagerName, Logger: logger,
	}
}

// Render is what Apply would send for this definition, as YAML, and nothing is sent.
//
// The same input Apply builds — the frozen options, the resolved images, the inventory's addresses — so
// the job page's Manifest tab shows the objects an apply produces rather than an approximation of them.
// A definition with no schedule renders the Job a launch with the declared defaults would create, under
// a placeholder run id, "launch": there is no workload to show until somebody launches it, and the launch screen
// may change the values.
func (c *Cluster) Render(ctx context.Context, d model.Definition) ([]byte, error) {
	in, err := c.buildInput(ctx, d, frozenParameters(d), nil)
	if err != nil {
		return nil, err
	}
	var m port.Manifests
	if d.Spec.Schedule == nil {
		in.RunID = "launch"
		m, err = c.Builder.BuildOnDemand(ctx, in)
	} else {
		m, err = c.Builder.BuildScheduled(ctx, in)
	}
	if err != nil {
		return nil, err
	}
	return m.YAML, nil
}

// Apply installs the definition's CronJob and prerequisites.
//
// Called once per save. For a definition with no schedule there is no workload to
// install — nothing is scheduled until someone launches it — so this applies the
// prerequisites and reports an empty CronJobName rather than inventing one.
func (c *Cluster) Apply(ctx context.Context, d model.Definition) (port.Applied, error) {
	// First, before anything is written: a refused claim leaves whatever is already in the cluster
	// exactly as it was, CronJob included. Here and not only in the save handler, because a follow
	// re-applies without a form.
	if err := c.CheckCacheClaim(ctx, d); err != nil {
		return port.Applied{}, fmt.Errorf("apply %s/%s: %w", d.Namespace, d.Name, err)
	}
	// No launch overrides: an occurrence of a CronJob has nobody to prompt, so the definition's
	// frozen options are the options, full stop.
	in, err := c.buildInput(ctx, d, frozenParameters(d), nil)
	if err != nil {
		return port.Applied{}, err
	}

	if d.Spec.Schedule == nil {
		// On-demand only. Emit the on-demand shape purely to obtain the prerequisites,
		// then apply those and stop: the Job itself is created by Launch, with the
		// values the user types then.
		in.RunID = "prepare"
		m, err := c.Builder.BuildOnDemand(ctx, in)
		if err != nil {
			return port.Applied{}, err
		}
		names, err := c.applyPrerequisites(ctx, m)
		if err != nil {
			return port.Applied{}, err
		}
		// A job that had a schedule and no longer does: its CronJob would otherwise keep firing,
		// with the page saying "on demand". Removed before the prune, so the prune no longer counts
		// the CronJob's template as a reference — the Jobs it already created still count, and keep
		// their ConfigMaps.
		if err := c.removeCronJob(ctx, d, model.EmittedNamePrefix+d.Name); err != nil {
			return port.Applied{}, err
		}
		c.pruneAfterApply(ctx, d, names)
		return port.Applied{
			Namespace: d.Namespace, ConfigMaps: names, SpecHash: m.SpecHash,
		}, nil
	}

	m, err := c.Builder.BuildScheduled(ctx, in)
	if err != nil {
		return port.Applied{}, err
	}
	names, err := c.applyPrerequisites(ctx, m)
	if err != nil {
		return port.Applied{}, err
	}
	if err := c.applyObject(ctx, cronJobTarget(c.Client, d.Namespace), m.CronJob.Name, m.CronJob); err != nil {
		return port.Applied{}, c.wrap(err, "apply CronJob", m.CronJob.Name, d.Namespace)
	}
	// After the workload, never before: pruning reads the live CronJob to find out what the
	// next occurrence will mount, so running it first would read the previous template and
	// delete what this apply just made reachable.
	c.pruneAfterApply(ctx, d, names)
	return port.Applied{
		Namespace:   d.Namespace,
		CronJobName: m.CronJob.Name,
		ConfigMaps:  names,
		SpecHash:    m.SpecHash,
	}, nil
}

// Launch creates one Job now.
//
// The Job is created rather than applied: a run is a new object every time, and
// server-side apply on a generated name would be a strange way to say "make another
// one". The name carries a ULID so two launches a second apart cannot collide.
// Launch creates one Job now.
//
// runID is normally empty and a fresh one is generated. A caller passes one when the launch has an
// external identity that may arrive twice — a webhook redelivery is the case this exists for. The
// deduplication is then Kubernetes': the Job name embeds the run id, the Job is *created* rather
// than applied, and the second create fails with AlreadyExists. No state is kept here to remember
// what has already run, which is the whole point — a table of seen deliveries would be state on the
// critical path of a launch.
func (c *Cluster) Launch(ctx context.Context, d model.Definition, req port.LaunchRequest) (port.Launched, error) {
	// A launch mounts the claim too, and a definition stored before SEC-43 never went through the save
	// check: refusing here is what covers the launch screen, quick run and a webhook alike.
	if err := c.CheckCacheClaim(ctx, d); err != nil {
		return port.Launched{}, fmt.Errorf("launch %s/%s: %w", d.Namespace, d.Name, err)
	}
	req.Parameters = withoutFixed(d, req.Parameters)
	merged := frozenParameters(d)
	maps.Copy(merged, req.Parameters)

	in, err := c.buildInput(ctx, d, merged, req.Options)
	if err != nil {
		return port.Launched{}, err
	}
	// Here, under every caller (the launch screen, quick run, a webhook), rather than in the form:
	// the form is one way in among several.
	if err := refuseAtLaunch(d, in.Runtime, req.Parameters); err != nil {
		return port.Launched{}, err
	}
	in.RunID = req.RunID
	if in.RunID == "" {
		in.RunID = NewRunID(now())
	}
	// The delivery's commit, when one was supplied and the definition opted into following it. Carried
	// beside the definition all the way to the code delivery rather than written into d.Spec, and that
	// is not tidiness: d.Spec.Code.Git is a *pointer*, so assigning through it would mutate the
	// definition the caller still holds — and the spec hash is taken from the spec, so the run would
	// then stamp a hash that matches no stored definition and read as drift.
	in.Revision = req.Revision
	in.LaunchedBy = req.LaunchedBy

	m, err := c.Builder.BuildOnDemand(ctx, in)
	if err != nil {
		return port.Launched{}, err
	}
	if _, err := c.applyPrerequisites(ctx, m); err != nil {
		return port.Launched{}, err
	}

	created, err := c.Client.BatchV1().Jobs(d.Namespace).Create(ctx, m.Job, metav1.CreateOptions{})
	if err != nil {
		return port.Launched{}, c.wrap(err, "create Job", m.Job.Name, d.Namespace)
	}
	// Logged and returned, then forgotten. krow keeps no handle on it: the archive
	// row appears because the watcher sees the pod terminate, exactly as it would for
	// an occurrence of a CronJob applied months ago.
	return port.Launched{
		Namespace: created.Namespace,
		JobName:   created.Name,
		UID:       string(created.UID),
	}, nil
}

// RunIDLength is how many characters of the ULID end up in an on-demand Job's name.
//
// It is a budget, not a preference. The Job is named "krow-<definition>-<run id>" and
// must fit in 63 characters because the pod's job-name label carries it:
//
//	5 ("krow-") + 47 (model.MaxDefinitionNameLength) + 1 ("-") + 8 = 61
//
// Ten characters were taken before, which overflowed by one for a maximum-length
// definition name and produced a launch that failed on the name rather than on anything
// the user did. Eight is also what the comment on MaxDefinitionNameLength always claimed.
//
// Eight characters of a ULID's random tail is 40 bits: the collision risk between two
// launches of the same definition is negligible, and a collision is a rejected Create
// rather than a wrong run, because the Job is created and not applied.
const RunIDLength = 8

// DeriveRunID returns the run id for a launch that has an external identity.
//
// Same seed, same id, for ever — which is what makes a redelivered webhook collide with the Job it
// already created instead of starting a second one. It is the archive's trick applied to the other
// end of the lifecycle: there the row id is derived from the pod UID so a redelivered watch event
// upserts one row, here the Job name is derived from the delivery id so a redelivered hook creates
// one Job.
//
// The timestamp passed to ulid.Derive is deliberately fixed. Derive puts the time in the leading
// bytes and the seed hash in the trailing ten, and NewRunID takes the *tail* — so the eight
// characters that survive depend on the seed alone. Passing the real time would work identically
// and would invite somebody to conclude the id is time-ordered, which it is not.
//
// Eight characters is 40 bits of sha256(seed). Two different deliveries of the same definition
// colliding is possible in principle — around a 0.005% chance at ten thousand deliveries — and the
// consequence is one skipped run that reports as "already ran". Widening it is not free: the length
// is what keeps a maximum-length definition name inside Kubernetes' 63-character Job budget, which
// TestRunIDFitsTheJobNameBudget asserts.
func DeriveRunID(seed string) string {
	id := strings.ToLower(ulid.Derive(time.UnixMilli(0), seed))
	return id[len(id)-RunIDLength:]
}

// NewRunID returns the suffix that disambiguates one launch from another.
//
// The tail of the ULID rather than its head: the head is the timestamp, so two launches
// in the same millisecond would share it, which is precisely the case the suffix exists
// to separate.
func NewRunID(t time.Time) string {
	id := strings.ToLower(ulid.New(t))
	return id[len(id)-RunIDLength:]
}

// applyPrerequisites sends the ConfigMaps, the ServiceAccount and the NetworkPolicy.
//
// Server-side apply for all three, so re-applying an unchanged definition is a no-op
// and krow's ownership shows up in managedFields — which is what lets drift detection
// name the controller that overwrote us.
func (c *Cluster) applyPrerequisites(ctx context.Context, m port.Manifests) ([]string, error) {
	var names []string
	for _, cm := range m.ConfigMaps {
		obj := emit.ConfigMapFor(cm, m.Namespace)
		if err := c.applyObject(ctx, configMapTarget(c.Client, m.Namespace), cm.Name, obj); err != nil {
			// An immutable ConfigMap that already exists with the same content-addressed
			// name has identical content by construction, so a conflict on one is not a
			// problem to resolve — it is the same object.
			if apierrors.IsConflict(err) || apierrors.IsInvalid(err) {
				if existing, getErr := c.Client.CoreV1().ConfigMaps(m.Namespace).Get(
					ctx, cm.Name, metav1.GetOptions{}); getErr == nil && existing.Immutable != nil {
					names = append(names, cm.Name)
					continue
				}
			}
			return nil, c.wrap(err, "apply ConfigMap", cm.Name, m.Namespace)
		}
		names = append(names, cm.Name)
	}
	if m.ServiceAccount != nil {
		if err := c.ensureServiceAccount(ctx, m.Namespace, m.ServiceAccount); err != nil {
			return nil, err
		}
	}
	if m.NetworkPolicy != nil {
		if err := c.applyObject(ctx, networkPolicyTarget(c.Client, m.Namespace),
			m.NetworkPolicy.Name, m.NetworkPolicy); err != nil {
			return nil, c.wrap(err, "apply NetworkPolicy", m.NetworkPolicy.Name, m.Namespace)
		}
	}
	return names, nil
}

// ensureServiceAccount creates the job's identity if it is not already there, and otherwise
// leaves it completely alone.
//
// Create-if-absent rather than server-side apply, and this is the one prerequisite handled
// differently from the others. Two reasons, and the first is a bug this had in production.
//
// The chart creates the default job ServiceAccount itself. Applying over it meant two field
// managers claiming the same object, so every save and every launch failed with a conflict —
// and correctly so, because krow never force-applies (see failure mode 7). The product was
// fighting its own chart, and the user saw "another controller owns fields on this object"
// for a ServiceAccount they had never touched.
//
// The second reason is that create-if-absent is what the minimal RBAC in deploy/rbac.yaml
// actually grants: `create` on serviceaccounts and nothing else. Server-side apply is a PATCH,
// so the documented permissions could never have supported it — the chart had quietly added
// `patch` to make it work, widening what a compromised krow could do to an identity it did not
// create. Removing that is a smaller blast radius, not a bigger one.
//
// The semantics this leaves are the honest ones: krow makes sure the identity exists, and has no
// opinion about it beyond that. A platform team that manages the account keeps ownership of it.
func (c *Cluster) ensureServiceAccount(ctx context.Context, namespace string, sa *corev1.ServiceAccount) error {
	_, err := c.Client.CoreV1().ServiceAccounts(namespace).Get(ctx, sa.Name, metav1.GetOptions{})
	switch {
	case err == nil:
		// Already there — someone else's, or ours from a previous apply. Either way there is
		// nothing to reconcile: the account carries no configuration krow depends on.
		return nil
	case !apierrors.IsNotFound(err):
		return c.wrap(err, "look for ServiceAccount", sa.Name, namespace)
	}

	_, err = c.Client.CoreV1().ServiceAccounts(namespace).Create(ctx, sa, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		// Created between the Get and the Create. The outcome we wanted either way.
		return nil
	}
	if err != nil {
		return c.wrap(err, "create ServiceAccount", sa.Name, namespace)
	}
	return nil
}

// patcher is the one method the apply path needs from every typed client. Declaring it
// here rather than importing four apply-configuration packages keeps this file about
// the flow, and keeps the objects being sent identical to the ones the golden tests
// compare — no second representation to drift.
type patcher func(ctx context.Context, name string, data []byte, opts metav1.PatchOptions) error

func configMapTarget(c kubernetes.Interface, ns string) patcher {
	return func(ctx context.Context, name string, data []byte, opts metav1.PatchOptions) error {
		_, err := c.CoreV1().ConfigMaps(ns).Patch(ctx, name, types.ApplyPatchType, data, opts)
		return err
	}
}

func networkPolicyTarget(c kubernetes.Interface, ns string) patcher {
	return func(ctx context.Context, name string, data []byte, opts metav1.PatchOptions) error {
		_, err := c.NetworkingV1().NetworkPolicies(ns).Patch(ctx, name, types.ApplyPatchType, data, opts)
		return err
	}
}

func cronJobTarget(c kubernetes.Interface, ns string) patcher {
	return func(ctx context.Context, name string, data []byte, opts metav1.PatchOptions) error {
		_, err := c.BatchV1().CronJobs(ns).Patch(ctx, name, types.ApplyPatchType, data, opts)
		return err
	}
}

// applyObject performs a server-side apply.
//
// Force is false, deliberately. A conflict means another field manager owns fields we
// set, and forcing is how two controllers fight forever — each one looking correct in
// its own logs. krow reports the conflict and stops; see failure mode 7.
func (c *Cluster) applyObject(ctx context.Context, send patcher, name string, obj any) error {
	data, err := json.Marshal(obj)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", name, err)
	}
	return send(ctx, name, data, metav1.PatchOptions{
		FieldManager: c.FieldManager,
		Force:        new(false),
	})
}

// buildInput resolves the images and the catalog entry. All of the I/O the emitter is
// not allowed to do happens here, before it runs.
func (c *Cluster) buildInput(ctx context.Context, d model.Definition, params, launchOptions map[string]string) (port.BuildInput, error) {
	in := port.BuildInput{Definition: d, Parameters: params}

	if d.Spec.Runtime.Kind == model.RuntimeCatalog {
		rt, ok := c.Catalog(d.Spec.Runtime.Ref)
		if !ok {
			return port.BuildInput{}, fmt.Errorf(
				"prepare %s/%s: runtime %q is not in the catalog: %w",
				d.Namespace, d.Name, d.Spec.Runtime.Ref, port.ErrRuntimeUnknown)
		}
		in.Runtime = rt
	}
	// The frozen options, with launch overrides applied where the descriptor allows them. Computed
	// here rather than in the emitter because it needs both halves and the emitter takes one input:
	// this is the same reason the images and the inventory addresses are resolved here.
	in.Options = model.EffectiveOptions(d.Spec, in.Runtime.Spec, launchOptions)

	main, err := c.Resolver.Resolve(ctx, port.ImageRequest{
		Runtime: d.Spec.Runtime, Code: d.Spec.Code,
		Dependencies: d.Spec.Dependencies, Purpose: port.ImagePurposeMain,
	})
	if err != nil {
		return port.BuildInput{}, fmt.Errorf("prepare %s/%s: %w", d.Namespace, d.Name, err)
	}
	in.MainImage = main

	if d.Spec.Dependencies.Manager != model.DependencyManagerNone {
		deps, err := c.Resolver.Resolve(ctx, port.ImageRequest{
			Runtime: d.Spec.Runtime, Code: d.Spec.Code,
			Dependencies: d.Spec.Dependencies, Purpose: port.ImagePurposeDeps,
		})
		if err != nil {
			return port.BuildInput{}, fmt.Errorf("prepare %s/%s: %w", d.Namespace, d.Name, err)
		}
		in.DepsImage = deps
	}

	// The inventory's addresses, for the NetworkPolicy's SSH rule. Resolved here and at every
	// apply, like the images: the emitter does no I/O, and addresses stored in the spec would go
	// stale with DNS while the spec hash claimed nothing had changed. A host that does not resolve
	// fails the apply by name — the alternative is a policy that silently does not admit it, which
	// presents later as a play timing out against that one host.
	inv, err := c.resolveInventory(ctx, d)
	if err != nil {
		return port.BuildInput{}, fmt.Errorf("prepare %s/%s: %w", d.Namespace, d.Name, err)
	}
	in.Inventory = inv

	addrs, err := c.inventoryAddrs(ctx, inv)
	if err != nil {
		return port.BuildInput{}, fmt.Errorf("prepare %s/%s: %w", d.Namespace, d.Name, err)
	}
	in.InventoryAddrs = addrs

	// Whether this definition's owner requires a NetworkPolicy. Read at every apply, like the images
	// and the inventory addresses, and for the same two reasons: it is I/O the emitter may not do, and
	// a value copied into the spec would be a second answer to the question that goes stale the moment
	// an administrator changes it.
	//
	// It is *read* here and never written, and it is read once per apply — not per occurrence. A
	// CronJob already in the cluster carries the policy it was rendered with until the definition is
	// applied again, which is the same behaviour editing a runtime descriptor has and is what keeps
	// this off the critical path of a running job.
	//
	return in, nil
}

// resolveInventory reads the library inventory the definition names.
//
// Read at every apply and never copied into the definition, which is the trade written out at
// model.DefinitionSpec.InventoryRef: adding a machine to a fleet is one edit, not one save per job
// that runs against it. The cost is this lookup, on a path that already reads the catalog and the
// organisation.
func (c *Cluster) resolveInventory(ctx context.Context, d model.Definition) (*model.InventorySpec, error) {
	if d.Spec.InventoryRef == "" {
		return nil, nil
	}
	if c.Inventory == nil {
		return nil, fmt.Errorf("inventory %q: this instance cannot resolve inventories, so the job "+
			"would run against no hosts at all — which ansible reports as a success having touched "+
			"nothing", d.Spec.InventoryRef)
	}
	inv, err := c.Inventory(ctx, d.Namespace, d.Spec.InventoryRef)
	if err != nil {
		return nil, fmt.Errorf("inventory %q: %w", d.Spec.InventoryRef, err)
	}
	// A repository-sourced inventory nobody has synced, or whose file the sync could not use, is
	// refused here rather than emitted empty: an empty host list is a green run that touched nothing.
	if src := inv.Source; src != nil {
		switch {
		case inv.Synced == nil:
			return nil, fmt.Errorf("inventory %q takes its hosts from %s in repository %s, which has not "+
				"been synced since: open the repository and press Sync", d.Spec.InventoryRef, src.Path, src.Project)
		case inv.Synced.Error != "":
			return nil, fmt.Errorf("inventory %q: the last sync of repository %s could not use %s: %s",
				d.Spec.InventoryRef, src.Project, src.Path, inv.Synced.Error)
		}
	}
	return &inv, nil
}

// inventoryAddrs turns the resolved inventory into CIDR blocks: literal IPs directly, names through
// DNS. LookupAddrs is injectable for tests and defaults to the process resolver.
func (c *Cluster) inventoryAddrs(ctx context.Context, inv *model.InventorySpec) ([]string, error) {
	if inv == nil {
		return nil, nil
	}
	hosts, err := model.InventoryHosts(inv.Content)
	if err != nil {
		// Validate refuses this at authoring; reaching it here means the row predates the rule or
		// bypassed the form, and the apply is where it stops.
		return nil, fmt.Errorf("inventory: %w", err)
	}
	cidrs, names := model.InventoryConnectAddrs(hosts)
	lookup := c.LookupAddrs
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]string, error) {
			return net.DefaultResolver.LookupHost(ctx, host)
		}
	}
	for _, name := range names {
		found, err := lookup(ctx, name)
		if err != nil || len(found) == 0 {
			return nil, fmt.Errorf("inventory host %q did not resolve, so the NetworkPolicy cannot "+
				"admit it and the play would time out against it. Fix the name, or use its address: %w",
				name, err)
		}
		for _, a := range found {
			ip, perr := netip.ParseAddr(a)
			if perr != nil {
				continue
			}
			bits := 32
			if ip.Is6() {
				bits = 128
			}
			cidrs = append(cidrs, netip.PrefixFrom(ip, bits).String())
		}
	}
	return cidrs, nil
}

// frozenParameters is the declared defaults.
//
// For a scheduled definition these are the values, full stop: a CronJob occurrence has
// nobody to prompt, so whatever is frozen into it at save time is what runs. That is
// worth stating because it is the one place where a "required" parameter with no
// default is a definition that can be saved and cannot usefully be scheduled — which
// Validate allows on purpose, since such a definition is fine to launch by hand.
// refuseAtLaunch refuses a value typed at launch that the runtime would evaluate: see
// model.ParameterMapping.RefuseAtLaunch. A value equal to the template's own default is the author's,
// sent back unchanged by the launch form, and passes.
func refuseAtLaunch(d model.Definition, rt model.RuntimeDescriptor, values port.ParameterValues) error {
	refused := rt.Spec.Parameters.RefuseAtLaunch
	if len(refused) == 0 {
		return nil
	}
	frozen := frozenParameters(d)
	for _, name := range slices.Sorted(maps.Keys(values)) {
		v := values[name]
		if def, ok := frozen[name]; ok && v == def {
			continue
		}
		for _, s := range refused {
			if s != "" && strings.Contains(v, s) {
				return fmt.Errorf("parameter %q: a value typed at launch cannot contain %q, which %s would evaluate. "+
					"Put the expression in the playbook, or in the template's default: %w",
					name, s, rt.Metadata.Name, port.ErrLaunchValueRefused)
			}
		}
	}
	return nil
}

// withoutFixed drops the launch values of hidden parameters. A hidden parameter is the author's fixed
// value (an Ansible variable on the form): the launch screen never asks for it, and a launch that
// names it anyway — a crafted POST, a webhook — must not replace what the template says.
func withoutFixed(d model.Definition, values port.ParameterValues) port.ParameterValues {
	out := maps.Clone(values)
	for _, p := range d.Spec.Parameters {
		if p.Hidden {
			delete(out, p.Name)
		}
	}
	return out
}

func frozenParameters(d model.Definition) map[string]string {
	out := make(map[string]string, len(d.Spec.Parameters))
	for _, p := range d.Spec.Parameters {
		if p.Default != "" {
			out[p.Name] = p.Default
		}
	}
	return out
}

// wrap turns an apiserver error into one an operator can act on. An RBAC denial in
// particular has to name the verb and the resource: "permission denied" sends someone
// reading logs instead of editing a Role.
func (c *Cluster) wrap(err error, action, name, namespace string) error {
	switch {
	case apierrors.IsForbidden(err):
		return fmt.Errorf("%s %s in %s: krow's ServiceAccount is missing the permission "+
			"(check deploy/helm/krow/templates/rbac.yaml): %w", action, name, namespace, err)
	case apierrors.IsConflict(err):
		// Another field manager owns fields we set. Reported, never forced: forcing is
		// how two controllers fight forever, each looking correct in its own logs.
		return fmt.Errorf("%s %s in %s: another controller owns fields on this object; "+
			"krow does not force-apply over it: %w", action, name, namespace, err)
	case apierrors.IsAlreadyExists(err):
		return fmt.Errorf("%s %s in %s: %w", action, name, namespace, alreadyExists{err})
	default:
		return fmt.Errorf("%s %s in %s: %w", action, name, namespace, err)
	}
}

// removeCronJob deletes the CronJob krow emitted for a definition that is now on-demand only.
//
// Stopping scheduled work is an explicit act in this product, and "make it on-demand only" is exactly
// that act: the user asked for no schedule, so the object that is the schedule goes. Before this, the
// save only re-applied the prerequisites, and the CronJob kept firing under a page that said it would
// not.
//
// Only krow's own object for *this* definition: one carrying another definition's id, or none, was not
// emitted for it and is left alone. Deleted with orphan propagation, so a run already in progress
// keeps going and is archived as usual — removing a schedule must not kill the occurrence that is
// running. Absent is the ordinary case (a job that never had a schedule) and is not an error.
func (c *Cluster) removeCronJob(ctx context.Context, d model.Definition, name string) error {
	cj, err := c.Client.BatchV1().CronJobs(d.Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return c.wrap(err, "read CronJob", name, d.Namespace)
	}
	if cj.Labels[emit.LabelDefinitionID] != d.UID {
		if c.Logger != nil {
			c.Logger.Warn("a CronJob has this job's name but was not emitted for it, so it was left in place",
				"cronjob", name, "definition", d.UID)
		}
		return nil
	}
	orphan := metav1.DeletePropagationOrphan
	if err := c.Client.BatchV1().CronJobs(d.Namespace).Delete(ctx, name,
		metav1.DeleteOptions{PropagationPolicy: &orphan}); err != nil && !apierrors.IsNotFound(err) {
		return c.wrap(err, "delete CronJob", name, d.Namespace)
	}
	if c.Logger != nil {
		c.Logger.Info("removed the CronJob of a job that is now on demand only; runs already started continue",
			"cronjob", name, "definition", d.UID)
	}
	return nil
}

// Remove is what deleting a definition does to the cluster: its CronJob goes, the way removing its
// schedule makes it go, and the ConfigMaps no live Job still mounts are pruned. A run in progress
// finishes; its record and logs are in the archive, which a delete never rewrites.
func (c *Cluster) Remove(ctx context.Context, d model.Definition) error {
	if err := c.removeCronJob(ctx, d, model.EmittedNamePrefix+d.Name); err != nil {
		return err
	}
	c.pruneAfterApply(ctx, d, nil)
	return nil
}

// alreadyExists carries the apiserver's error unchanged — its message, and apierrors.IsAlreadyExists
// still true through it — while also answering errors.Is(err, port.ErrAlreadyExists).
type alreadyExists struct{ error }

func (e alreadyExists) Unwrap() error { return e.error }

func (alreadyExists) Is(target error) bool { return target == port.ErrAlreadyExists }
