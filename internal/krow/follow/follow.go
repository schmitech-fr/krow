// Package follow re-resolves the templates that follow a repository, and re-applies them.
//
// A template authored from a library repository follows it unless it pins its own commit
// (model.GitSource.Pinned): when the repository's revision changes, every following template takes
// the new one and its CronJob is re-emitted. This is AWX's "the template uses the project's revision",
// and v0.3.2's answer to eleven templates pinned at a commit their repository had long moved past.
//
// The URL follows too, since 0.4.2, within two bounds — see Relocate: a repository renamed on its forge
// moves its followers with it, and a repository pointed at another forge, or followed from another
// organisation, does not.
//
// Still a copy, written into each spec by this package, rather than a reference the emitter resolves:
// the emitter stays pure, the spec hash names the revision that runs, and drift detection keeps
// meaning what it says. What moved is who makes the copy — a repository save, a Project CR sync, or
// the start of the process — instead of a person re-saving each template.
//
// It passes the gate. Switched off, krow re-emits nothing, and every CronJob keeps cloning whatever it
// was last emitted with — a branch is still fetched afresh by the clone container on every run. No
// state is kept: the stored spec is the record, and running this twice changes nothing the second
// time.
package follow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// Store is what following needs from the definitions and the library.
type Store interface {
	DefinitionsUsingProject(ctx context.Context, namespace, name string) ([]string, error)
	GetByName(ctx context.Context, namespace, name string, scope model.Scope) (model.Definition, error)
	Update(ctx context.Context, id string, spec model.DefinitionSpec, expectedGeneration int64) (model.Definition, error)
	ListProjects(ctx context.Context, namespace string, scope model.Scope) ([]model.Project, error)
	SpecHashOf(ctx context.Context, id string) (string, error)
}

// ActivityRecorder writes the Activity Stream. A template moved by its repository changed without
// anybody saving it, so the stream is where "why did this change" is answered.
type ActivityRecorder interface {
	RecordActivity(ctx context.Context, a model.Activity) error
}

// Follower updates the templates following one repository.
type Follower struct {
	Store Store
	// Applier re-emits each updated template. Nil, or ErrClusterUnavailable, leaves the template
	// saved and not applied — the state every save is in without a cluster, shown on its page.
	Applier port.Applier
	// Activity, nil-able, records one entry per template moved.
	Activity ActivityRecorder
	Logger   *slog.Logger
}

// Result is what one pass over a repository did.
type Result struct {
	// Updated names the templates whose revision or URL changed, in the order the store listed them.
	Updated []string
}

// Project brings every template following p to p's revision, and re-applies those that changed. A template that cannot follow is skipped with an error naming it; the others still
// move, because one bad template must not hold a repository's every job at an old commit.
//
// Read with no organisation filter: this is the system acting on a repository's behalf, and a
// repository's followers are whoever authored from it, in any organisation that could see it.
func (f Follower) Project(ctx context.Context, p model.Project) (Result, error) {
	var res Result
	names, err := f.Store.DefinitionsUsingProject(ctx, p.Namespace, p.Name)
	if err != nil {
		return res, fmt.Errorf("list the templates following repository %s: %w", p.Name, err)
	}
	var errs []error
	for _, name := range names {
		changed, err := f.one(ctx, p, name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if changed {
			res.Updated = append(res.Updated, name)
		}
	}
	return res, errors.Join(errs...)
}

// All runs Project for every repository in namespace. It is the start-up pass: what migration 0035
// could not do in SQL (move each template to its repository's revision, and its hash with it), and
// whatever changed in a repository while krow was not running to hear of it.
func (f Follower) All(ctx context.Context, namespace string) (Result, error) {
	var res Result
	projects, err := f.Store.ListProjects(ctx, namespace, model.AllOrganisations())
	if err != nil {
		return res, fmt.Errorf("list repositories in %s: %w", namespace, err)
	}
	var errs []error
	for _, p := range projects {
		r, err := f.Project(ctx, p)
		res.Updated = append(res.Updated, r.Updated...)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return res, errors.Join(errs...)
}

// Apply copies the repository's revision into a following g, and reports whether it changed. Shared
// with ui.LibraryResolver, so a template saved on the form and one moved by a repository save hold
// the same revision.
//
// The revision only: the URL and the host key are Relocate's, which bounds them.
func Apply(g *model.GitSource, p model.Project) (bool, error) {
	if g.Pinned {
		return false, nil
	}
	if p.Spec.DefaultRevision == "" {
		return false, fmt.Errorf("repository %s declares no revision to follow: set one on the repository, "+
			"or pin a commit on the template", p.Name)
	}
	kind := p.Spec.DefaultRefKind
	if kind == "" {
		kind = model.GitRefCommit
	}
	before := *g
	g.RefKind, g.Revision = kind, p.Spec.DefaultRevision
	// An empty stored kind means commit (model.GitRefKind), so it is not a change to report.
	if before.RefKind == "" {
		before.RefKind = model.GitRefCommit
	}
	return before.RefKind != g.RefKind || before.Revision != g.Revision, nil
}

// ErrOtherForge is Relocate refusing a repository that now points at another forge than the template.
var ErrOtherForge = errors.New("the repository now points at another forge")

// Relocate copies the repository's URL, and the host key that verifies it, into a following g, and
// reports whether they changed. The case it exists for is a repository renamed on its forge: GitHub
// redirects the old name, so nothing breaks, until somebody creates a repository under the old name.
//
// Bounded to the same forge — scheme, host and port — and ErrOtherForge otherwise. Each template clones
// with its own credential, picked by its author: a repository edit moving the URL to another host would
// hand that credential to a host none of the authors chose, so that move stays a person's save on each
// template. Within one forge the credential goes where it already went. The organisation bound is the
// caller's (Follower.one), because g does not know who owns it.
func Relocate(g *model.GitSource, p model.Project) (bool, error) {
	if g.Pinned || g.URL == p.Spec.URL {
		return false, nil
	}
	if from, to := Forge(g.URL), Forge(p.Spec.URL); from == "" || from != to {
		return false, fmt.Errorf("%w (%s, the template clones from %s): save the template to move it",
			ErrOtherForge, orUnknown(to), orUnknown(from))
	}
	g.URL, g.KnownHosts = p.Spec.URL, p.Spec.KnownHosts
	return true, nil
}

// Forge is the scheme, host and port a clone URL connects to, lower-cased and without the login:
// "https://github.com:443", "ssh://github.com:22". scp-style user@host:path is ssh on port 22. "" for
// a URL CheckCloneURL would refuse, which Relocate treats as no forge at all.
func Forge(raw string) string {
	if model.CheckCloneURL(raw) != "" {
		return ""
	}
	if !strings.HasPrefix(raw, "https://") && !strings.HasPrefix(raw, "ssh://") {
		at := strings.Index(raw, "@")
		colon := strings.Index(raw[at:], ":")
		return "ssh://" + strings.ToLower(raw[at+1:at+colon]) + ":22"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"https": "443", "ssh": "22"}[u.Scheme]
	}
	return u.Scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port
}

func orUnknown(s string) string {
	if s == "" {
		return "an unrecognised URL"
	}
	return s
}

func (f Follower) one(ctx context.Context, p model.Project, name string) (bool, error) {
	d, err := f.Store.GetByName(ctx, p.Namespace, name, model.AllOrganisations())
	if err != nil {
		return false, fmt.Errorf("read template %s following %s: %w", name, p.Name, err)
	}
	g := d.Spec.Code.Git
	if d.Spec.Code.Kind != model.CodeSourceGit || g == nil || g.ProjectRef != p.Name {
		return false, nil
	}
	if g.Pinned {
		return false, f.restamp(ctx, d)
	}
	revised, err := Apply(g, p)
	if err != nil {
		return false, fmt.Errorf("template %s: %w", name, err)
	}
	// The URL moves only for a template of the repository's own organisation: a repository's editors
	// decide what its organisation's templates clone, not another's. Either refusal is logged and the
	// revision still moves; the template keeps cloning what its author last saved.
	relocated := false
	if d.Organisation != p.Organisation {
		if g.URL != p.Spec.URL {
			f.log().Warn("template keeps its URL: it belongs to another organisation than its repository",
				"definition", name, "project", p.Name)
		}
	} else if relocated, err = Relocate(g, p); err != nil {
		f.log().Warn("template keeps its URL", "definition", name, "project", p.Name, "err", err)
	}
	if !revised && !relocated {
		return false, nil
	}
	// The same rules a save on the form passes: a repository's revision or URL that a template cannot
	// run with (a schedule on a revision Validate refuses) is reported, and the template stays as it was.
	if err := d.Spec.Validate(); err != nil {
		return false, fmt.Errorf("template %s cannot take %s's revision %s: %w", name, p.Name, g.Revision, err)
	}
	updated, err := f.Store.Update(ctx, d.UID, d.Spec, d.Generation)
	if err != nil {
		return false, fmt.Errorf("update template %s to %s's revision: %w", name, p.Name, err)
	}
	f.apply(ctx, updated)
	// One entry per thing that moved. The URL entry names no value: the Activity Stream keeps what was
	// done, and the template's page shows where it now clones from.
	if revised {
		f.record(ctx, p, name, "follow "+string(g.RefKind)+" "+g.Revision)
	}
	if relocated {
		f.record(ctx, p, name, "follow url")
	}
	return true, nil
}

func (f Follower) record(ctx context.Context, p model.Project, name, action string) {
	if f.Activity == nil {
		return
	}
	if err := f.Activity.RecordActivity(ctx, model.Activity{
		Actor: "repository " + p.Name, Action: action,
		Kind: "template", Object: name, Path: "/jobs/" + name, Status: 200,
	}); err != nil {
		f.log().Warn("record a template following its repository", "definition", name, "err", err)
	}
}

// restamp stores a pinned template again when its stored hash is not its spec's, and re-applies it.
//
// Migration 0035 is the case: it pinned the templates whose repository declares no revision, Pinned
// is in the spec hash, and SQL cannot recompute one — so each would show as drifted against a CronJob
// that is in fact what it should be. Storing the same spec recomputes the hash; applying stamps it on
// the CronJob. Nothing about what runs changes, and a template already in step is left alone.
func (f Follower) restamp(ctx context.Context, d model.Definition) error {
	stored, err := f.Store.SpecHashOf(ctx, d.UID)
	if err != nil {
		return fmt.Errorf("read the hash of template %s: %w", d.Name, err)
	}
	if want, err := model.SpecHash(d.Spec); err != nil || want == stored {
		return err
	}
	updated, err := f.Store.Update(ctx, d.UID, d.Spec, d.Generation)
	if err != nil {
		return fmt.Errorf("store pinned template %s again: %w", d.Name, err)
	}
	f.apply(ctx, updated)
	return nil
}

func (f Follower) apply(ctx context.Context, d model.Definition) {
	if f.Applier == nil {
		return
	}
	applied, err := f.Applier.Apply(ctx, d)
	switch {
	case err == nil:
		f.log().Info("re-applied a template following its repository",
			"definition", d.Name, "revision", d.Spec.Code.Git.Revision, "specHash", applied.SpecHash)
	case errors.Is(err, port.ErrClusterUnavailable):
		f.log().Info("template follows its repository, saved but not applied", "definition", d.Name)
	default:
		// Logged, not returned: the new revision is saved, and the template's page shows it as not
		// applied — the same treatment as a save on the form.
		f.log().Error("re-apply a template following its repository", "definition", d.Name, "err", err)
	}
}

func (f Follower) log() *slog.Logger {
	if f.Logger == nil {
		return slog.Default()
	}
	return f.Logger
}

// Followers names the templates that follow p and are not pinned: the ones a change to its revision
// moves. A repository edit that would leave them nothing to follow — the revision cleared — is
// refused with this list rather than saved and reported later, one template at a time.
func Followers(ctx context.Context, store Store, p model.Project) ([]string, error) {
	names, err := store.DefinitionsUsingProject(ctx, p.Namespace, p.Name)
	if err != nil {
		return nil, fmt.Errorf("list the templates following repository %s: %w", p.Name, err)
	}
	var out []string
	for _, name := range names {
		d, err := store.GetByName(ctx, p.Namespace, name, model.AllOrganisations())
		if err != nil {
			return nil, fmt.Errorf("read template %s: %w", name, err)
		}
		if g := d.Spec.Code.Git; g != nil && g.ProjectRef == p.Name && !g.Pinned {
			out = append(out, name)
		}
	}
	return out, nil
}

// CheckRevision refuses a repository with no revision while templates follow it.
func CheckRevision(ctx context.Context, store Store, p model.Project) error {
	if p.Spec.DefaultRevision != "" {
		return nil
	}
	names, err := Followers(ctx, store, p)
	if err != nil {
		return err
	}
	if len(names) > 0 {
		return fmt.Errorf("%d template(s) follow this repository (%s): give it a revision, or pin a "+
			"commit on each of them first", len(names), strings.Join(names, ", "))
	}
	return nil
}

// ForReconciler adapts a Follower to crd.ProjectFollowers: the check and the move, the move logging
// what it could not do as the screen's path does.
type ForReconciler struct{ Follower }

func (f ForReconciler) CheckRevision(ctx context.Context, p model.Project) error {
	return CheckRevision(ctx, f.Store, p)
}

func (f ForReconciler) Follow(ctx context.Context, p model.Project) {
	res, err := f.Project(ctx, p)
	if err != nil {
		f.log().Error("templates following a repository", "project", p.Name, "err", err)
	}
	if len(res.Updated) > 0 {
		f.log().Info("templates moved to their repository's revision", "project", p.Name, "templates", res.Updated)
	}
}

// Behind reports whether a template that follows p holds another revision than p's, and why it
// could not take p's: the reason is nil when nothing refuses it (the move has not run yet, or the
// store refused the write). Derived on every read, from the stored spec and the repository, never
// stored: a persisted "behind" flag would be one more state to keep true, and one that outlives the
// fix. A pinned template, or one using another repository, is never behind.
func Behind(spec model.DefinitionSpec, p model.Project) (bool, error) {
	g := spec.Code.Git
	if spec.Code.Kind != model.CodeSourceGit || g == nil || g.ProjectRef != p.Name || g.Pinned {
		return false, nil
	}
	moved := *g
	changed, err := Apply(&moved, p)
	if err != nil {
		return true, err
	}
	if !changed {
		return false, nil
	}
	spec.Code.Git = &moved
	return true, spec.Validate()
}
