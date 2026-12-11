package ui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/follow"
	"krow/internal/krow/model"
	"krow/internal/krow/port"
	"krow/internal/krow/secretwrite"
)

// The two registration screens: **Repositories** and **Credentials**. Register a repository or
// a credential once, then pick it from a list when authoring a job.
//
// This is AWX's Project and Credential, and the reason it exists is the one the user
// gave: a developer should not have to paste a clone URL and remember a Secret name
// every time. It is also where option B lives — the one path in krow that can hold a
// secret value, for exactly as long as one HTTP request.
//
// They were one screen called "Library" until 2026-08-03, and the split is a product decision
// rather than a refactor. "Library" named the implementation's grouping and not anything a user
// was looking for: somebody who wants to add a deploy key looks for the word *credential* in the
// navigation, and a single screen carrying two tables plus two prose sections was long enough
// that the tables — the part people came for — were below the fold. Two nouns in the chrome, two
// URLs, one thing on each.
//
// The handlers, the view struct and this file are still shared, and that is not laziness: the
// credential form's field set and the repository form's credential picker are built from the same
// read, and two views over the same rows would be two places for a picker's options to drift from
// the library it claims to show.

// LibraryView backs both screens.
//
// One struct rather than two, because both are built from the same read — the repository form
// offers a picker over the git credentials, and every screen needs the ownership choices and the
// "krow may not write Secrets" notice. Each screen renders the half it is about.
type LibraryView struct {
	Projects    []ProjectRow
	Credentials []CredentialRow
	// Table is the sort of whichever of the two lists the screen shows.
	Table Table
	// CanCreateSecrets reflects --allow-secret-creation. When false there is no
	// credential form at all: a credential is a Secret krow created, so an instance that
	// cannot write one cannot register one either, and offering a form that could only
	// ever be refused would be worse than saying so.
	CanCreateSecrets bool
	// SecretNotice explains why, when it is false.
	SecretNotice string
	Namespace    string

	// GitCredentials is the subset a repository may point at, for the picker on the
	// project form. A picker rather than a text field because a name typed by hand is a
	// dangling reference the screen can only report after the fact.
	GitCredentials []CredentialOption

	// ProjectFormState is the repository form's state, echoed back on rejection.
	//
	// It exists because the form used to redirect to /library on a validation failure, carrying the
	// message and nothing else. Everything typed was lost, and — this is the part that made it a
	// bug rather than an annoyance — landing on the *list* with an error above it reads as "it was
	// created and then something went wrong". Nothing had been created: validation runs before the
	// insert. Same rule as the job form, which has always come back as 422 with the fields intact.
	ProjectFormState ProjectForm

	// Editing is the credential the edit screen is for, and the zero value on every other screen.
	// It carries the three things that screen shows as facts rather than as inputs — the name, the
	// type and the derived Secret name — so the template never looks one of them up itself.
	Editing CredentialRow

	// EditingProject is the repository the repository edit screen is for, and the zero value
	// everywhere else. Only its ID and Name are read: the id is where the form posts, and the name
	// is shown as a fact because it cannot change — see store.UpdateProject. Everything editable
	// comes from ProjectFormState, so one template can serve both the add and the edit form's
	// fields and there is no second place for a field to be forgotten.
	EditingProject ProjectRow

	// Refused is the Project custom resources krow would not store, in the words it declined them
	// with. Above the table for the reason the Definitions screen puts its own there: a repository
	// that is *missing* is more urgent than the ones that are present, and the usual cause is an
	// order of operations — a credential that is not registered yet.
	Refused []RefusedRow

	// Drift is the library compared against the cluster. See newDrift.
	Drift DriftView

	// Organisations is the ownership picker's options, empty when there is nothing to choose between.
	Organisations []OrganisationChoice
	// UnassignedProjects and UnassignedCredentials count entries owned by nobody, for the warning
	// each list screen carries.
	//
	// Two counts rather than one, because there are now two screens and a warning has to be about
	// what is in front of the reader: a combined figure on the Repositories screen would say "4
	// entries belong to no organisation" over a table of two, which reads as a bug in the count.
	// Counted here rather than inferred in the template, because "how many" is what decides whether
	// the warning appears at all.
	UnassignedProjects    int
	UnassignedCredentials int

	// CredentialTypes is the model's closed set, driving the form's picker.
	//
	// Read from the model rather than written out in the template, so adding a type to the enum
	// cannot leave the form behind — which is exactly what happened to the three hand-written
	// options this replaced.
	CredentialTypes []model.CredentialType
	// FieldsFor is the value inputs for the currently selected type, rendered server-side on first
	// load so the screen works with JavaScript disabled.
	FieldsFor CredentialFieldsView

	Form       CredentialForm
	Notice     string
	NoticeKind string
}

// ProjectRow is one registered repository.
type ProjectRow struct {
	ID, Name, DisplayName, Description string
	URL, Revision, Path, Entrypoint    string
	// FollowsBranch says Revision above is a branch to follow rather than a commit to pin.
	// Displayed and not merely stored: the two look alike in a table and mean opposite things
	// about whether tomorrow's run is the same as today's.
	FollowsBranch bool
	Credential    string
	// CredentialMissing is set when CredentialRef names something not in the library.
	// Reported rather than hidden: a project whose credential vanished still looks
	// fine until the first clone fails.
	CredentialMissing bool
	// Browse is URL as something a person can click, or the reason it is not. See browseLink:
	// two of the three clone-URL forms a repository may carry are not web addresses at all.
	Browse BrowseLink
	// ManagedBy names the Project custom resource that declares this repository, or "" for one
	// registered on the screen. Shown as a badge for the reason the definitions list shows one: a
	// row the list describes as ordinary, whose Edit leads to a form with no Save and no
	// explanation, is the report that badge answers one page earlier.
	ManagedBy string
}

// CredentialRow is one credential. There is no value column, here or anywhere.
type CredentialRow struct {
	ID, Name, DisplayName, Description string
	Type, TypeDescription              string
	SecretName                         string
	Keys                               string
	// Managed is true for everything the product can create. It is displayed only when
	// false — a row from before krow required owning the Secret — because that is a
	// credential over material krow cannot account for.
	Managed bool
	// SecretMissing says the comparison with the cluster ran and did not find this credential's
	// Secret. Set only when Drift.Checked, so "we did not look" can never render as a clean row —
	// which is the whole reason the drift report exists.
	SecretMissing bool

	// UsedBy is the jobs that reference this credential, scoped to what the caller may see.
	//
	// Shown so the consequence of Delete is legible *before* it is pressed. It used to be computed only
	// inside the delete handler, to refuse the delete — so the one place the information existed was
	// the place it was used to say no.
	UsedBy []string
	// UsedByUnknown says the lookup failed, so the empty list above means nothing.
	//
	// Without this, "no job uses this" and "krow could not find out" render identically — and the first
	// reads as a safe delete. That is the failure the overview screen's own rule exists to prevent: a
	// figure that cannot be computed is never rendered as one. The confirmation still stands on the
	// answer computed at delete time, so an unknown here costs nothing but honesty.
	UsedByUnknown bool
}

// Breaks reports whether deleting this credential would leave jobs unable to start.
func (r CredentialRow) Breaks() bool { return len(r.UsedBy) > 0 }

// UsedByList is what the Used by column shows: the jobs, or an honest absence.
//
// Three states and not two, which is the whole reason this is a method rather than a range in the
// template. "Nothing uses it" invites a delete; "krow could not find out" must not look like it.
func (r CredentialRow) UsedByList() string {
	switch {
	case len(r.UsedBy) > 0:
		return strings.Join(r.UsedBy, ", ")
	case r.UsedByUnknown:
		return "could not check"
	default:
		return "—"
	}
}

// CredentialForm is the create form's state, echoed back on rejection.
//
// Note what it does not carry: the values. On a rejected submission the user retypes
// the secret, and that is the correct trade — echoing a secret back into an HTML
// field would put it in the page, in the browser's form cache, and in any proxy log
// that captured the response.
//
// Nor a Secret name. krow names the Secret after the
// credential and creates it itself, so there is no field — on this form or on the wire —
// through which a request could point a credential at a Secret krow did not write. See
// TestTheCredentialFormCannotNameASecret.
// ProjectForm is the repository form's state, echoed back when a submission is refused.
//
// Every field is here, including the ones that were valid: a form that returns only the offending
// field is a form that makes somebody retype the six that were right.
type ProjectForm struct {
	Name        string
	DisplayName string
	Description string
	URL         string
	// FollowsBranch selects the branch radio rather than the commit one. A bool and not the
	// model's own kind, because a form's state is what the browser posted and the zero value has
	// to be the safe one: an unchecked pair of radios means "pin", which is what every repository
	// registered before this field existed does.
	FollowsBranch bool
	Revision      string
	Path          string
	Entrypoint    string
	CredentialRef string
	Organisation  string
	// KnownHosts is the forge's host key, required for a clone over ssh and meaningless for one
	// over https. Filled in by Scan hosts, which derives the target from URL above rather than
	// asking for it — see model.CloneHost.
	KnownHosts string
	// CanScan offers that control. False when no scanner is wired, which is a supported install:
	// the file is then pasted, exactly as it always was.
	CanScan bool
	// ReadOnly hides the Save button, and ReadOnlyReason says where to make the change instead.
	// A form with no Save and no reason is the dead end this pair exists to remove.
	ReadOnly       bool
	ReadOnlyReason string
	Errors         *model.ValidationError
}

// NeedsHostKey reports whether this URL is cloned over ssh, and therefore needs one.
//
// Asked by the form so the field can say *why* it is required, and so an https repository is not
// shown a box it can never need. Derived from the URL and never a checkbox: a second statement of
// which transport this uses is a second thing to get out of step with the first.
func (f ProjectForm) NeedsHostKey() bool { return model.CloneHost(f.URL) != "" }

// HostKeyTarget is the string an entry has to be keyed on, for the hint.
func (f ProjectForm) HostKeyTarget() string { return model.CloneHost(f.URL) }

func (f ProjectForm) Err(field string) string { return f.Errors.For(field) }

// GitCredentialOffered says whether the picker contains a name.
//
// The edit form asks, because a repository may reference a credential that is no longer in the
// library — forgotten, or owned by an organisation this reader cannot see — and a <select> can only
// show what it was given. Without this the picker silently reads "None — public repository" over a
// private repository, and the next save makes that true. Answered from the offered options rather
// than by a second read, so it cannot disagree with the list in front of the reader.
func (v LibraryView) GitCredentialOffered(name string) bool {
	for _, c := range v.GitCredentials {
		if c.Name == name {
			return true
		}
	}
	return false
}

type CredentialForm struct {
	Name        string
	DisplayName string
	Description string
	Type        string
	// Organisation is who owns it. Required by the form whenever organisations exist, and the reason
	// it is stricter here than on a definition is what a credential *is*: forgetting to assign a job
	// description shows somebody a job description, and forgetting to assign a credential shows them
	// the production database password.
	//
	// Still legal as "" in the model, because every row written before organisations existed carries
	// that and refusing to load them would empty the library on upgrade. The library screen says so
	// loudly instead — see DriftView's neighbours in LibraryView.
	Organisation string
	Errors       *model.ValidationError
}

func (f CredentialForm) Err(field string) string { return f.Errors.For(field) }

// repositories and credentials are the two list screens.
//
// Both read the whole library, because each needs the other half: the repository rows name the
// credential they clone with, and a credential cannot be forgotten while a definition uses it. What
// differs is which table is rendered and which unassigned count the warning is driven by.
func (s *Server) repositories(w http.ResponseWriter, r *http.Request) {
	view, err := s.libraryView(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	view.Notice, view.NoticeKind = outcomeNotice(r.URL.Query())
	view.Table = newTable("/repositories", r.URL.Query(), repositoryColumns)
	sortRepositories(view.Projects, view.Table.Sort)
	s.render(w, r, NextRepositoriesPage(s.nav(r, "Repositories", "repositories"), view))
}

func (s *Server) credentials(w http.ResponseWriter, r *http.Request) {
	view, err := s.libraryView(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	view.Notice, view.NoticeKind = outcomeNotice(r.URL.Query())
	view.Table = newTable("/credentials", r.URL.Query(), credentialColumns)
	sortCredentials(view.Credentials, view.Table.Sort)
	s.render(w, r, NextCredentialsPage(s.nav(r, "Credentials", "credentials"), view))
}

// newProject and newCredential serve the two registration forms on their own pages.
//
// Both reuse libraryView rather than a narrower one, and that is deliberate: the credential form's
// field set comes from the same view the list screen builds, and the repository form offers a picker
// over the git credentials. Two views over the same data would be two places for the picker's options
// to drift from the library they claim to show.
//
// GET, because neither creates anything. **The routes did move**, from /library/* to /repositories/*
// and /credentials/*, and the rule this file used to carry — "splitting a screen must not move a
// route" — was overruled for a reason worth recording. That rule protects bookmarks and the
// authorisation table, and both costs are real but bounded: the table is a compile-time-checked list
// (TestEveryRouteHasAnExplicitPolicy fails the build if a renamed route keeps a stale policy), and a
// stale bookmark is one 404 on an unreleased product. Against that, keeping /library as the URL of a
// screen called Credentials would have made the address bar disagree with the navigation for ever —
// and the URL *is* the screen here, so a wrong URL is a wrong screen, not a cosmetic detail. No
// redirect from the old paths: nothing has been released under them.
func (s *Server) newProject(w http.ResponseWriter, r *http.Request) {
	view, err := s.libraryView(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	view.Notice, view.NoticeKind = outcomeNotice(r.URL.Query())
	s.render(w, r, NextNewProjectPage(s.nav(r, "Add a repository", "repositories"), view))
}

func (s *Server) newCredential(w http.ResponseWriter, r *http.Request) {
	view, err := s.libraryView(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	view.Notice, view.NoticeKind = outcomeNotice(r.URL.Query())
	s.render(w, r, NextNewCredentialPage(s.nav(r, "Add a credential", "credentials"), view))
}

func (s *Server) libraryView(r *http.Request) (LibraryView, error) {
	ctx := r.Context()
	ns := s.DefaultNamespace

	creds, err := s.Defs.ListCredentials(ctx, ns, s.scope(r))
	if err != nil {
		return LibraryView{}, err
	}
	known := map[string]bool{}
	view := LibraryView{
		Namespace:        ns,
		CanCreateSecrets: s.AllowSecretCreation,
		SecretNotice:     s.secretNotice(),
		Form:             CredentialForm{Type: string(model.CredentialGitToken)},
		CredentialTypes:  model.CredentialTypes(),
		FieldsFor:        s.fieldsFor(model.CredentialGitToken),
	}
	for _, c := range creds {
		known[c.Name] = true
		if c.Spec.Type.UsableForGit() {
			view.GitCredentials = append(view.GitCredentials, CredentialOption{
				Name:  c.Name,
				Label: firstNonEmpty(c.Spec.DisplayName, c.Name) + " (" + string(c.Spec.Type) + ")",
			})
		}
		// Which jobs reference it, so the row can say what deleting it would break. Best effort — a
		// failure must not take the whole screen down over one column — but *reported* as unknown
		// rather than as none: an empty list invites a delete, and the two must not look alike.
		var unknown bool
		used, err := s.Defs.DefinitionsUsingCredential(ctx, c.Namespace, c.Name)
		if err != nil {
			s.Logger.Warn("could not list the jobs using a credential",
				"credential", c.Name, "err", err)
			unknown = true
		}
		visible, err := s.definitionsInScope(r, c.Namespace, used)
		if err != nil {
			s.Logger.Warn("could not scope the jobs using a credential",
				"credential", c.Name, "err", err)
			visible, unknown = nil, true
		}
		view.Credentials = append(view.Credentials, CredentialRow{
			ID: c.UID, Name: c.Name,
			DisplayName:     firstNonEmpty(c.Spec.DisplayName, c.Name),
			Description:     c.Spec.Description,
			Type:            string(c.Spec.Type),
			TypeDescription: c.Spec.Type.Describe(),
			SecretName:      c.Spec.SecretName,
			Keys:            strings.Join(c.Spec.Keys, ", "),
			Managed:         c.Spec.Managed,
			UsedBy:          visible,
			UsedByUnknown:   unknown,
		})
	}

	projects, err := s.Defs.ListProjects(ctx, ns, s.scope(r))
	if err != nil {
		return LibraryView{}, err
	}
	for _, p := range projects {
		view.Projects = append(view.Projects, ProjectRow{
			ID: p.UID, Name: p.Name,
			DisplayName:       firstNonEmpty(p.Spec.DisplayName, p.Name),
			Description:       p.Spec.Description,
			URL:               p.Spec.URL,
			Revision:          p.Spec.DefaultRevision,
			Path:              p.Spec.DefaultPath,
			Entrypoint:        p.Spec.DefaultEntrypoint,
			Credential:        p.Spec.CredentialRef,
			CredentialMissing: p.Spec.CredentialRef != "" && !known[p.Spec.CredentialRef],
			Browse:            browseLink(p.Spec.URL),
			ManagedBy:         p.ManagedBy,
		})
	}
	// The library compared against the cluster. Best-effort by construction: a failure becomes a
	// DriftView that says it could not check, never an error that takes the screen down — the lists
	// above are served from SQLite and are useful whether or not a cluster is reachable.
	present, ierr := s.secretPresence(ctx, ns)
	view.Drift = newDrift(creds, present, ierr, s.Now())
	applyDriftToRows(&view)

	view.Refused = s.refusedRows(s.ProjectRefusals)
	view.Organisations = s.organisationChoices(r)
	// Counted per kind, because each screen warns about its own table. Only worth showing when there
	// is somewhere to assign them to: on an install with no organisations, "unassigned" is not a gap,
	// it is the only possible state.
	if len(view.Organisations) > 0 {
		for _, c := range creds {
			if c.Organisation == "" {
				view.UnassignedCredentials++
			}
		}
		for _, p := range projects {
			if p.Organisation == "" {
				view.UnassignedProjects++
			}
		}
	}

	return view, nil
}

// applyDriftToRows puts the "its Secret is gone" finding on the row it is about.
//
// This is half of what replaced the "library and the cluster" card. A credential whose Secret has
// vanished is a fact about that credential, so it belongs on its line rather than in a list of names
// under two paragraphs of prose further down the page; the other half is the sentence carrying the
// consequence and the fix, which belongs to no row in particular — see LibraryView.DriftNotices.
//
// Nothing is badged unless the comparison actually ran. An instance with no cluster, or without
// `list` on secrets, has verified nothing, and a table of unbadged rows would be that screen
// claiming a state it never looked at.
func applyDriftToRows(v *LibraryView) {
	if !v.Drift.Checked {
		return
	}
	missing := make(map[string]bool, len(v.Drift.Missing))
	for _, name := range v.Drift.Missing {
		missing[name] = true
	}
	for i := range v.Credentials {
		v.Credentials[i].SecretMissing = missing[v.Credentials[i].Name]
	}
}

// unassignedNote is the warning above a list whose entries belong to no organisation.
//
// Said out loud, because the alternative is a segregation that quietly did not happen. Both forms
// require a choice, so anything in this state was registered before organisations existed or before
// the requirement did — and it is readable by everyone who can sign in, which is exactly what
// somebody setting up organisations believes they have just stopped.
//
// Two sentences rather than one with a noun substituted, because the stakes differ by an order of
// magnitude: an unassigned repository is a clone URL everybody can read, and an unassigned
// credential is the production database password.
// The two nouns are spelled out rather than derived, because "repositorys" is what deriving them
// produces and a warning with a typo in it is a warning people stop reading.
func unassignedNote(n int, kind string) string {
	plural := map[string]string{"repository": "repositories", "credential": "credentials"}[kind]
	count, verb, pronoun := fmt.Sprintf("%d %s", n, plural), "belong", "them"
	if n == 1 {
		count, verb, pronoun = "1 "+kind, "belongs", "it"
	}
	why := "so every account that can sign in may author a job from " + pronoun + "."
	if kind == "credential" {
		why = "so every account that can sign in may use " + pronoun + " — and a credential is the " +
			"one thing in this product whose whole purpose is to be restricted."
	}
	return count + " here " + verb + " to no organisation, " + why + " New ones must name an " +
		"organisation; these predate that rule, and an administrator has to move them."
}

// secretPresence lists the Secrets krow created, or reports why it cannot.
//
// Split out so the nil-inventory case reads as configuration rather than as an error: an instance wired
// without one has not failed to check, it has nothing to check with.
func (s *Server) secretPresence(ctx context.Context, namespace string) ([]port.SecretPresence, error) {
	if s.SecretsPresent == nil {
		return nil, fmt.Errorf("no cluster is attached, so the library cannot be compared with it: %w",
			port.ErrClusterUnavailable)
	}
	return s.SecretsPresent.List(ctx, namespace)
}

// secretNotice explains, in the UI, why no credential can be added.
//
// It names the flag rather than suggesting a workaround, because there is no longer one: a
// credential is a Secret krow created, so an instance that cannot write Secrets cannot have
// credentials. Telling someone to make one with kubectl would be telling them to do the
// thing the rule exists to prevent.
func (s *Server) secretNotice() string {
	if s.AllowSecretCreation {
		return ""
	}
	return "krow is running without --allow-secret-creation, so it cannot write a Secret — " +
		"and a credential is a Secret krow created. Restart it with that flag (and the " +
		"matching RBAC: secrets.allowCreation in the chart) to add credentials. Jobs that " +
		"already reference one keep working; this only stops new ones being registered."
}

// renderProjectForm re-renders the repository form with what was typed and why it was refused.
//
// The project is passed rather than the raw form, because by this point every value has been
// trimmed and the organisation has been checked against what the caller may assign — echoing the
// body back instead would echo a rejected organisation into the picker.
func (s *Server) renderProjectForm(w http.ResponseWriter, r *http.Request, status int,
	p model.Project, errs *model.ValidationError,
) {
	view, err := s.libraryView(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	view.ProjectFormState = ProjectForm{
		Name:          p.Name,
		DisplayName:   p.Spec.DisplayName,
		Description:   p.Spec.Description,
		URL:           p.Spec.URL,
		FollowsBranch: p.Spec.DefaultRefKind.FollowsBranch(),
		Revision:      p.Spec.DefaultRevision,
		Path:          p.Spec.DefaultPath,
		Entrypoint:    p.Spec.DefaultEntrypoint,
		CredentialRef: p.Spec.CredentialRef,
		Organisation:  p.Organisation,
		KnownHosts:    p.Spec.KnownHosts,
		CanScan:       s.HostKeys != nil,
		Errors:        errs,
	}
	s.renderStatus(w, r, status, NextNewProjectPage(s.nav(r, "Add a repository", "repositories"), view))
}

// projectSpecFromForm reads the editable half of a repository out of a submission.
//
// The name is not here and is deliberately not read by it: on the add form it is a separate field,
// and on the edit form it does not exist at all — see store.UpdateProject for why a repository
// cannot be renamed. Two callers and one list of fields, because a field added to the form and to
// only one of the two handlers is a field that silently does nothing on the other path.
// refKindFromForm reads the pin-or-follow radio.
//
// Anything that is not exactly the branch value means commit, including a body carrying no such
// field at all — an older form, a client posting by hand, a test. Read the other way round, an
// omission would silently turn a pinned repository into a following one, and that is the
// direction that changes what runs.
func refKindFromForm(v string) model.GitRefKind {
	if strings.TrimSpace(v) == string(model.GitRefBranch) {
		return model.GitRefBranch
	}
	return model.GitRefCommit
}

func projectSpecFromForm(f url.Values) model.ProjectSpec {
	return model.ProjectSpec{
		DisplayName:       strings.TrimSpace(f.Get("displayName")),
		Description:       strings.TrimSpace(f.Get("description")),
		URL:               strings.TrimSpace(f.Get("url")),
		DefaultRefKind:    refKindFromForm(f.Get("defaultRefKind")),
		DefaultRevision:   strings.TrimSpace(f.Get("defaultRevision")),
		DefaultPath:       strings.TrimSpace(f.Get("defaultPath")),
		DefaultEntrypoint: strings.TrimSpace(f.Get("defaultEntrypoint")),
		CredentialRef:     strings.TrimSpace(f.Get("credentialRef")),
		// Normalised at the boundary, like every other multiline value the browser posts: a ``
		// inside a host key line lands in the base64 blob, so the entry matches no host and the
		// clone fails against a forge whose fingerprint is sitting in the file.
		KnownHosts: normaliseLines(f.Get("knownHosts")),
	}
}

// checkProjectCredential appends the errors a repository's credential reference can produce.
//
// The credential has to exist, and has to be one a clone can use. Checked at the save rather than
// reported later on the list: a repository saved with a credential that does not exist looks correct
// in the table, and the mistake surfaces as a failed clone in whichever job is authored from it
// next. Refusing keeps the error next to the field that caused it.
//
// Shared by the add and the edit form, which is the point of it being a function: an edit that could
// point a repository at a database password while the add form refused one would be a second door
// into the state the first door exists to prevent.
func (s *Server) checkProjectCredential(r *http.Request, p model.Project, all *model.ValidationError) {
	ref := p.Spec.CredentialRef
	if ref == "" || len(all.Errors) > 0 {
		return
	}
	cred, err := s.Defs.GetCredentialByName(r.Context(), p.Namespace, ref, s.scope(r))
	switch {
	case errors.Is(err, port.ErrNotFound):
		all.Errors = append(all.Errors, model.FieldError{
			Field: "credentialRef",
			Message: fmt.Sprintf("no credential named %q is registered. Add it on the Credentials "+
				"screen first, or leave this empty for a public repository", ref),
		})
	case err != nil:
		all.Errors = append(all.Errors, model.FieldError{
			Field:   "credentialRef",
			Message: fmt.Sprintf("could not read credential %q: %v", ref, err),
		})
	case !cred.Spec.Type.UsableForGit():
		all.Errors = append(all.Errors, model.FieldError{
			Field: "credentialRef",
			Message: fmt.Sprintf("%q is a %s credential, which cannot authenticate a git clone. "+
				"Use a git-token or git-ssh credential", ref, cred.Spec.Type),
		})
	}
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, fmt.Errorf("parse form: %w", err))
		return
	}
	// The owner is resolved, not read: with authentication off the form renders no picker and the body
	// carries no organisation, and a repository stored with none is one no scope admits the day
	// authentication is switched on. See Server.ownerOf — the same three checks as the job form's
	// checkOwnership, in the same order, and separate only because a refused library form comes back as
	// a redirect with a sentence rather than as a field error on a re-rendered form.
	org, named := s.ownerOf(r.PostForm.Get("organisation"))
	if !named {
		s.redirectTo(w, r, "/repositories/new", "project",
			"Choose an organisation. Every resource belongs to one, so a repository with none would be "+
				"visible to nobody but an administrator. If none was offered, ask an administrator to "+
				"add you to one. Nothing was created.")
		return
	}
	if !s.mayAssign(r, org) {
		s.redirectTo(w, r, "/repositories/new", "project",
			"You are not a member of that organisation, so a repository cannot be registered in it. "+
				"Nothing was created.")
		return
	}
	// And it has to exist. mayAssign says yes to any string for an administrator, so without this a typo
	// in a hand-made POST registers a repository owned by nobody — in the database, and on no screen at
	// all. Skipped when there is no identity store to ask, where the owner is not a submitted value but
	// the row the composition root ensured at startup.
	if org != "" && s.Identity != nil && !s.organisationExists(r, org) {
		s.redirectTo(w, r, "/repositories/new", "project",
			"That organisation does not exist. Nothing was created.")
		return
	}
	p := model.Project{
		ObjectMeta: model.ObjectMeta{
			Name:      strings.TrimSpace(r.PostForm.Get("name")),
			Namespace: s.DefaultNamespace,
			// Checked above rather than trusted from the form. The picker only offers what the caller
			// may assign; this is what makes the rule hold for a hand-made POST too, which is the only
			// version of it that counts.
			Organisation: org,
		},
		Spec: projectSpecFromForm(r.PostForm),
	}

	all := &model.ValidationError{}
	if err := model.ValidateName(p.Name, p.Namespace); err != nil {
		merge(all, err)
	}
	if err := p.Spec.Validate(); err != nil {
		merge(all, err)
	}
	s.checkProjectCredential(r, p, all)
	if len(all.Errors) > 0 {
		// Back to the form with everything still in it, and 422 rather than a redirect to the list.
		//
		// The redirect was the bug behind "I got the error after creating it": nothing had been
		// created — validation runs before the insert — but landing on the *library list* with a
		// message above it is indistinguishable from a save that went wrong afterwards. And the six
		// fields that were right had to be retyped to fix the one that was not.
		s.renderProjectForm(w, r, http.StatusUnprocessableEntity, p, all)
		return
	}
	if _, err := s.Defs.CreateProject(r.Context(), p); err != nil {
		// A storage failure, which is not a field error — most often the name is already taken.
		// Same treatment: the form, not the list, so it can be corrected where it was typed.
		s.renderProjectForm(w, r, http.StatusUnprocessableEntity, p, &model.ValidationError{
			Errors: []model.FieldError{{Field: "name", Message: err.Error()}},
		})
		return
	}
	// The project's non-secret configuration also goes into the cluster as a
	// ConfigMap, so the library is reconstructible from the cluster and manageable by
	// GitOps. Best-effort: the record is saved either way, and the UI reports the
	// cluster half separately.
	s.materialiseProject(r, p)
	s.syncProject(r, p)
	http.Redirect(w, r, "/repositories?saved=project", http.StatusSeeOther)
}

// createCredential is the one request in krow that may carry a secret value.
//
// The ordering below is deliberate and is the whole of option B:
//
//  1. validate the metadata;
//  2. POST the values to the API server, if any;
//  3. only then record the metadata.
//
// Step 3 last, so a failed write never leaves a credential the UI offers and the
// cluster cannot satisfy. The values exist in r.PostForm and in the SecretRequest for
// the duration of this function and are never copied anywhere that outlives it —
// not into the store, not into a log line, not into the response.
func (s *Server) createCredential(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, fmt.Errorf("parse form: %w", err))
		return
	}
	form := CredentialForm{
		Name:         strings.TrimSpace(r.PostForm.Get("name")),
		DisplayName:  strings.TrimSpace(r.PostForm.Get("displayName")),
		Description:  strings.TrimSpace(r.PostForm.Get("description")),
		Type:         strings.TrimSpace(r.PostForm.Get("type")),
		Organisation: strings.TrimSpace(r.PostForm.Get("organisation")),
	}

	// There is one mode, and krow writing the Secret is it.
	//
	// Pointing a credential at a Secret that already exists used to be the other half of this
	// handler, and removing it is the rule rather than a simplification: a credential exists
	// in krow only if krow created the material behind it. Adopting by name meant the library
	// could vouch for a Secret it had never written — one made by a different operator, or by
	// a job, or holding a service-account token for something the author was never granted.
	// "Registered in the library" then meant "someone typed this name into a box", which is
	// not a provenance claim at all.
	//
	// So when krow cannot write a Secret there is no fallback, and no credential can be
	// added. Refusing is the honest outcome: the alternative is a library whose contents
	// nobody can account for.
	if !s.AllowSecretCreation {
		s.redirectTo(w, r, "/credentials", "credential",
			"krow cannot create a credential here. "+s.secretNotice())
		return
	}

	kind := model.CredentialType(form.Type)
	// Resolved rather than trusted, and the resolved value is what is stored — see Server.ownerOf. A
	// credential is the one thing here whose whole purpose is to be restricted, so an unowned one is the
	// worst version of this bug: with authentication off nothing can be picked, and "" would make it
	// usable by everybody the moment authentication was turned on.
	org, named := s.ownerOf(form.Organisation)
	if !named {
		s.redirectTo(w, r, "/credentials/new", "credential",
			"Choose an organisation. Every resource belongs to one, so a credential with none would be "+
				"usable by nobody but an administrator. If none was offered, ask an administrator to "+
				"add you to one. Nothing was created and no Secret was written.")
		return
	}
	if !s.mayAssign(r, org) {
		s.redirectTo(w, r, "/credentials/new", "credential",
			"You are not a member of that organisation, so a credential cannot be registered in it. "+
				"Nothing was created and no Secret was written.")
		return
	}
	// Same existence check as the repository form and the job form, and the same reason: an administrator
	// may assign anywhere, so a typo would otherwise produce a credential nobody can see and nobody can
	// delete from a screen.
	if org != "" && s.Identity != nil && !s.organisationExists(r, org) {
		s.redirectTo(w, r, "/credentials/new", "credential",
			"That organisation does not exist. Nothing was created and no Secret was written.")
		return
	}
	cred := model.Credential{
		ObjectMeta: model.ObjectMeta{
			Name: form.Name, Namespace: s.DefaultNamespace, Organisation: org,
		},
		Spec: model.CredentialSpec{
			DisplayName: form.DisplayName,
			Description: form.Description,
			Type:        kind,
			// Always true now: the only way to get a credential is for krow to have made
			// its Secret. The field stays because it is provenance, and because rows
			// written before this rule can still say false.
			Managed: true,
		},
	}

	// Values are read here and nowhere else. Keys come from the type's convention,
	// and only those that were actually filled in are collected — an empty field must
	// not become an empty Secret key that git then tries to use.
	// The keys this credential type understands, required and optional together.
	//
	// An allowlist derived from the type, never a scan of every `value.*` parameter in the body,
	// and that is a security property rather than tidiness: reading arbitrary keys would let a
	// crafted request put anything it liked into the Secret krow is about to create — including a
	// key the credential's declared list will not mention, so nothing downstream would show it.
	//
	// Optional keys are included, which the first version of this loop forgot. The form offered a
	// passphrase field and a become-password field while this read only DefaultKeys, so both were
	// silently dropped: filled in by the user, absent from the Secret, and discovered at the first
	// run as an authentication failure with no cause on screen.
	//
	// Over Fields() rather than FieldKeys(), which is the same set — FieldKeys is derived from it — so
	// the allowlist above is unchanged. What the field carries in addition is whether the input was a
	// textarea, which is what secretValue needs to undo the browser's line endings.
	values := model.SecretValues{}
	for _, f := range kind.Fields() {
		if v := r.PostForm.Get("value." + f.Key); v != "" {
			values[f.Key] = secretValue(f, v)
		}
	}
	// krow names the Secret after the credential, so the user does not have to invent a
	// second name for the same thing — and so the name is derived rather than supplied.
	cred.Spec.SecretName = model.CredentialSecretName(form.Name)
	cred.Spec.Keys = values.Keys()

	all := &model.ValidationError{Subject: "credential"}
	if err := model.ValidateName(cred.Name, cred.Namespace); err != nil {
		merge(all, err)
	}
	if err := checkKnownHosts(values); err != nil {
		all.Errors = append(all.Errors, *err)
	}
	if err := cred.Spec.Validate(); err != nil {
		merge(all, err)
	}
	if len(values) == 0 {
		all.Errors = append(all.Errors, model.FieldError{
			Field: "values", Message: "fill in at least one value for this credential type",
		})
	}
	// With nothing filled in, the key errors are dropped and the one about values is kept.
	//
	// The same treatment the job form gives a field it does not render, and the same reason: `keys` is
	// derived from which value boxes were filled in, so an empty submission produced four errors —
	// three of them naming `keys`, none of them a field on this screen — where the actionable message
	// is the last. Reported on a real instance as four sentences for one mistake. The derived Secret
	// name used to be a fifth; that one is fixed at the source, in CredentialSpec.Validate.
	if len(values) == 0 {
		all.Errors = withoutField(all.Errors, "keys")
	}
	if len(all.Errors) > 0 {
		s.redirectTo(w, r, "/credentials", "credential", all.Error())
		return
	}

	err := s.Secrets.Create(r.Context(), port.SecretRequest{
		Name:      cred.Spec.SecretName,
		Namespace: cred.Namespace,
		Type:      secretwrite.SecretTypeFor(form.Type),
		Labels:    credentialLabels(cred),
		Values:    values,
	})
	if err != nil {
		// The error is shown, the values are not. Nothing below this line has
		// access to them anyway.
		s.Logger.Error("create credential secret",
			"credential", cred.Name, "secret", cred.Spec.SecretName, "err", err)
		msg := err.Error()
		if secretwrite.IsDisabled(err) {
			msg = "krow cannot write Secrets here. " + s.secretNotice()
		}
		s.redirectTo(w, r, "/credentials", "credential", msg)
		return
	}

	if _, err := s.Defs.CreateCredential(r.Context(), cred); err != nil {
		// The Secret exists and the record does not. Say so precisely: the operator
		// needs to know there is now an orphan, and its name. There is no "register it
		// as existing" recovery any more, which is why the instruction is to delete it:
		// re-adding the credential under the same name writes the Secret again.
		s.Logger.Error("record credential after writing its secret",
			"credential", cred.Name, "secret", cred.Spec.SecretName, "err", err)
		s.redirectTo(w, r, "/credentials", "credential", fmt.Sprintf(
			"The Secret %s was created but the credential could not be recorded (%v). "+
				"Delete it with kubectl before adding the credential again.",
			cred.Spec.SecretName, err))
		return
	}
	http.Redirect(w, r, "/credentials?saved=credential", http.StatusSeeOther)
}

// ProjectDetailView is one repository and the jobs authored from it.
type ProjectDetailView struct {
	Project ProjectRow
	// Definitions are the jobs whose git source records this repository as where they came from.
	// Names and not links to a spec, because that is what the row carries: the definition copied
	// the URL at save time, so this is provenance rather than a live dependency.
	Definitions []string
	// Namespace is shown beside the definitions, since the list is scoped to one.
	Namespace string

	// LastRevision is the commit the most recent run of any job here actually checked out;
	// LastRevisionJob and LastRevisionAt say which run reported it.
	//
	// Read back from the archive rather than asked of the forge, and that is the whole design of
	// this block. "Where does the branch point right now" would need an API client, a token, and
	// a credential krow must never read — and it answers a question nobody actually has. What
	// matters is what ran. This costs one query against data already stored, is always
	// available, and stays true when the forge is unreachable.
	//
	// It is not a substitute for the revision above: that says what will be fetched next time,
	// this says what was fetched last time, and they differ exactly when somebody has pushed —
	// which is the interesting case. Empty until something has run.
	LastRevision    string
	LastRevisionJob string
	LastRevisionAt  *time.Time
	// Sync is the repository's host_vars and group_vars, as the sync Job last wrote them.
	Sync SyncState
}

// projectDetail is the screen behind a repository's name: what it points at, and who clones it.
//
// It exists because the library could list repositories and answer nothing about them. "Which jobs
// use this?" was a question with no screen — the data was recorded from the first migration
// (git_project_ref, with its own index) and never read back.
//
// The list is the templates a change here moves: each follows this repository unless it pins a
// commit, and saving the repository re-applies the followers (package follow).
func (s *Server) projectDetail(w http.ResponseWriter, r *http.Request) {
	p, err := s.Defs.GetProject(r.Context(), r.PathValue("id"), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// Scoped by the same rule as everything else: the definitions listed are the ones the caller
	// may already see, because this screen must not become a way to learn that a job exists.
	defs, err := s.Defs.DefinitionsUsingProject(r.Context(), p.Namespace, p.Name)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	visible, err := s.definitionsInScope(r, p.Namespace, defs)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// Whether the credential this repository names still exists.
	//
	// The list screen has always shown that badge and this page did not, so a repository whose
	// credential had been forgotten looked perfectly healthy on the one screen somebody opens to
	// check it — the field was on ProjectRow and nothing here set it. A read error other than
	// not-found fails the page rather than rendering the row as fine: "could not check" must never
	// display as clean, which is the same rule the drift report follows.
	missingCred := false
	if ref := p.Spec.CredentialRef; ref != "" {
		_, cerr := s.Defs.GetCredentialByName(r.Context(), p.Namespace, ref, s.scope(r))
		switch {
		case errors.Is(cerr, port.ErrNotFound):
			missingCred = true
		case cerr != nil:
			s.fail(w, r, cerr)
			return
		}
	}
	// What actually ran, most recently, out of this repository.
	//
	// One extra query and not one per job: DefinitionsUsingProject answers in names and the
	// archive is keyed on UIDs, so the definitions are listed once and matched by name rather
	// than read back one at a time. The cost of this screen must not grow with the number of
	// jobs somebody has, which is the thing users add most.
	lastRev, lastJob, lastAt := s.lastRevisionFor(r, p.Namespace, visible)

	page := NextProjectPage
	s.render(w, r, page(s.nav(r, p.Name, "repositories"), ProjectDetailView{
		Sync:            s.syncState(r, p.Namespace, p.Name),
		LastRevision:    lastRev,
		LastRevisionJob: lastJob,
		LastRevisionAt:  lastAt,
		Project: ProjectRow{
			ID: p.UID, Name: p.Name,
			DisplayName:       firstNonEmpty(p.Spec.DisplayName, p.Name),
			Description:       p.Spec.Description,
			URL:               p.Spec.URL,
			FollowsBranch:     p.Spec.DefaultRefKind.FollowsBranch(),
			Revision:          p.Spec.DefaultRevision,
			Path:              p.Spec.DefaultPath,
			Entrypoint:        p.Spec.DefaultEntrypoint,
			Credential:        p.Spec.CredentialRef,
			CredentialMissing: missingCred,
			Browse:            browseLink(p.Spec.URL),
			ManagedBy:         p.ManagedBy,
		},
		Definitions: visible,
		Namespace:   p.Namespace,
	}))
}

// lastRevisionFor answers "which commit did the last run out of this repository check out".
//
// Best-effort by construction: every failure returns the zero value and the screen simply shows
// nothing, because this is provenance and not a safety property. Failing the whole repository page
// because the archive could not be read would trade a useful screen for an empty one — the
// opposite of the rule that governs the credential badge above it, and rightly so: "could not
// check whether the credential still exists" must never render as clean, whereas "nothing has run
// yet" and "could not read the history" are both honestly served by saying nothing.
func (s *Server) lastRevisionFor(r *http.Request, namespace string, names []string) (string, string, *time.Time) {
	if len(names) == 0 || s.Arc == nil {
		return "", "", nil
	}
	wanted := make(map[string]struct{}, len(names))
	for _, n := range names {
		wanted[n] = struct{}{}
	}
	defs, err := s.Defs.List(r.Context(), namespace, s.scope(r))
	if err != nil {
		s.Logger.Warn("could not list jobs to date this repository's last run",
			"namespace", namespace, "err", err)
		return "", "", nil
	}
	keys := make([]string, 0, len(names))
	byUID := make(map[string]string, len(names))
	for _, d := range defs {
		if _, ok := wanted[d.Name]; !ok {
			continue
		}
		keys = append(keys, d.UID)
		byUID[d.UID] = d.Name
	}
	if len(keys) == 0 {
		return "", "", nil
	}
	latest, err := s.Arc.LatestBySource(r.Context(), archive.SourceKindDefinition, keys)
	if err != nil {
		s.Logger.Warn("could not read the last runs of this repository's jobs",
			"namespace", namespace, "err", err)
		return "", "", nil
	}
	// The newest run that actually reported a commit. Not simply the newest run: a job whose
	// clone never finished reports nothing, and skipping it shows the last commit anybody
	// verifiably ran rather than a blank where a failure happens to be most recent.
	var (
		bestSHA, bestJob string
		bestAt           time.Time
	)
	for uid, e := range latest {
		if e.GitRevision == "" || !e.CreatedAt.After(bestAt) {
			continue
		}
		bestSHA, bestJob, bestAt = e.GitRevision, byUID[uid], e.CreatedAt
	}
	if bestSHA == "" {
		return "", "", nil
	}
	at := bestAt
	return bestSHA, bestJob, &at
}

// editProject and updateProject are the repository's edit screen.
//
// It was missing, and its absence was not a gap in a form — it was a dead end in the product. A
// repository that had been registered with the wrong URL, or whose default branch had moved from
// master to main, or that had been made private and now needed a credential, could only be *forgotten
// and registered again*, and forgetting takes the name with it. Meanwhile the picker on the job form
// became the only way to choose a git source (2026-08-03), so a repository row is now the sole route
// to a clone URL: an uncorrectable row is an uncorrectable job.
//
// It reaches only the jobs that follow the repository. A definition copies the URL, the revision and
// the resolved Secret name into its own spec when it is saved, which is what makes an emitted
// manifest reproducible. Since v0.3.2 the save re-copies the URL and revision into every template that
// follows the repository and re-applies it (package follow); a pinned template keeps its commit.
func (s *Server) editProject(w http.ResponseWriter, r *http.Request) {
	p, err := s.Defs.GetProject(r.Context(), r.PathValue("id"), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.renderProjectEditForm(w, r, http.StatusOK, p, nil)
}

func (s *Server) updateProject(w http.ResponseWriter, r *http.Request) {
	// The scoped read is the authorisation, before the body is even parsed: store.UpdateProject
	// takes no scope — it is `UPDATE … WHERE id = ?` — so this read is what stops one
	// organisation's id being edited from another's session. Same shape as deleteProject below,
	// which learnt it the hard way.
	p, err := s.Defs.GetProject(r.Context(), r.PathValue("id"), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, fmt.Errorf("parse form: %w", err))
		return
	}
	// A viewer of an organisation may reach the page; only a member who may assign to it may write.
	// The same check updateCredential makes, and it is about the *existing* owner: this form cannot
	// transfer a repository, so there is no organisation to validate on the way in.
	if !s.mayAssign(r, p.Organisation) {
		s.redirectTo(w, r, "/repositories", "project",
			"You are not a member of the organisation that repository belongs to. Nothing was changed.")
		return
	}
	// A repository a custom resource declares is changed in git. Refused rather than saved-and-reverted:
	// the next reconcile would put the git-declared spec back and the correction would disappear with
	// nothing saying why.
	if editable, why := s.editableManagedProject(p); !editable {
		s.redirectTo(w, r, "/repositories", "project", why+" Nothing was changed.")
		return
	}

	// Read from the stored row and never from the body. The name, the namespace and the organisation
	// are the three a submission must not be able to move: the name is the provenance every
	// definition authored from this repository recorded, and the organisation is who may see it. A
	// crafted POST carrying any of them is ignored rather than refused, because no field on the form
	// produces one.
	p.Spec = projectSpecFromForm(r.PostForm)

	all := &model.ValidationError{}
	if err := p.Spec.Validate(); err != nil {
		merge(all, err)
	}
	// Not model.ValidateName: the name is the stored one, which was validated when it was created and
	// cannot be edited here. Running it would only be able to fail for a row that predates a rule —
	// and refusing to save such a row would make it uneditable, which is exactly the dead end this
	// screen exists to remove.
	s.checkProjectCredential(r, p, all)
	if err := follow.CheckRevision(r.Context(), s.Defs, p); err != nil {
		all.Errors = append(all.Errors, model.FieldError{Field: "defaultRevision", Message: err.Error()})
	}
	if len(all.Errors) > 0 {
		s.renderProjectEditForm(w, r, http.StatusUnprocessableEntity, p, all)
		return
	}
	if err := s.Defs.UpdateProject(r.Context(), p); err != nil {
		// A storage failure is not a field error, so it goes to the form's own slot rather than
		// being pinned on whichever input looks closest. Still the form and not the list: nothing
		// was saved, and a message over the list reads as a save that went wrong afterwards.
		s.renderProjectEditForm(w, r, http.StatusUnprocessableEntity, p, &model.ValidationError{
			Errors: []model.FieldError{{Field: "save", Message: err.Error()}},
		})
		return
	}
	// The ConfigMap mirror follows the row, or the cluster copy of the library would describe the
	// repository as it was registered rather than as it is. Best effort, like the create path: the
	// record is saved either way and the mirror is a convenience, not the source of truth.
	s.materialiseProject(r, p)
	s.followProject(r, p)
	s.syncProject(r, p)
	http.Redirect(w, r, "/repositories?saved=project-updated", http.StatusSeeOther)
}

// renderProjectEditForm renders the edit form with what is stored, or with what was typed and why it
// was refused.
//
// Separate from renderProjectForm rather than a flag on it, because the two pages differ in what
// they may show: this one has no name field and no ownership picker, and passing the add form a
// repository would render both.
func (s *Server) renderProjectEditForm(w http.ResponseWriter, r *http.Request, status int,
	p model.Project, errs *model.ValidationError,
) {
	view, err := s.libraryView(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	view.Notice, view.NoticeKind = outcomeNotice(r.URL.Query())
	view.EditingProject = ProjectRow{
		ID: p.UID, Name: p.Name,
		DisplayName: firstNonEmpty(p.Spec.DisplayName, p.Name),
		ManagedBy:   p.ManagedBy,
	}
	view.ProjectFormState = ProjectForm{
		Name:          p.Name,
		DisplayName:   p.Spec.DisplayName,
		Description:   p.Spec.Description,
		URL:           p.Spec.URL,
		FollowsBranch: p.Spec.DefaultRefKind.FollowsBranch(),
		Revision:      p.Spec.DefaultRevision,
		Path:          p.Spec.DefaultPath,
		Entrypoint:    p.Spec.DefaultEntrypoint,
		CredentialRef: p.Spec.CredentialRef,
		Organisation:  p.Organisation,
		KnownHosts:    p.Spec.KnownHosts,
		CanScan:       s.HostKeys != nil,
		Errors:        errs,
	}
	// Derived from the *stored* row and never from the body, which is the rule the definition form's
	// hook block had to learn: a refused save re-renders the form, so anything the form derives is
	// derived from whatever was posted unless the handler pins it. Here the row was read before the
	// body was parsed, so p.ManagedBy is the repository's own.
	switch editable, why := s.editableManagedProject(p); {
	case !editable:
		view.ProjectFormState.ReadOnly, view.ProjectFormState.ReadOnlyReason = true, why
	}
	s.renderStatus(w, r, status, NextEditProjectPage(s.nav(r, "Edit "+p.Name, "repositories"), view))
}

// definitionsInScope filters names down to the ones the caller may read.
//
// The store query is by namespace and repository, which knows nothing about organisations — so
// without this a member of one organisation could learn the names of another's jobs by opening a
// shared repository. Resolved by asking for each definition under the caller's scope and dropping
// what comes back not-found, which is the same answer every other scoped read gives.
// The namespace is a parameter and no longer s.DefaultNamespace, which was wrong for any caller
// holding an object from another one: a credential in a different namespace had every one of its
// users looked up in the default and dropped as not-found, so the column read "—" over a credential
// that several jobs depended on.
func (s *Server) definitionsInScope(r *http.Request, namespace string, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	if namespace == "" {
		namespace = s.DefaultNamespace
	}
	scope := s.scope(r)
	var out []string
	for _, name := range names {
		d, err := s.Defs.GetByName(r.Context(), namespace, name, scope)
		if errors.Is(err, port.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, d.Name)
	}
	return out, nil
}

// describeUsers names the jobs the caller may see and counts the ones they may not.
//
// The two halves are both necessary. Naming only what is visible is what keeps a scoped read from
// becoming a disclosure through an error message; saying that others exist is what keeps the warning
// honest, because "used by nothing you can see" and "used by nothing" are different facts and only
// the second makes a delete safe.
func describeUsers(visible []string, total int) string {
	hidden := total - len(visible)
	switch {
	case hidden <= 0:
		return humanList(visible)
	case len(visible) == 0:
		return fmt.Sprintf("%d job(s) in other organisations", hidden)
	default:
		return fmt.Sprintf("%s, and %d more in other organisations", humanList(visible), hidden)
	}
}

// deleteConsequence is the sentence the first press answers with, and the notice kind that carries it.
//
// Two of them, because they are not the same decision. A credential nothing uses costs its Secret,
// which krow cannot read back and so cannot restore. One that jobs reference costs that as well as
// the next run of each of them, and "some jobs will break" is not something anybody can act on — so
// the names come from the caller's scope, and a job in another organisation is a count and never a
// name. The kind differs too: `credential-breaks` would be a small lie in the URL of a credential
// nothing uses.
func deleteConsequence(name string, visible []string, total int) string {
	if total == 0 {
		return fmt.Sprintf("%s is not used by any job. The Secret is deleted, and krow cannot read it back.", name)
	}
	return fmt.Sprintf("%s is used by %s: their next run fails.", name, describeUsers(visible, total))
}

// editCredential renders the rotate-and-rename-nothing screen.
func (s *Server) editCredential(w http.ResponseWriter, r *http.Request) {
	cred, err := s.Defs.GetCredential(r.Context(), r.PathValue("id"), s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	view, err := s.libraryView(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	view.Notice, view.NoticeKind = outcomeNotice(r.URL.Query())
	view.Editing = CredentialRow{
		ID: cred.UID, Name: cred.Name,
		DisplayName: firstNonEmpty(cred.Spec.DisplayName, cred.Name),
		Type:        string(cred.Spec.Type),
		SecretName:  cred.Spec.SecretName,
		Keys:        strings.Join(cred.Spec.Keys, ", "),
	}
	view.Form = CredentialForm{
		Name:        cred.Name,
		DisplayName: cred.Spec.DisplayName,
		Description: cred.Spec.Description,
		Type:        string(cred.Spec.Type),
	}
	// The fields of the credential's *own* type, not of the default, and marked with which keys
	// already have material behind them.
	//
	// The screen used to show nothing at all: every value input was blank and indistinguishable
	// from a credential that had never been filled in, so the commonest question on it — "is this
	// set?" — had no answer. What makes the answer possible without breaking anything is that
	// model.CredentialSpec.Keys is krow's *own* record of which keys the Secret carries, written
	// when the material was written. No cluster read, no new port method, and nothing that could
	// grow into one: port.SecretWriter offers Create, Delete and Replace and
	// TestWriterOffersOnlyWrites fails the build if a fourth appears.
	//
	// Indicate, never echo. The placeholder is a fixed run of dots — see CredentialFieldsView.Mask.
	view.FieldsFor = s.fieldsForRotation(cred)
	// The drift the list has just computed for the same request (audit BUG-7). This is the recovery
	// screen: somebody arrives here *because* the list badged the Secret as gone, and the dots used to
	// say "a value is on record" over material the cluster no longer holds. krow's record of the keys
	// is still true about what was written; it is no longer true about what exists, so the indicator
	// goes and the page says why.
	for _, c := range view.Credentials {
		if c.Name == cred.Name && c.SecretMissing {
			view.Editing.SecretMissing = true
			view.FieldsFor.Recorded = nil
		}
	}
	s.render(w, r, NextEditCredentialPage(s.nav(r, "Edit "+cred.Name, "credentials"), view))
}

// updateCredential saves the text, and replaces the material when any value was filled in.
//
// Two operations behind one button, because to the person doing it they are one thing: this
// credential is wrong, here is the correction. What keeps them honest is that neither can silently
// become the other — an empty form never touches the Secret, and a filled one replaces every key
// rather than merging, because krow cannot read what it would be merging with.
func (s *Server) updateCredential(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cred, err := s.Defs.GetCredential(r.Context(), id, s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, fmt.Errorf("parse form: %w", err))
		return
	}
	if !s.mayAssign(r, cred.Organisation) {
		s.redirectTo(w, r, "/credentials", "credential",
			"You are not a member of the organisation that credential belongs to. Nothing was changed.")
		return
	}

	// Read from the stored credential and never from the body. The name, the type, the Secret name
	// and the organisation are exactly the four fields a submission must not be able to move: the
	// Secret name is derived from the name, the type decides the key set, and the organisation is
	// who may see it. A crafted POST carrying any of them is ignored rather than refused, because
	// there is no field on the form that produces one.
	cred.Spec.DisplayName = strings.TrimSpace(r.PostForm.Get("displayName"))
	cred.Spec.Description = strings.TrimSpace(r.PostForm.Get("description"))

	// The same allowlist as creation: the type's own keys, never a scan of value.* in the body. And
	// the same normalisation, through the same function — a rotation is the path somebody uses to
	// *fix* a known_hosts, so it is the last place that should hand the browser's CRLF back.
	values := model.SecretValues{}
	for _, f := range cred.Spec.Type.Fields() {
		if v := r.PostForm.Get("value." + f.Key); v != "" {
			values[f.Key] = secretValue(f, v)
		}
	}

	if len(values) == 0 {
		// Text only. Nothing touches the cluster, so this works on an instance that cannot write
		// Secrets at all — which is the difference between "you may not rotate here" and "you may
		// not correct a typo in a description here".
		if err := s.Defs.UpdateCredential(r.Context(), cred); err != nil {
			s.fail(w, r, err)
			return
		}
		http.Redirect(w, r, "/credentials?saved=credential-updated", http.StatusSeeOther)
		return
	}

	if !s.AllowSecretCreation {
		s.redirectTo(w, r, "/credentials", "credential",
			"krow cannot replace the material behind a credential here. "+s.secretNotice()+
				" The description and display name can still be changed.")
		return
	}

	// Pre-flight: a rotation has to carry every key the type cannot work without.
	//
	// Replace is Delete-then-Create of the whole Secret, so a submission that fills in one field and
	// leaves the rest blank does not rotate one key — it *drops* the others. Both outcomes were bad
	// and neither was reported: for `ssh-auth` and `basic-auth` the apiserver refuses the Create and
	// the old Secret is already gone (port.ErrSecretMaterialLost below, and the credential is left
	// with no material at all); for an Opaque type the Create succeeds and the key list silently
	// shrinks to whatever was typed, because nothing on this path calls CredentialSpec.Validate and
	// store.UpdateCredential validates nothing either.
	//
	// Merging is not the answer and is not available: krow cannot read what it would merge with, and
	// a patch method is the one thing port.SecretWriter must not grow. So it is refused *before* the
	// delete, naming the keys and the fix, and nothing is touched.
	//
	// This became urgent with the dots on the edit form. A form that looks filled in is a form
	// somebody edits one box of — which is exactly the submission this refuses.
	if missing := missingRequiredKeys(cred.Spec.Type, values); len(missing) > 0 {
		s.redirectTo(w, r, "/credentials/"+id+"/edit", "credential", fmt.Sprintf(
			"Nothing was changed and nothing was deleted. Filling in any value replaces the whole "+
				"Secret behind %s, so every key a %s credential requires has to be filled in — these "+
				"were left blank: %s. Its Secret %s is untouched. Fill them in and save again, or "+
				"leave every value blank to change only the display name and description.",
			cred.Name, cred.Spec.Type, strings.Join(missing, ", "), cred.Spec.SecretName))
		return
	}

	// And before the delete for the same reason: a rotation is usually somebody *fixing* a
	// known_hosts, so it is the likeliest place for a wrong paste to arrive — and the version of
	// this that refused afterwards would have destroyed working material to report it.
	if err := checkKnownHosts(values); err != nil {
		s.redirectTo(w, r, "/credentials/"+id+"/edit", "credential", fmt.Sprintf(
			"Nothing was changed and nothing was deleted. %s Its Secret %s is untouched.",
			err.Message, cred.Spec.SecretName))
		return
	}

	// Replace is Delete then Create, and its two failures need opposite words.
	//
	// A refusal at the delete changed nothing — the commonest cause is that the instance was not
	// granted `deletecollection`, and the old Secret is exactly where it was. Only a failure at the
	// *create* leaves the credential with no material, and that one is urgent: the row still exists
	// and every screen still lists it, so nothing else reveals it until a job fails to mount.
	//
	// The first version of this said "may now be missing" for both, which sent somebody to check a
	// cluster that was fine while the real problem was a Helm value.
	if err := s.Secrets.Replace(r.Context(), port.SecretRequest{
		Name:      cred.Spec.SecretName,
		Namespace: cred.Namespace,
		Type:      secretwrite.SecretTypeFor(string(cred.Spec.Type)),
		Labels:    credentialLabels(cred),
		Values:    values,
	}); err != nil {
		s.Logger.Error("replace credential secret",
			"credential", cred.Name, "secret", cred.Spec.SecretName, "err", err)
		msg := err.Error()
		if secretwrite.IsDisabled(err) {
			msg = "krow cannot write Secrets here. " + s.secretNotice()
		}
		if errors.Is(err, port.ErrSecretMaterialLost) {
			s.redirectTo(w, r, "/credentials", "credential", fmt.Sprintf(
				"The old Secret %s was removed and the new one could not be written (%s). "+
					"This credential now has no material behind it and jobs using it will fail to "+
					"start — save it again to write it.",
				cred.Spec.SecretName, msg))
			return
		}
		s.redirectTo(w, r, "/credentials", "credential", fmt.Sprintf(
			"Nothing was changed: %s could not be replaced (%s). Its Secret %s is untouched.",
			cred.Name, msg, cred.Spec.SecretName))
		return
	}

	cred.Spec.Keys = values.Keys()
	if err := s.Defs.UpdateCredential(r.Context(), cred); err != nil {
		// The Secret was replaced and the row was not, so the library advertises the old key list
		// over new material. Named, because the fix is to save again and nothing on screen says so.
		s.Logger.Error("record credential after replacing its secret",
			"credential", cred.Name, "secret", cred.Spec.SecretName, "err", err)
		s.redirectTo(w, r, "/credentials", "credential", fmt.Sprintf(
			"The Secret %s was replaced but the credential record could not be updated (%v). "+
				"Save it again — the material in the cluster is already the new one.",
			cred.Spec.SecretName, err))
		return
	}
	http.Redirect(w, r, "/credentials?saved=credential-rotated", http.StatusSeeOther)
}

// deleteProject forgets a repository.
//
// The scoped read is the authorisation. `store.DeleteProject` takes no scope — it is `DELETE … WHERE
// id = ?` — so until 2026-08-03 this handler destroyed any repository whose id reached it, from any
// organisation, with no read and no check at all. `deleteCredential` below has always resolved through
// a scoped read first; this is the same rule, and the reason it is a rule rather than a habit is that
// the compiler cannot ask for it while the store method takes no `model.Scope`.
func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, err := s.Defs.GetProject(r.Context(), id, s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// A repository git declares is removed in git: forgetting only the row would be undone by the next pass.
	if editable, why := s.editableManagedProject(p); !editable {
		s.redirectTo(w, r, "/repositories", "project", why)
		return
	}
	if !s.confirmByName(w, r, "POST /repositories/{id}/delete", p.Name, "") {
		return
	}
	if err := s.Defs.DeleteProject(r.Context(), id); err != nil {
		s.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/repositories?saved=project-deleted", http.StatusSeeOther)
}

// deleteCredential forgets the reference. It does not delete the Secret, because krow
// has no `delete` verb on secrets — deliberately. The notice says which Secret is left
// behind so the operator can act on it.
//
// It also refuses while a definition still references the credential. Nothing already
// emitted would break — a definition copied the Secret name into its own spec and the
// CronJob in the cluster does not consult the library — but the *next* edit of those
// definitions would find the credential gone and be unable to save, and the rule that a
// job may only reference a registered credential would have been broken by a deletion
// rather than by an authoring mistake. Naming the definitions turns a later mystery into
// a decision made now.
func (s *Server) deleteCredential(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cred, err := s.Defs.GetCredential(r.Context(), id, s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	used, err := s.Defs.DefinitionsUsingCredential(r.Context(), cred.Namespace, cred.Name)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// Named only where the caller may already see them, counted where they may not.
	//
	// The screen's Used by column runs this same answer through the scope, so a definition in
	// another organisation is dropped and the row reads "—". This message did not, and interpolated
	// the raw list — so pressing Delete on a credential the screen had just called unused replied
	// with the names of another organisation's jobs, to the one caller the scope exists to hide them
	// from. The warning is still complete, because the *count* is what decides whether to go ahead
	// and the names are only useful for the jobs you can go and fix.
	visible, err := s.definitionsInScope(r, cred.Namespace, used)
	if err != nil {
		// Refuse rather than fall back to naming everything: a scoping failure must not downgrade
		// into the disclosure this exists to prevent.
		s.fail(w, r, err)
		return
	}
	// A credential in use may be deleted, and until now it could not be.
	//
	// The refusal that used to be here was the wrong shape. It made a credential referenced by any job
	// undeletable until every one of those jobs had been edited, which in practice means a credential
	// that is *already* wrong — a leaked key, a rotated account — cannot be removed at the moment
	// somebody most wants it gone. And the thing it was protecting against does not need protecting:
	// nothing running breaks, because a running pod already holds the material, and the definitions
	// that reference it report the breakage themselves. `ui.derivedStatus` has said
	// "references credential X whose Secret Y no longer exists" since it was written; this refusal was
	// what made that message unreachable.
	//
	// So the consequence is shown *before* the button instead — the Credentials screen lists which jobs
	// each credential is used by — and a delete that would break jobs needs a second, explicit press.
	// That is the ordering the Definition of Done asks for: every button either works or says why it
	// does not, before it is pressed.
	// `?arm=<id>` is how the second press differs from the first, and it is a query parameter rather
	// than anything remembered here: the screen re-renders that one row's Delete with a hidden
	// confirmation, so the state lives in the URL exactly as every filter on this product does. Nothing
	// is recorded, so an abandoned confirmation expires by being navigated away from.
	// Unconditional since 2026-09-04, and the change is worth its own sentence.
	//
	// The gate used to be `len(used) > 0`, so a credential nothing referenced was deleted on the
	// first press — the Secret gone, and krow cannot read one back to put it there again. That was
	// the case the generic confirmation in confirm_table.go was covering, and covering it there cost
	// four presses for a credential that *was* referenced: the interstitial, the armed row, then
	// both a second time, because the armed press is a fresh POST and the middleware asks again.
	// A question asked twice is one people learn to click through, which is the failure mode the
	// interstitial exists to avoid, so this route is exempt there and asks here — once, in the only
	// place that can name what breaks.
	if !s.confirmByName(w, r, "POST /credentials/{id}/delete", cred.Name, deleteConsequence(cred.Name, visible, len(used))) {
		return
	}
	// The Secret first, the row second, and that order is the one that is repairable.
	//
	// Deleting the row first would leave a Secret nothing refers to and nothing can name again: the
	// Secret's name is *derived* from the credential name, so registering that name a second time
	// would hit Create's refusal to overwrite — a credential you deleted would be a credential you
	// could never recreate. That was the behaviour until now. The reverse order leaves, at worst, a
	// row whose Secret is already gone, which the next delete finishes and which the library screen
	// can report.
	//
	// The delete refuses any Secret without krow's managed-by label, so forgetting a credential can
	// never destroy an object krow did not make.
	if err := s.Secrets.Delete(r.Context(), cred.Namespace, cred.Spec.SecretName); err != nil {
		// A disabled writer is not a failure here. An instance that cannot create Secrets has none
		// of its own, so there is nothing to remove and the row should still go.
		if !secretwrite.IsDisabled(err) {
			s.Logger.Error("delete credential secret",
				"credential", cred.Name, "secret", cred.Spec.SecretName, "err", err)
			s.redirectTo(w, r, "/credentials", "credential", "Nothing was deleted: the Secret could not "+
				"be removed, and deleting the credential first would leave a Secret no name could "+
				"reach again. "+err.Error())
			return
		}
	}
	if err := s.Defs.DeleteCredential(r.Context(), id); err != nil {
		s.fail(w, r, err)
		return
	}
	http.Redirect(w, r,
		"/credentials?saved=credential-deleted&secret="+url.QueryEscape(cred.Spec.SecretName),
		http.StatusSeeOther)
}

// materialiseProject mirrors a project into a ConfigMap in the jobs namespace.
//
// Non-secret configuration belongs in a ConfigMap, the same way credential values
// belong in a Secret. It makes the library reconstructible from the cluster and
// manageable by GitOps, and it costs nothing on the critical path: a project's values
// are copied into a definition's spec at authoring time, so a job never reads this.
//
// Best-effort by design. The record in SQLite is the one the UI serves; this is the
// cluster-facing projection, and a cluster that is unreachable must not stop someone
// registering a repository.
func (s *Server) materialiseProject(r *http.Request, p model.Project) {
	if s.Materialiser == nil {
		return
	}
	err := s.Materialiser.PutProject(r.Context(), p)
	switch {
	case err == nil:
		s.Logger.Info("mirrored project to a ConfigMap", "project", p.Name)
	case errors.Is(err, port.ErrClusterUnavailable):
		s.Logger.Info("project saved but not mirrored", "project", p.Name, "reason", s.ClusterNote)
	default:
		s.Logger.Error("mirror project to a ConfigMap", "project", p.Name, "err", err)
	}
}

// secretValue is one submitted credential value, with the browser's line endings taken back out.
//
// **A textarea posts CRLF** — the HTML form-submission algorithm normalises newlines to it — so
// `known_hosts` and `ssh-privatekey` arrived with a `\r` per line however they were pasted, and krow
// wrote those bytes into the Secret. OpenSSH parses known_hosts line by line, so the `\r` lands inside
// the base64 key blob: no entry matches, nothing can prompt (BatchMode), and every play fails with
// *Host key verification failed*. The key itself kept working because PEM was defined with CRLF, which
// is why every diagnosis pointed at the user's file — and krow cannot show it, because it never reads
// back what it wrote.
//
// Normalised here, at the one boundary that knows the value came from an HTML form; not in model or
// secretwrite, which take bytes from anywhere. The final newline is added for the same class of
// reason: OpenSSH refuses a key without one.
func secretValue(f model.CredentialField, submitted string) []byte {
	if !f.Multiline {
		// Single-line inputs cannot carry a newline: the browser strips CR and LF from <input>. So
		// there is nothing to normalise, and a value that somehow contains one is left exactly as it
		// was rather than being second-guessed — a password is bytes, not text.
		return []byte(submitted)
	}
	v := strings.ReplaceAll(submitted, "\r\n", "\n")
	// A lone CR too, which is what a paste from a very old Mac editor leaves behind. Cheap, and the
	// failure it prevents is the same one.
	v = strings.ReplaceAll(v, "\r", "\n")
	if !strings.HasSuffix(v, "\n") {
		v += "\n"
	}
	return []byte(v)
}

// credentialLabels is what marks the Secret behind a credential.
//
// One function for the create and the rotate paths, which had a copy each. That mattered the moment the
// organisation label arrived: a Secret written by one path and re-written by the other would have
// carried different labels for the same credential, so `-l krow.dev/organisation=x` would have listed
// it or not depending on which screen last touched it.
//
// managed-by is the *authorisation* for deleting it — see secretwrite.Writer.Delete, which addresses the
// object by selector so that krow never reads it. The organisation is ownership, and deliberately not
// part of that selector; the reason is written at deleteCredential.
func credentialLabels(cred model.Credential) map[string]string {
	labels := map[string]string{
		"app.kubernetes.io/managed-by": "krow",
		"krow.dev/credential":          cred.Name,
	}
	if cred.Organisation != "" {
		labels[model.LabelOrganisation] = cred.Organisation
	}
	return labels
}

// checkKnownHosts refuses a submitted known_hosts that is certainly not one.
//
// The only value on this form krow validates the *content* of, and the asymmetry that justifies it
// is the one the CRLF bug taught: krow never reads a secret back, so a malformed known_hosts is
// invisible for ever after this moment and surfaces only as "Host key verification failed" inside a
// pod. A private key or a public key pasted into this box is a mistake with no other opportunity to
// be caught.
//
// Deliberately not a check that the file is *right* — that would need the hosts, which are on
// another screen. Coverage is checked where both are in hand, at authoring: see
// checkCredentialBindings.
func checkKnownHosts(values model.SecretValues) *model.FieldError {
	v, ok := values[model.KnownHostsKey]
	if !ok {
		return nil
	}
	err := model.KnownHostsProblem(v)
	if err == nil {
		return nil
	}
	return &model.FieldError{
		Field:   "value." + model.KnownHostsKey,
		Message: capitalise(err.Error()) + ".",
	}
}

// capitalise starts a sentence, because model returns error strings and this renders prose.
func capitalise(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// missingRequiredKeys reports which of a type's required keys a submission left blank.
//
// Read from model.CredentialType.RequiredKeys rather than from a list here: that function is what
// CredentialSpec.Validate checks and what the Kubernetes Secret type enforces, and a second copy
// of the rule is a second copy to disagree with the first.
func missingRequiredKeys(t model.CredentialType, values model.SecretValues) []string {
	var out []string
	for _, key := range t.RequiredKeys() {
		if len(values[key]) == 0 {
			out = append(out, key)
		}
	}
	return out
}

// CredentialFieldsView is the fragment's input.
type CredentialFieldsView struct {
	Fields []model.CredentialField
	// Projection explains how this type reaches a job — files or environment — because that is the
	// thing that surprises people and it changes with the type.
	Projection string

	// Rotating marks the edit form rather than the add form. False for the HTMX fragment, which is
	// only ever fetched by the type picker on the add form: the type cannot be changed on an
	// existing credential, so there is nothing there to swap.
	Rotating bool
	// Recorded is the keys krow recorded when the material was last written — CredentialSpec.Keys,
	// its own note of what is in the Secret, never a read of the Secret itself.
	Recorded map[string]bool

	// Type is which credential this field set belongs to. Carried because the known_hosts fragment
	// re-renders itself through a route that has to be told, and the type is not editable on the
	// rotation form so there is no other field it could come from.
	Type model.CredentialType
}

// fieldsFor is the input list for one credential type.
//
// No Scannable any more: nothing on this form scans. A credential's known_hosts was the only field
// a control ever filled in, and both have moved to the inventory — which is the object that knows
// which addresses to scan without being told.
func (s *Server) fieldsFor(t model.CredentialType) CredentialFieldsView {
	return CredentialFieldsView{Fields: t.Fields(), Projection: t.Projection(), Type: t}
}

// fieldsForRotation is the same field set, plus what krow knows about the existing material.
func (s *Server) fieldsForRotation(cred model.Credential) CredentialFieldsView {
	v := s.fieldsFor(cred.Spec.Type)
	v.Rotating = true
	v.Recorded = make(map[string]bool, len(cred.Spec.Keys))
	for _, k := range cred.Spec.Keys {
		v.Recorded[k] = true
	}
	return v
}

// The known_hosts field, the Scan hosts control and the route behind them used to live here, on the
// credential form. They are not deleted — they moved to the inventory, where the same scan needs no
// question. Asking a credential form which hosts to scan was always asking the wrong object: the
// answer is the inventory's, and typing it a second time is how an entry ends up keyed on `edge-01`
// when the play connects to `10.42.7.11`. See ui.inventoryKeyscan.

// mask is the placeholder standing in for material that exists.
//
// A fixed run of dots, and the fixed part is the point: a placeholder whose length tracked the
// value would be krow disclosing something about a secret — and krow does not have the value to
// measure anyway. What it is asserting is only that a key has material behind it, which is exactly
// what CredentialSpec.Keys records.
const mask = "••••••••••••"

// Mask is the placeholder for one field on the rotation form, empty everywhere else.
func (v CredentialFieldsView) Mask(key string) string {
	if !v.Rotating || !v.Recorded[key] {
		return ""
	}
	return mask
}

// State is the sentence under one field on the rotation form: whether a value is on record.
//
// Both halves are said out loud. Without the sentence the dots are ambiguous with a value somebody
// typed, which would make an indicator into a lie; and the *negative* is the more useful of the two
// — it is how somebody discovers that the optional key they believed they had filled in was never
// written, which today is a question only a failed run answers.
func (v CredentialFieldsView) State(key string) string {
	if !v.Rotating {
		return ""
	}
	// Short, and the length is the point. This used to repeat "A value is on record for this key. It
	// is not shown, and cannot be: krow never reads back what it wrote. Typing here replaces it."
	// under *every* field — twenty words, four or five times down one form, identical each time. The
	// paragraph above the fields already says all of it once. What was left was a page where the
	// repeated boilerplate outweighed the actual content, so the two facts that differ per field —
	// which keys have material, and what the stored known_hosts covers — were buried in it. Reported
	// as "when I edit I see nothing", which was exactly right.
	//
	// Both states still say themselves out loud, which is the part that mattered: the negative is how
	// somebody discovers that the optional key they believed they had filled in was never written.
	if v.Recorded[key] {
		return "On record — not shown, and replaced by anything typed here."
	}
	return "Not set."
}

// credentialFields serves the value inputs for one credential type.
//
// A GET returning markup, like the form's other fragments. It reads a type name and returns field
// *descriptions* — no values, nothing from the database, nothing about any existing credential — so
// there is nothing here for a crafted request to extract. An unknown type renders the generic set
// rather than erroring: the picker cannot produce one, so an unknown value means a hand-made
// request, and answering it with a plain form is less interesting to whoever sent it than an error
// naming what was wrong.
func (s *Server) credentialFields(w http.ResponseWriter, r *http.Request) {
	kind := model.CredentialType(r.URL.Query().Get("type"))
	if !kind.Valid() {
		kind = model.CredentialGeneric
	}
	// No-store: the fragment carries no secret, and a cached one would show the wrong fields after
	// the picker changed.
	w.Header().Set("cache-control", "no-store")
	s.render(w, r, credentialFieldsComponent(r, s.fieldsFor(kind)))
}

// DriftView is the library measured against the Secrets that actually exist.
//
// Three states, and keeping them apart is the whole value: matched, drifted, and *unknown*. An
// instance with no cluster or without `list` on secrets has not checked, and rendering that as "the
// library is clean" would be a screen lying about the one thing it exists to verify — the same rule the
// overview follows when it prints "—" instead of 100%.
type DriftView struct {
	// Checked is false when the comparison could not be made at all.
	Checked bool
	// Note explains why, when Checked is false. Never empty in that case.
	Note string
	// Orphans are Secrets krow created that no credential claims any more.
	//
	// Litter, and not harmless litter: the Secret name is derived from the credential name, so an
	// orphan blocks registering that name again. It appears when a credential was forgotten on an
	// instance that could not delete Secrets, or when rows were removed from the database by hand.
	Orphans []OrphanRow
	// Missing are credentials in the library whose Secret is not in the cluster.
	//
	// The more urgent of the two: every job mounting one sits in CreateContainerConfigError for ever,
	// which is now recorded in the archive rather than silently absent — see internal/krow/watch.
	Missing []string
}

// OrphanRow is one unclaimed Secret.
type OrphanRow struct {
	Name string
	// Credential is the name from the label, which may be empty or may name something deleted. Shown
	// as-is: a label that disagrees with the library is the evidence, not a detail to normalise away.
	Credential string
	Age        string
}

// newDrift compares the library against the cluster.
//
// Read-only, and deliberately offers nothing. Finding an unclaimed Secret produces a report and never
// an adopt button: a credential exists only if krow created its Secret, and adopt-by-name is the path
// TestTheCredentialFormCannotNameASecret keeps closed. The remedy for litter is removal.
func newDrift(creds []model.Credential, present []port.SecretPresence, err error, now time.Time) DriftView {
	if err != nil {
		return DriftView{Note: "krow could not compare the library with the cluster, so nothing below " +
			"is a statement about what exists there: " + err.Error()}
	}

	claimed := make(map[string]bool, len(creds))
	byName := make(map[string]bool, len(present))
	for _, s := range present {
		byName[s.Name] = true
	}
	d := DriftView{Checked: true}
	for _, c := range creds {
		claimed[c.Spec.SecretName] = true
		if !byName[c.Spec.SecretName] {
			d.Missing = append(d.Missing, c.Name)
		}
	}
	for _, s := range present {
		if claimed[s.Name] {
			continue
		}
		d.Orphans = append(d.Orphans, OrphanRow{
			Name: s.Name, Credential: s.CredentialName, Age: humanSince(now, s.CreatedAt),
		})
	}
	slices.Sort(d.Missing)
	slices.SortFunc(d.Orphans, func(a, b OrphanRow) int { return strings.Compare(a.Name, b.Name) })
	return d
}

// humanSince renders an age coarsely: an orphan's exact age is never the question, only whether it is
// minutes old (a delete that half-failed a moment ago) or weeks old (litter nobody noticed).
func humanSince(now, then time.Time) string {
	d := now.Sub(then)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// Clean reports whether the comparison was made and found nothing. Distinct from "not checked", which
// is why this is a method rather than a len() in the template.
func (d DriftView) Clean() bool { return d.Checked && len(d.Orphans) == 0 && len(d.Missing) == 0 }

// DriftNotice is one sentence of the drift report, ready to render.
type DriftNotice struct {
	// Class is the box it goes in: "errbox" for material that is gone, "warnbox" for litter and for
	// a comparison that could not be made, and "" for the one state that has earned a plain
	// sentence.
	Class string
	Text  string
}

// DriftNotices is the whole library-versus-cluster report, compressed to at most two sentences.
//
// It replaced a card with two headings, two paragraphs and a table, and the reason is what the user
// said: the screen was long and the part they came for was underneath it. What could **not** happen
// is losing the report itself — a Secret vanishing from under a credential is the failure this
// product is least willing to be silent about, because every job mounting one sits in
// CreateContainerConfigError for ever and nothing else on any screen says why.
//
// So the compression is in the presentation only. The three states are still three: not checked
// (warn, and never rendered as clean — the same rule the overview follows when it prints "—"
// instead of 100%), clean (one plain sentence, which has to exist or "we looked and it is fine" and
// "we did not look" would render identically as an absence), and drifted. *Which* credentials are
// missing is on the rows themselves, as a badge, because that is a fact about a credential and
// belongs on its line; the sentence here carries the consequence and the fix, which belong to
// neither row in particular.
func (v LibraryView) DriftNotices() []DriftNotice {
	d := v.Drift
	if !d.Checked {
		return []DriftNotice{{Class: "warnbox", Text: d.Note}}
	}
	if d.Clean() {
		return []DriftNotice{{Text: "Every credential here has its Secret in " + v.Namespace +
			", and krow left no unclaimed Secrets behind."}}
	}
	var out []DriftNotice
	if len(d.Missing) > 0 {
		// Named as well as badged. The badge answers "which row", and the names answer the question
		// somebody asks a colleague, which is "what is broken" — and this text is what gets pasted.
		out = append(out, DriftNotice{Class: "errbox", Text: "Secret missing: " +
			strings.Join(d.Missing, ", ") + ". These are registered here and absent from " +
			v.Namespace + ", so every job mounting one sits in CreateContainerConfigError and never " +
			"starts. Delete the credential and register it again — the value cannot be recovered, " +
			"because krow never stored it."})
	}
	if len(d.Orphans) > 0 {
		names := make([]string, 0, len(d.Orphans))
		for _, o := range d.Orphans {
			names = append(names, o.Name+" ("+o.Age+")")
		}
		out = append(out, DriftNotice{Class: "warnbox", Text: "Secrets nothing claims: " +
			strings.Join(names, ", ") + ". krow created these in " + v.Namespace + " and no " +
			"credential refers to them any more — a credential deleted on an instance that could " +
			"not delete Secrets, or rows removed by hand. Not harmless: a credential's Secret name " +
			"is derived from its own name, so an orphan blocks registering that name again. Remove " +
			"them with kubectl delete secret. There is deliberately no button for it here, because " +
			"a credential exists only if krow created its Secret."})
	}
	return out
}

// hostKeyNote says which string the entry has to be keyed on.
//
// Named rather than inlined because it is the sentence the whole field exists for: an entry keyed on
// anything but this is read by nobody, and the resulting failure — "Host key verification failed"
// against a forge that is up, with a correct-looking file — is the one this product has already been
// bitten by twice, at the inventory and here.
func hostKeyNote(f ProjectForm) string {
	return "The entry must be keyed on " + f.HostKeyTarget() +
		", which is what ssh looks up for this URL. Scan host key does that for you."
}

// projectKeyscan fetches the forge's host key for the URL currently in the form.
//
// Takes no host of its own — the target comes from model.CloneHost over the URL posted alongside,
// which is the same derivation the emitter and the validator use. That is the mechanism, not a
// convenience: nobody types the host twice, so nobody can type it differently the second time, and
// an entry keyed on something ssh never looks up is not a mistake this form can produce.
//
// Stores nothing. What comes back is markup holding the candidate line and its fingerprint; the
// repository is written when the form itself is submitted.
func (s *Server) projectKeyscan(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, fmt.Errorf("parse form: %w", err))
		return
	}
	form := ProjectForm{
		URL:        strings.TrimSpace(r.PostForm.Get("url")),
		KnownHosts: normaliseLines(r.PostForm.Get("knownHosts")),
		CanScan:    true,
	}
	form.Errors = &model.ValidationError{Subject: "repository"}

	host := model.CloneHost(form.URL)
	switch {
	case s.HostKeys == nil:
		// Reachable only by a hand-made request — the control is not rendered without a scanner —
		// so this refuses rather than crashing.
		form.Errors.Errors = append(form.Errors.Errors, model.FieldError{Field: "knownHosts",
			Message: "This instance has no host key scanner wired. Paste the output of `ssh-keyscan` instead."})
		s.render(w, r, forgeHostKeysComponent(r, form))
		return
	case host == "":
		form.Errors.Errors = append(form.Errors.Errors, model.FieldError{Field: "knownHosts",
			Message: "Fill in an ssh:// or scp-style clone URL first — the scan reads it to know " +
				"which host to ask, which is what keeps the entry keyed on the string ssh looks up. " +
				"An https URL needs no host key: it is verified by TLS against the forge's certificate."})
		s.render(w, r, forgeHostKeysComponent(r, form))
		return
	}

	// One host, so keyscan's batch limit is not in play. The target is logged rather than counted:
	// this is a route that makes krow open an outbound connection to an address out of a request,
	// and "which host did somebody point this at" is a question an operator may need to answer.
	results, err := s.HostKeys.Scan(r.Context(), []string{host})
	if err != nil {
		form.Errors.Errors = append(form.Errors.Errors,
			model.FieldError{Field: "knownHosts", Message: err.Error()})
		s.render(w, r, forgeHostKeysComponent(r, form))
		return
	}
	s.Logger.Info("scanned a forge host key", "host", host)

	var lines []string
	seen := map[string]bool{}
	add := func(line string) {
		if line = strings.TrimSpace(line); line != "" && !seen[line] {
			seen[line] = true
			lines = append(lines, line)
		}
	}
	// Merged with what is in the box rather than replacing it: a forge presents several keys, and a
	// second scan after a rotation must not discard an entry that is still valid.
	for existing := range strings.SplitSeq(form.KnownHosts, "\n") {
		add(existing)
	}
	var failure string
	for _, res := range results {
		if res.Err != "" {
			failure = res.Err
		}
		for _, k := range res.Keys {
			add(k.Line)
		}
	}
	if len(lines) > 0 {
		form.KnownHosts = strings.Join(lines, "\n") + "\n"
	}
	if failure != "" {
		form.Errors.Errors = append(form.Errors.Errors, model.FieldError{Field: "knownHosts",
			Message: host + " did not answer on port 22: " + failure +
				". Nothing has been changed — a clone cannot verify a host that will not present a key."})
	}
	s.render(w, r, forgeHostKeysComponent(r, form))
}

// followProject moves the templates following p to its revision and re-applies them (package follow).
// After the save and best effort, like the ConfigMap mirror: the repository is saved either way, and
// a template that could not follow is named in the log and still shows its old revision on its page.
func (s *Server) followProject(r *http.Request, p model.Project) {
	f := follow.Follower{Store: s.Defs, Applier: s.Applier, Logger: s.Logger}
	if s.Activity != nil {
		f.Activity = s.Activity
	}
	res, err := f.Project(r.Context(), p)
	if err != nil && s.Logger != nil {
		s.Logger.Error("templates following a repository", "project", p.Name, "err", err)
	}
	if len(res.Updated) > 0 && s.Logger != nil {
		s.Logger.Info("templates moved to their repository's revision", "project", p.Name, "templates", res.Updated)
	}
}
