package ui

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// The one-screen launch: from a repository in the library, pick what to run, press Run.
//
// **It is not a second way to create a job.** A press builds the same url.Values a submission of the
// job form would carry, passes them through DecodeForm, Server.validate, checkOwnership and
// storeNewDefinition, and launches through the applier the Run button uses. What it adds is what the
// form asks a person for and this screen derives: the name, the on-demand schedule, and everything
// else left to model.Defaults. If it ever needs a rule of its own, that rule belongs on the shared path.
//
// **krow cannot list the repository's playbooks, and the screen says so.** It makes no outbound request
// to a forge, which is a documented property with a whole class of question removed behind it: no token
// to store, no API root to validate, no rate limit to budget. A clone in the server would be the same
// thing with a bigger disk bill. So the entrypoint is typed, with a datalist of what krow already knows.
//
// Razor: nothing here is on a running job's path. If the product is switched off the definition this
// wrote is a row nobody reads and the Job it created carries on; there is no queue and no retry.

// quickRunInput is everything this screen takes from a request, and the whole of it.
//
// A closed struct rather than the posted url.Values, so a clone URL, a Secret name, an image, a command,
// an owner or a job name in the body has nowhere to land: quickRunInput.formValues is what DecodeForm
// sees, and it is built from these fields and from the library row.
type quickRunInput struct {
	Entrypoint       string
	RuntimeRef       string
	InventoryRef     string
	GitCredentialRef string
	// Bindings is the runtime's credential pickers, keyed by contribution. A name the runtime does not
	// declare is refused by checkCredentialBindings, and an unregistered credential by LibraryResolver.
	Bindings map[string]string
}

func quickRunInputFrom(v url.Values) quickRunInput {
	return quickRunInput{
		Entrypoint:       strings.TrimSpace(v.Get("gitEntrypoint")),
		RuntimeRef:       strings.TrimSpace(v.Get("runtimeRef")),
		InventoryRef:     strings.TrimSpace(v.Get("inventoryRef")),
		GitCredentialRef: strings.TrimSpace(v.Get("gitCredentialRef")),
		Bindings:         prefixed(v, "credential."),
	}
}

// formValues is the submission the job form would have made for this choice.
//
// Going through DecodeForm rather than filling a Form by hand keeps one decode: a field the form starts
// defaulting tomorrow is defaulted here as well, and the clone URL stays what DecodeForm never reads.
// gitProjectWas is left out on purpose, so pinGitRevision copies the revision and its kind from the
// library row as it does for a repository just picked on the form.
func (in quickRunInput) formValues(p model.Project, name string) url.Values {
	v := url.Values{
		"name":             {name},
		"displayName":      {firstNonEmpty(p.Spec.DisplayName, p.Name) + ": " + in.Entrypoint},
		"codeKind":         {string(model.CodeSourceGit)},
		"gitProjectRef":    {p.Name},
		"gitCredentialRef": {in.GitCredentialRef},
		"gitPath":          {p.Spec.DefaultPath},
		"gitEntrypoint":    {in.Entrypoint},
		"runtimeKind":      {string(model.RuntimeCatalog)},
		"runtimeRef":       {in.RuntimeRef},
		"inventoryRef":     {in.InventoryRef},
		"scheduleMode":     {scheduleOnDemand},
	}
	for contribution, credential := range in.Bindings {
		v.Set("credential."+contribution, credential)
	}
	return v
}

// QuickRunView is the screen. Errors are placed on the fields it renders; every other refusal goes in
// General, because the shared validator knows more rules than this page has inputs.
type QuickRunView struct {
	Action   string
	BackTo   string
	FullForm string
	Project  ProjectOption
	Input    quickRunInput

	Suggestions []string
	Runtimes    []RuntimeOption

	TakesInventory bool
	Inventories    []InventoryOption
	GitCredentials []CredentialOption
	// GitCredentialGone says the selected clone credential is not among those offered.
	GitCredentialGone bool
	Bindings          []BindingField

	EntrypointErr    string
	RuntimeErr       string
	InventoryErr     string
	GitCredentialErr string
	General          []string

	// Job links the definition a refusal or a failed launch is about, when the caller may see it.
	Job struct{ ID, Name string }

	Notice     string
	NoticeKind string
}

// PathLabel names what an entrypoint is relative to.
func (v QuickRunView) PathLabel() string {
	if v.Project.Path == "" {
		return "the repository root"
	}
	return v.Project.Path
}

// quickRunForm serves the screen, and the fragment the runtime picker refetches.
func (s *Server) quickRunForm(w http.ResponseWriter, r *http.Request) {
	scope := s.scope(r)
	p, err := s.Defs.GetProjectByName(r.Context(), s.DefaultNamespace, r.PathValue("name"), scope)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	lib, err := s.pickers(r.Context(), scope)
	if err != nil {
		s.fail(w, r, err)
		return
	}

	q := r.URL.Query()
	in := quickRunInputFrom(q)
	in.Entrypoint = firstNonEmpty(in.Entrypoint, p.Spec.DefaultEntrypoint)

	// A first render and not the picker's refetch, which always sends the runtime it changed to. The
	// job this press would reuse decides first, because a screen preselecting something else would only
	// lead to the refusal for a job that differs.
	fromJob := false
	if !q.Has("runtimeRef") {
		fromJob = s.fillFromReusableJob(r, p, &in)
		if !fromJob {
			in.RuntimeRef = s.defaultQuickRunRuntime(r, p, in.Entrypoint)
		}
	}
	// A repository registered with no credential is a public one, and that is its own statement: the
	// clone picker stays on "None" even with one git credential on offer, because attaching a Secret
	// nobody asked for to a clone is not what preselecting one candidate is for. Only an unsubmitted
	// picker takes the repository's value, so choosing "None" survives the runtime refetch.
	if !fromJob && !q.Has("gitCredentialRef") {
		in.GitCredentialRef = p.Spec.CredentialRef
	}

	v, err := s.quickRunView(r, p, lib, in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// Preselection is this render's business and only this render's: the POST reads what was submitted,
	// so "exactly one inventory" can never stand in for an inventory nobody chose. Skipped for a value
	// the request carried, including an empty one, because clearing a picker is a choice.
	if !fromJob {
		if v.TakesInventory && !q.Has("inventoryRef") && len(v.Inventories) == 1 {
			v.Input.InventoryRef = v.Inventories[0].Name
		}
		for i := range v.Bindings {
			b := &v.Bindings[i]
			if !q.Has("credential."+b.Contribution) && len(b.Choices) == 1 {
				b.CredentialRef = b.Choices[0].Name
			}
		}
	}

	if r.Header.Get("HX-Request") != "" {
		s.render(w, r, NextQuickRunRuntimeFields(v))
		return
	}
	s.render(w, r, NextQuickRunPage(s.nav(r, "Run from "+p.Name, "repositories"), v))
}

// quickRun creates the job if it does not exist yet, and launches it.
func (s *Server) quickRun(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, fmt.Errorf("parse form: %w", err))
		return
	}
	scope := s.scope(r)
	// The scoped read comes first and is the authorisation: a repository of another organisation reads
	// as not-found, the same answer a repository that does not exist gets.
	p, err := s.Defs.GetProjectByName(r.Context(), s.DefaultNamespace, r.PathValue("name"), scope)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	lib, err := s.pickers(r.Context(), scope)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	in := quickRunInputFrom(r.PostForm)
	v, err := s.quickRunView(r, p, lib, in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// Refused here and not by model.Validate, which accepts a git source with no entrypoint: the job
	// form has a command field for that case and this screen does not — and the name is derived from it.
	if in.Entrypoint == "" {
		v.EntrypointErr = "type the file to run. krow cannot look it up, because it never contacts the forge."
		s.renderQuickRun(w, r, p, v, http.StatusUnprocessableEntity)
		return
	}

	name := quickRunName(p.Name, in.Entrypoint)
	// Scoped: a job this caller cannot see must not be launched on their behalf. Its name still cannot
	// be taken, and checkNameFree says so below.
	existing, err := s.Defs.GetByName(r.Context(), s.DefaultNamespace, name, scope)
	switch {
	case err == nil:
		s.quickRunExisting(w, r, p, v, existing)
		return
	case !errors.Is(err, port.ErrNotFound):
		s.fail(w, r, err)
		return
	}

	f := DecodeForm(in.formValues(p, name), v.Action, true, s.runtimeOptions(), lib)
	f.Namespace = s.DefaultNamespace
	spec, verr := s.validate(r.Context(), f, "", scope)
	if verr == nil {
		verr = checkCloneHostKey(spec)
	}
	if verr != nil {
		v.applyErrors(verr, spec, name)
		s.renderQuickRun(w, r, p, v, http.StatusUnprocessableEntity)
		return
	}
	// The repository's organisation owns the job: the screen has no picker, and a job a repository's
	// own team cannot see would be the wrong answer. Through checkOwnership all the same, which is what
	// substitutes the default organisation and refuses an owner this caller may not assign.
	owner, verr := s.checkOwnership(r, p.Organisation)
	if verr != nil {
		v.applyErrors(verr, spec, name)
		s.renderQuickRun(w, r, p, v, http.StatusUnprocessableEntity)
		return
	}

	d := model.Definition{Spec: spec}
	d.Name, d.Namespace, d.Organisation = name, s.DefaultNamespace, owner
	created, err := s.storeNewDefinition(r.Context(), d)
	if err != nil {
		s.quickRunStoreFailed(w, r, p, v, name, err)
		return
	}
	s.applyAfterSave(r, created)
	s.quickRunLaunch(w, r, p, v, created)
}

// quickRunStoreFailed handles a create that lost, which on this screen is usually a double click.
//
// Both presses find no row and both validate, and the unique index stops the second. Read once more, so
// the slower press joins the job the faster one made rather than reporting a failure about a job that
// now exists. One read and not a loop: there is no retry in this product.
func (s *Server) quickRunStoreFailed(w http.ResponseWriter, r *http.Request, p model.Project, v QuickRunView, name string, err error) {
	if existing, gerr := s.Defs.GetByName(r.Context(), s.DefaultNamespace, name, s.scope(r)); gerr == nil {
		s.quickRunExisting(w, r, p, v, existing)
		return
	}
	s.Logger.Error("quick run could not save the job", "repository", p.Name, "job", name, "err", err)
	v.Notice, v.NoticeKind = "The job was not saved, so nothing was launched: "+err.Error(), "error"
	s.renderQuickRun(w, r, p, v, http.StatusInternalServerError)
}

// quickRunExisting decides what to do about a job already holding the derived name.
//
// The reuse rule is narrow, because launching is the most consequential thing this product does and the
// person pressing Run has only seen this screen:
//
//   - **A job this instance may not edit is never reused**, however exactly it matches. It belongs to whoever
//     declares it, and a name is not evidence this screen made it.
//   - **A job doing something else is a collision**, named as one.
//   - **A job the screen would launch differently is refused too**, and this is what keeps "Run" honest.
//     Same repository and entrypoint with another inventory selected would otherwise run against the
//     fleet the job names while the screen says a different one, and report success.
func (s *Server) quickRunExisting(w http.ResponseWriter, r *http.Request, p model.Project, v QuickRunView, d model.Definition) {
	refuse := func(message string) {
		v.General = append(v.General, message)
		v.Job.ID, v.Job.Name = d.UID, d.Name
		s.renderQuickRun(w, r, p, v, http.StatusUnprocessableEntity)
	}
	g := d.Spec.Code.Git
	if d.Spec.Code.Kind != model.CodeSourceGit || g == nil || g.ProjectRef != p.Name || g.Entrypoint != v.Input.Entrypoint {
		refuse(fmt.Sprintf("The name this screen derives, %s, is taken by a job that does not run %s from %s. "+
			"Nothing was launched. Use the full job form to give this one its own name.",
			d.Name, v.Input.Entrypoint, p.Name))
		return
	}
	if diffs := quickRunDifferences(d, p, v.Input); len(diffs) > 0 {
		refuse(fmt.Sprintf("Job %s already runs %s from %s, and running it would not do what this screen says: "+
			"%s. Nothing was launched. Change this screen to match, or open the job and save it with the new values.",
			d.Name, v.Input.Entrypoint, p.Name, strings.Join(diffs, "; ")))
		return
	}
	s.quickRunLaunch(w, r, p, v, d)
}

// quickRunDifferences lists how a reusable job differs from what the screen asks for and shows.
//
// The URL and the revision are in it because a definition copies them at save time: a repository
// corrected since then leaves the job cloning the old address under a page displaying the new one.
func quickRunDifferences(d model.Definition, p model.Project, in quickRunInput) []string {
	var out []string
	differs := func(what, job, screen string) {
		if job != screen {
			out = append(out, fmt.Sprintf("the job has %s %s and this screen %s", what, orNone(job), orNone(screen)))
		}
	}
	g := d.Spec.Code.Git
	differs("clone URL", g.URL, p.Spec.URL)
	differs("revision", g.Revision, p.Spec.DefaultRevision)
	differs("path", g.Path, p.Spec.DefaultPath)
	differs("clone credential", g.CredentialRef, in.GitCredentialRef)
	differs("runtime", d.Spec.Runtime.Ref, in.RuntimeRef)
	differs("inventory", d.Spec.InventoryRef, in.InventoryRef)

	bound := map[string]string{}
	for _, b := range d.Spec.Credentials {
		bound[b.Contribution] = b.CredentialRef
	}
	asked := map[string]string{}
	for contribution, credential := range in.Bindings {
		if credential != "" {
			asked[contribution] = credential
		}
	}
	names := slices.Collect(maps.Keys(bound))
	for contribution := range asked {
		if _, ok := bound[contribution]; !ok {
			names = append(names, contribution)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		differs("credential "+name, bound[name], asked[name])
	}
	return out
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// quickRunLaunch launches and goes where a launch goes.
//
// A job that declares a required parameter can only be one somebody edited after this screen made it:
// this screen declares none. Its launch form asks, rather than this press failing or running it without.
func (s *Server) quickRunLaunch(w http.ResponseWriter, r *http.Request, p model.Project, v QuickRunView, d model.Definition) {
	l := NewLaunchView(d, s.contributionsOf(d))
	values, ok := l.LaunchValues(url.Values{})
	if !ok {
		http.Redirect(w, r, jobURL(d.Name, "launch"), http.StatusSeeOther)
		return
	}
	// No option overrides, so every option keeps the value frozen in the definition, and no run id for
	// the reason launch gives: two deliberate presses are two runs.
	launched, err := s.Applier.Launch(r.Context(), d, port.LaunchRequest{
		Parameters: port.ParameterValues(values), LaunchedBy: launchedBy(r),
	})
	if err != nil {
		s.Logger.Error("launch job", "definition", d.UID, "err", err)
		// The row stays: it is a valid job with nothing wrong with it, and the next press reuses it.
		v.Notice, v.NoticeKind = "Job "+d.Name+" is saved. "+s.launchRefusal(err), "error"
		v.Job.ID, v.Job.Name = d.UID, d.Name
		s.renderQuickRun(w, r, p, v, http.StatusServiceUnavailable)
		return
	}
	s.Logger.Info("launched job from a repository",
		"definition", d.UID, "repository", p.Name, "namespace", launched.Namespace, "job", launched.JobName)
	s.redirectAfterLaunch(w, r, d.Name, launched.JobName)
}

func (s *Server) renderQuickRun(w http.ResponseWriter, r *http.Request, p model.Project, v QuickRunView, status int) {
	s.renderStatus(w, r, status, NextQuickRunPage(s.nav(r, "Run from "+p.Name, "repositories"), v))
}

// quickRunView builds the screen for one input. It preselects nothing: see quickRunForm.
func (s *Server) quickRunView(r *http.Request, p model.Project, lib LibraryOptions, in quickRunInput) (QuickRunView, error) {
	option, ok := lib.Project(p.Name)
	if !ok {
		// The row was read a moment ago within the same scope, so the list and the read disagree.
		return QuickRunView{}, fmt.Errorf("repository %s is not in the library the pickers loaded: %w", p.Name, port.ErrNotFound)
	}
	inventories, err := s.inventoryOptions(r)
	if err != nil {
		// A page, not an empty picker: "no inventory" and "could not read them" need different actions.
		return QuickRunView{}, err
	}
	runtimes := s.runtimeOptions()
	in.RuntimeRef = firstNonEmpty(in.RuntimeRef, firstRuntime(runtimes))

	f := s.withContributions(Form{
		RuntimeKind: string(model.RuntimeCatalog), RuntimeRef: in.RuntimeRef,
		Library: lib, BindingValues: in.Bindings,
	})
	rt, known := s.Catalog.Get(in.RuntimeRef)

	v := QuickRunView{
		Action:         "/repositories/" + p.Name + "/run",
		BackTo:         "/repositories/" + p.UID,
		FullForm:       "/jobs/new?project=" + url.QueryEscape(p.Name),
		Project:        option,
		Input:          in,
		Suggestions:    s.quickRunSuggestions(r, p),
		Runtimes:       runtimes,
		TakesInventory: known && rt.Spec.SupportsInventory(),
		Inventories:    inventories,
		GitCredentials: lib.GitCredentials(),
		Bindings:       f.Credentials,
	}
	if ref := in.GitCredentialRef; ref != "" {
		v.GitCredentialGone = !slices.ContainsFunc(v.GitCredentials, func(c CredentialOption) bool { return c.Name == ref })
	}
	return v, nil
}

func firstRuntime(runtimes []RuntimeOption) string {
	for _, rt := range runtimes {
		if !rt.Deprecated {
			return rt.Name
		}
	}
	if len(runtimes) > 0 {
		return runtimes[0].Name
	}
	return ""
}

// applyErrors puts each refusal on the input that can fix it, and in General when there is none.
//
// spec is what validate returned, which it does on failure too: a binding's error is positional over the
// spec's list, and only the spec can say which contribution position i is.
func (v *QuickRunView) applyErrors(verr *model.ValidationError, spec model.DefinitionSpec, name string) {
	bindingAt := map[string]string{}
	for i, b := range spec.Credentials {
		bindingAt[fmt.Sprintf("credentials[%d].credentialRef", i)] = b.Contribution
	}
	for _, e := range verr.Errors {
		switch {
		case e.Field == "code.git.entrypoint":
			v.EntrypointErr = e.Message
		case e.Field == "runtime.ref":
			v.RuntimeErr = e.Message
		case e.Field == "inventoryRef" && v.TakesInventory:
			v.InventoryErr = e.Message
		case e.Field == "code.git.credentialRef":
			v.GitCredentialErr = e.Message
		case e.Field == "code.git.revision":
			// The model's sentence tells the author to pin a commit or set a field, and this screen has
			// neither: the revision is the repository's. So the fix is named where it can be made.
			v.General = append(v.General, fmt.Sprintf("Repository %s cannot be run as registered: %s. Nothing "+
				"was created. Edit the repository to say which revision to run, or use the full job form.",
				v.Project.Name, e.Message))
		case e.Field == "name":
			// checkNameFree's wording, about a field that does not exist here. This is also the answer
			// for a job in an organisation this caller cannot see: it says the name is taken and not by what.
			v.General = append(v.General, fmt.Sprintf("The name this screen derives, %s, is already taken. "+
				"Nothing was created. Use the full job form to give this job another name.", name))
		case bindingAt[e.Field] != "" && v.setBindingErr(bindingAt[e.Field], e.Message):
		default:
			v.General = append(v.General, e.Message)
		}
	}
}

func (v *QuickRunView) setBindingErr(contribution, message string) bool {
	for i := range v.Bindings {
		if v.Bindings[i].Contribution == contribution {
			v.Bindings[i].Err = message
			return true
		}
	}
	return false
}

// checkCloneHostKey refuses an ssh clone with no host key before anything is stored.
//
// The emitter refuses it too, and that is the rule. But the emitter runs at apply, after the row exists,
// so without this a press would save a job and then fail to launch it. The repository form cannot produce
// this state; a repository declared by a CR, or registered before the rule, can.
func checkCloneHostKey(spec model.DefinitionSpec) *model.ValidationError {
	g := spec.Code.Git
	if g == nil {
		return nil
	}
	host := model.CloneHost(g.URL)
	if host == "" || g.KnownHosts != "" {
		return nil
	}
	return &model.ValidationError{Errors: []model.FieldError{{
		Field: "code.git.knownHosts",
		Message: fmt.Sprintf("repository %s clones from %s over ssh and carries no host key, so the clone would "+
			"fail verification. Nothing was created. Open the repository and press Scan hosts.", g.ProjectRef, host),
	}}}
}

// quickRunName derives the job's name from the repository and the entrypoint.
//
// Deterministic, because that is what makes a second press find the first press's job, with no record
// of the pair kept anywhere but the name. A name over budget keeps what it can and ends in a hash of the
// exact pair, so two long entrypoints sharing a prefix do not collapse onto one job. Two entrypoints
// spelled differently can still flatten to one slug, a/b.yml and a-b.yml; that is what the collision
// refusal in quickRunExisting is for, rather than a hash on every readable name.
func quickRunName(repository, entrypoint string) string {
	name := quickRunSlug(repository + "-" + entrypoint)
	if len(name) <= model.MaxDefinitionNameLength {
		return name
	}
	sum := sha256.Sum256([]byte(repository + "\x00" + entrypoint))
	suffix := hex.EncodeToString(sum[:4])
	keep := strings.TrimRight(name[:model.MaxDefinitionNameLength-len(suffix)-1], "-")
	return keep + "-" + suffix
}

var quickRunUnsafe = regexp.MustCompile(`[^a-z0-9]+`)

func quickRunSlug(s string) string {
	return strings.Trim(quickRunUnsafe.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

// quickRunSuggestions is the datalist: the repository's default and what its visible jobs already run.
//
// store.List and not Get per job: this finds candidates and acts on nothing, and the entrypoint, the
// path and the repository are main-row columns. Best effort, since a suggestion is a convenience and the
// input takes any path. A job with another working directory is left out, because this screen always
// runs from the repository's default path and its entrypoint would name a file that is not there.
func (s *Server) quickRunSuggestions(r *http.Request, p model.Project) []string {
	var out []string
	if p.Spec.DefaultEntrypoint != "" {
		out = append(out, p.Spec.DefaultEntrypoint)
	}
	defs, err := s.Defs.List(r.Context(), s.DefaultNamespace, s.scope(r))
	if err != nil {
		s.Logger.Warn("list jobs for entrypoint suggestions", "repository", p.Name, "err", err)
		return out
	}
	for _, d := range defs {
		g := d.Spec.Code.Git
		if g == nil || g.ProjectRef != p.Name || g.Entrypoint == "" || g.Path != p.Spec.DefaultPath {
			continue
		}
		if !slices.Contains(out, g.Entrypoint) {
			out = append(out, g.Entrypoint)
		}
	}
	return out
}

// fillFromReusableJob opens the screen on the job a press would reuse, when there is one.
func (s *Server) fillFromReusableJob(r *http.Request, p model.Project, in *quickRunInput) bool {
	if in.Entrypoint == "" {
		return false
	}
	d, err := s.Defs.GetByName(r.Context(), s.DefaultNamespace, quickRunName(p.Name, in.Entrypoint), s.scope(r))
	if err != nil {
		return false
	}
	g := d.Spec.Code.Git
	if g == nil || g.ProjectRef != p.Name || g.Entrypoint != in.Entrypoint ||
		d.Spec.Runtime.Kind != model.RuntimeCatalog {
		return false
	}
	in.RuntimeRef, in.InventoryRef, in.GitCredentialRef = d.Spec.Runtime.Ref, d.Spec.InventoryRef, g.CredentialRef
	in.Bindings = map[string]string{}
	for _, b := range d.Spec.Credentials {
		in.Bindings[b.Contribution] = b.CredentialRef
	}
	return true
}

// defaultQuickRunRuntime picks the runtime the screen opens on: what this repository's jobs already use
// for this entrypoint or at all, then what the entrypoint's extension says, then the first on offer.
//
// By the descriptor's own fileExtension and never by a runtime's name, so adding a runtime stays a YAML
// file. The last match wins because the catalog lists by name, which puts the newest version last.
func (s *Server) defaultQuickRunRuntime(r *http.Request, p model.Project, entrypoint string) string {
	defs, err := s.Defs.List(r.Context(), s.DefaultNamespace, s.scope(r))
	if err != nil {
		s.Logger.Warn("list jobs for the default runtime", "repository", p.Name, "err", err)
	}
	used := ""
	for _, d := range defs {
		g := d.Spec.Code.Git
		if g == nil || g.ProjectRef != p.Name || d.Spec.Runtime.Kind != model.RuntimeCatalog {
			continue
		}
		if g.Entrypoint == entrypoint {
			used = d.Spec.Runtime.Ref
			break
		}
		used = firstNonEmpty(used, d.Spec.Runtime.Ref)
	}
	if _, known := s.Catalog.Get(used); known {
		return used
	}

	// A playbook is as often .yaml as .yml, and a descriptor has one extension to declare.
	ext := strings.ToLower(path.Ext(entrypoint))
	if ext == ".yaml" {
		ext = ".yml"
	}
	match := ""
	for _, rt := range s.Catalog.List() {
		if ext != "" && rt.Spec.FileExtension == ext && !rt.Metadata.Deprecated {
			match = rt.Metadata.Name
		}
	}
	return firstNonEmpty(match, firstRuntime(s.runtimeOptions()))
}
