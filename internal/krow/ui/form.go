package ui

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"krow/internal/krow/cronspec"
	"krow/internal/krow/model"
)

// Form is the create/edit screen's state.
//
// It holds strings, not a model.DefinitionSpec, and that is deliberate: when a save
// is rejected the user must get their own text back, including the parts that failed
// to parse. A form that round-trips through the typed model loses "1 GB" and shows
// an empty field, and the user cannot see what was wrong with what they wrote.
//
// The namespace is not on it. The person authoring a job is a developer, not an
// operator: they should not have to know what a namespace is, let alone pick the
// right one. It is set once by whoever deploys krow (--jobs-namespace) and stamped on
// every definition. That is also the only value krow's RBAC permits, so offering a
// choice would mostly offer a way to get a permission error.
//
// The Advanced section at the bottom is the same idea applied to the rest: a job needs
// a name, some code, a runtime and maybe a schedule. Resource limits, retries,
// deadlines, the ServiceAccount and the egress policy all have defaults that are right
// for a batch job, and they stay folded in a <details> until someone opens it — which
// AdvancedOpen forces when one of those fields is what a save was refused over.
type Form struct {
	// Action is the POST target; IsNew switches the copy and the submit label.
	Action string
	IsNew  bool
	// Generation is echoed back in a hidden field so a concurrent edit is detected
	// rather than silently overwriting whatever the other editor saved.
	Generation int64

	Name string
	// Namespace is carried so the handler can stamp it, and is deliberately NOT a
	// form field: see the comment on Form.
	Namespace   string
	DisplayName string
	// Labels is what the author typed for the template's labels, comma- or space-separated; stored
	// normalised on the envelope (model.ObjectMeta.Tags), never in the spec.
	Labels      string
	Description string

	// ① what runs
	CodeKind        string
	SnippetFilename string
	SnippetContent  string
	// GitProjectRef and GitCredentialRef are the two library pickers. There is no field
	// for a Secret name: it is resolved from the credential by LibraryResolver, which is
	// the only writer of it. See resolve.go.
	GitProjectRef    string
	GitCredentialRef string
	// GitProjectWas is the repository the panel was rendered with, echoed back in a hidden
	// input. It is how both readers of this form tell "the author changed the repository" from
	// "the panel was re-rendered for some other reason".
	//
	// The fragment needs it so a re-render does not undo an edit. The save path needs it for the
	// case with no JavaScript, where changing the picker re-renders nothing: the revision in the
	// body then still belongs to the *previous* repository, and pinning a job to a commit the new
	// URL has never contained is a clone that fails with "reference is not a tree" and nothing on
	// screen explaining why.
	GitProjectWas string
	// GitURL is display only. It is shown so the author can see what the job will clone, and
	// it is **not** decoded from a submission: the clone URL comes from the library row named
	// by GitProjectRef, resolved server-side by LibraryResolver.
	//
	// Same mechanism as SecretName, and for the same reason. A free-text URL beside a picker
	// let a job clone something the library did not describe — and a form that asks you to
	// confirm a value you have just chosen from a list is a form offering you the chance to
	// make the two disagree.
	GitURL string
	// Organisation is the owner, and Organisations are the choices offered.
	//
	// Not part of DefinitionSpec: ownership decides who may see a definition, not what it does, so it
	// must not enter the spec hash and re-emit manifests when somebody moves a job between teams.
	Organisation string
	// Organisations is empty when there is nothing to choose between — authentication off, or no
	// organisations — and the form then renders no picker rather than an empty select.
	Organisations []OrganisationChoice
	// CanAssign is false for a non-admin editing something they may not move. The current owner is
	// then shown as text and carried in a hidden input, so opening and saving cannot silently
	// change it.
	CanAssign bool

	// MaxActiveDeadline is the instance ceiling, for the timeout hint. Zero means none.
	MaxActiveDeadline int64

	// GitRevision is the pinned commit, and the one git field the form may still submit.
	//
	// It is filled in from the forge — the library says which branch, krow asks what that
	// points at — and asked for only when there is no forge to ask or the ask failed. The
	// branch itself is not a form field at all: it belongs to the repository in the library,
	// and a per-job copy of it would be a second, softer statement of what the job runs.
	GitRevision string
	// GitPin is the panel's choice: "follow" the repository's revision, or "pin" the commit in
	// GitRevision. See gitPinned for a body that carries neither.
	GitPin        string
	GitPath       string
	GitEntrypoint string
	GitDepth      string
	Command       string
	Args          string

	// ② what executes it
	RuntimeKind    string
	RuntimeRef     string
	CustomImage    string
	RuntimeOptions []RuntimeOption
	Requirements   string
	CacheClaim     string
	// InventoryRef is the name of the library inventory this runs against, meaningful only on a
	// runtime that declares an inventory contribution; checkInventory refuses it elsewhere, with the
	// catalog in hand.
	//
	// A name and not a file since 2026-08-10. The host list moved to an object of its own, so that
	// it can be scanned for host keys and corrected in one place rather than pasted into every
	// definition that runs against the same fleet. See model.Inventory.
	InventoryRef string
	// Inventories is the picker's option list, with each one's host key coverage in the label.
	// Built by Server.inventoryOptions, which is where the counting happens.
	Inventories []InventoryOption

	// OptionValues and BindingValues are what was submitted for the selected runtime's
	// contributions, keyed by contribution name.
	//
	// Keyed rather than positional, unlike every repeatable row on this form. The set is fixed by
	// the runtime rather than grown by the author, so there is no row to shift — which is also what
	// makes a checkbox safe here: an absent key is unambiguously "off", where in a positional table
	// it would slide every later row's values into the wrong row.
	OptionValues  map[string]string
	BindingValues map[string]string

	// Options and Credentials are the *rendered* shape of the same thing: the controls the selected
	// runtime declares, with their labels, types and pickers filled in from the catalog and the
	// library.
	//
	// Separate from the two maps above because DecodeForm cannot see the catalog and must not
	// pretend to. The handler fills these before rendering; the save path reads only the maps.
	Options     []OptionField
	Credentials []BindingField

	// SnippetExample and InventoryExample are what the selected runtime says a starting point looks
	// like. Rendered into a <template> beside each field; the button that inserts one is unhidden by
	// editor.js and therefore absent with JavaScript off — a visible control that does nothing is
	// exactly the bug the old (i) dot was.
	//
	// Empty for a runtime that declares none, which is fine and is what most will have.
	SnippetExample   string
	InventoryExample string

	// Library is what the pickers offer. Carried on the form rather than looked up by
	// the template so a rejected submission re-renders with the same options it was
	// submitted with.
	Library LibraryOptions

	// ③ inputs
	Params []ParamRow
	// AnsibleVars are the hidden parameters: fixed extra-vars, never asked at launch.
	AnsibleVars []EnvRow
	Envs        []EnvRow
	Secrets     []SecretRow

	// where it runs (form_placement.go)
	Selectors   []SelectorRow
	Tolerations []TolerationRow
	Affinities  []AffinityRow

	// ④ when
	ScheduleMode      string
	Cron              string
	TimeZone          string
	ConcurrencyPolicy string
	StartingDeadline  string
	// SchedulePreview is the next few run times, rendered in the schedule's own zone.
	// Decoration: nothing triggers on it.
	SchedulePreview []string
	ScheduleGap     string
	// Suspend is spec.Suspend, meaningful only with a schedule. It has to be on the form because Spec()
	// builds a whole new spec on every save: a template's suggested schedule could not be created
	// suspended without it, and an edit could not avoid resuming one.
	Suspend bool

	// ⑤ limits and identity — the collapsed Advanced section at the bottom
	BackoffLimit   string
	ActiveDeadline string
	TTL            string
	CPURequest     string
	CPULimit       string
	MemoryRequest  string
	MemoryLimit    string
	ServiceAccount string
	EgressMode     string
	// NetworkPolicies says a NetworkPolicy will be emitted for *this* job. Off is the default, and the
	// egress control then records a choice that enforces nothing — which the form has to say before the
	// field is filled in, not after the job has run. See emit.Builder.NetworkPolicies.
	//
	// The instance flag, --job-network-policies.
	NetworkPolicies bool
	// NotifyWhen and NotifyTarget are the notification policy. No URL: a webhook URL is a
	// credential and lives in the instance's environment, so the form offers configured target
	// *names*. See internal/krow/model/notify.go.
	NotifyWhen   string
	NotifyTarget string
	// NotifyTargets and NotifyWhens are the offered sets, populated by the handler from the
	// instance's configuration and the model's closed enum. Read-only for the template.
	NotifyTargets []string
	NotifyWhens   []model.NotifyWhen
	AllowCIDRs    string

	// The forge trigger. Both lists are one-per-line textareas rather than repeatable rows or a
	// bank of checkboxes, following the dependency requirements above: the values are short, the
	// count is open-ended, and a row control that a browser can omit is the bug class documented at
	// DecodeForm. A typo'd event name is caught by model validation with the valid names in the
	// message, which is what makes the free-text spelling safe here.
	TriggerEvents string
	TriggerRefs   string
	// TriggerActions is the same shape for the same reason. The action vocabulary is per event and
	// open, so there is no closed list to offer the way the event names are offered — the hint names
	// the values that matter instead.
	TriggerActions string
	// TriggerFollowRef runs the commit a delivery carried instead of the pinned revision.
	TriggerFollowRef bool
	// TriggerEventNames is the closed set, offered as a datalist so the common names can be picked
	// without the field becoming a select that cannot express a pattern.
	TriggerEventNames []string
	// Hooks is what to paste into each forge, shown on the form so the two halves of setting a
	// trigger up are in one place. Empty when this instance has no webhook secret configured, in
	// which case the section says the hook is unreachable rather than offering a URL that refuses
	// everything.
	//
	// One entry per engine rather than one URL, because the path and the secret both differ: the
	// secret is derived per definition *and* per engine, so pasting GitHub's value into GitLab is a
	// hook that fails 401 with nothing on any screen explaining it.
	Hooks []FormHook

	// HookName is the name the hook block is derived from, and it is set only by a handler that has
	// read the row — never by DecodeForm.
	//
	// A second field rather than reusing Name, because the failure it prevents is fail-open: the
	// secrets are the whole authorisation for the unscoped webhook routes, so a handler that forgets
	// to pin the identity must render *no* hooks rather than another job's. Empty means the block is
	// not shown, which is also the correct answer for a job that does not exist yet.
	HookName string

	// Errors is nil on a fresh form and populated on a rejected save.
	Errors *model.ValidationError
	// Notice is a whole-form message: a conflict, a cluster problem, an explanation.
	Notice     string
	NoticeKind string
}

// FormHook is one forge's inbound endpoint for this definition: what to paste, and where.
//
// The secret is derived rather than stored, so this struct is built on every render and there is no
// column anywhere holding it.
type FormHook struct {
	Engine string
	Label  string
	URL    string
	Secret string
}

// RuntimeOption is one entry of the runtime select.
type RuntimeOption struct {
	Name  string
	Label string
	Badge Badge
	// Language and Version drive the two-step picker: pick a language, then a
	// version, which is how a developer thinks about it — rather than scanning one
	// flat list of "python-3.12, node-22, ...".
	Language   string
	Version    string
	Manager    string
	Deprecated bool
	// SupportsInventory mirrors the descriptor's inventoryArgs, for the form to show the field
	// only where it means something.
	SupportsInventory bool
}

// OptionField is one runtime option, ready to render.
//
// These are the controls AWX puts on a job template and calls prompt-on-launch: --limit, --tags,
// --check. They are not parameters — a parameter is an input to the code, an option changes what the
// runtime does with it — and they are declared by the runtime rather than by the author, which is
// why this list is derived from the catalog on every render instead of being stored.
type OptionField struct {
	Name        string
	Label       string
	Description string
	// Type is a model.ParameterType. "bool" renders a checkbox, "choice" a select.
	Type    string
	Choices []string
	// PromptOnLaunch tells the author that this value can be changed for a single run. Worth saying
	// on the authoring screen: it is the difference between a setting and a default.
	PromptOnLaunch bool
	Value          string
	Err            string
}

// BindingField is one credential the runtime takes, ready to render.
//
// The picker is filtered to the credential type the runtime asked for, so a database password
// cannot be offered where an SSH identity is wanted — the same rule the repository picker follows.
// There is no path field and no key picker: where the material lands is the runtime's business, and
// that is the whole point of a binding.
type BindingField struct {
	Contribution   string
	Label          string
	Description    string
	CredentialType string
	Choices        []CredentialOption
	// RequiredKeys are the values the runtime cannot work without. Shown, because a credential
	// registered without one is refused here rather than at the first run — and the fix is on
	// another screen.
	RequiredKeys []string
	// MountDir is where the files will be, quoted so the author can see what the job will see. It
	// comes from the emitter, so the sentence cannot describe a path the manifest does not use.
	MountDir      string
	CredentialRef string
	Err           string
}

// bindingHint is the sentence behind the (i) of a credential picker.
//
// Built from the binding rather than written per runtime, because the two facts worth stating are the
// two the runtime supplies: where the files will be, and which values the credential has to carry. A
// hand-written sentence per runtime would be a second place that has to learn about every one of them.
func bindingHint(b BindingField) string {
	hint := "Projected as files at " + b.MountDir + ", mode 0400 — ssh refuses a key it can read " +
		"from the environment and refuses one that is group- or world-readable. " +
		"Only " + b.CredentialType + " credentials are offered."
	if len(b.RequiredKeys) > 0 {
		hint += " This runtime needs " + keysSentence(b.RequiredKeys) + "."
	}
	return hint
}

// keysSentence lists key names as prose, because "known_hosts and ssh-privatekey" reads and
// "[known_hosts ssh-privatekey]" does not.
func keysSentence(keys []string) string {
	switch len(keys) {
	case 0:
		return "no particular values"
	case 1:
		return keys[0]
	default:
		return strings.Join(keys[:len(keys)-1], ", ") + " and " + keys[len(keys)-1]
	}
}

// ParamRow is one declared parameter, as typed.
type ParamRow struct {
	Name     string
	Type     string
	Default  string
	Required string
	// Description is what the person launching the job reads. It used to double as the place to
	// list a choice's options — crammed in through a placeholder that said "for a choice:
	// comma-separated options" — so one field meant two things and the survey screen had to
	// re-split it. Options is now its own field.
	Description string
	// Options is the comma-separated choice list, meaningful only for type=choice.
	Options string
}

// EnvRow is one literal environment variable, as typed.
type EnvRow struct {
	Name  string
	Value string
}

// SecretRow is one secret reference, as picked.
//
// Two things are absent and both are load-bearing. There is no value field — the browser
// never sends krow a secret because there is nowhere to type one. And there is no Secret
// *name* field either: the row names a credential from the library, and the Secret behind
// it is resolved at save time by LibraryResolver. That is the difference between "the UI
// does not offer arbitrary Secrets" and "krow will not mount one".
type SecretRow struct {
	Name          string
	CredentialRef string
	Key           string
	Target        string
	Destination   string
	// Keys are the options for this row's key picker: the keys the chosen credential
	// declares. Recomputed on every render — and by the row fragment when the credential
	// changes — rather than submitted, because it is derived data.
	Keys []string
	// ResolvesTo is display only: the Secret the chosen credential resolves to, shown so the
	// author can see what will actually be mounted. Never submitted, never read from a
	// submission.
	//
	// Named for what it is rather than SecretName, and not only for clarity: the invariant
	// test in invariant_test.go enumerates every assignment to a field called SecretName, and
	// a view field sharing that name would sit in the results as noise — which is how a list
	// of things to check carefully becomes a list nobody reads.
	ResolvesTo string

	// CredentialErr, KeyErr and DestErr are this row's validation messages, placed next to
	// the input that caused them.
	//
	// They exist because a repeatable row cannot use the same trick a labelled field does.
	// Elsewhere the template asks the form for an error by field path; here the path depends
	// on the row's position among the rows that were actually filled in, which only the form
	// can work out. Without them a rejected save named the field in the summary
	// ("secretRefs[0].credentialRef") and showed the reason nowhere — which is precisely the
	// information the author needs, since the fix may be on another screen.
	CredentialErr string
	KeyErr        string
	DestErr       string
}

// Err returns the message for a field, or "" — the templates call it next to each
// input rather than dumping a list at the top of the page.
func (f Form) Err(field string) string { return f.Errors.For(field) }

// HasErr is the class switch for an input.
func (f Form) HasErr(field string) bool { return f.Errors.For(field) != "" }

// Title and Submit keep the copy in Go with the rest of the formatting.
func (f Form) Title() string {
	if f.IsNew {
		return "New template"
	}
	return "Edit " + f.Name
}

func (f Form) Submit() string {
	if f.IsNew {
		return "Create template"
	}
	return "Save changes"
}

// NewForm is the blank form: on-demand, deny-all egress, sane resources.
//
// The default is deliberately the *ponctuel* case — one job you launch when you want
// it — because that is what people reach for first, and because turning it into a
// schedule later is one radio button rather than a different screen.
func NewForm(namespace string, runtimes []RuntimeOption, lib LibraryOptions) Form {
	f := Form{
		Action:         "/jobs",
		IsNew:          true,
		Namespace:      namespace,
		CodeKind:       string(model.CodeSourceSnippet),
		RuntimeKind:    string(model.RuntimeCatalog),
		RuntimeOptions: runtimes,
		Library:        lib,
		ScheduleMode:   scheduleOnDemand,
		TimeZone:       "UTC",
		SnippetFilename: func() string {
			if len(runtimes) > 0 {
				return defaultFilename(runtimes[0].Name)
			}
			return "main.py"
		}(),
	}
	if len(runtimes) > 0 {
		f.RuntimeRef = runtimes[0].Name
	}
	// No seeded blank rows. There used to be one of each — a judgement about looking editable —
	// and what it looked like in practice was a broken table: unlabelled inputs under stretched
	// column headings, plus a Remove control for a row nobody had asked for. The Add buttons are
	// the affordance now, and the empty tables hide themselves.

	var spec model.DefinitionSpec
	spec.Defaults()
	f.applyDefaults(spec)
	return f
}

// FromProject is the blank form with a repository already chosen.
//
// It backs the "Create a job from this repository" button on the Repositories screen, which is
// the shortest path the product has from "I registered a repo" to "I have a job": the
// clone URL, the paths and the credential are already the right ones, and what is left is
// a name and a runtime.
func FromProject(namespace string, runtimes []RuntimeOption, lib LibraryOptions, project string) Form {
	f := NewForm(namespace, runtimes, lib)
	p, ok := lib.Project(project)
	if !ok {
		return f
	}
	f.CodeKind = string(model.CodeSourceGit)
	f.applyProject(p)
	if p.Entrypoint != "" {
		f.Name = ""
	}
	return f
}

// preselectRuntime picks a catalog runtime the link named, and the snippet filename that goes
// with it.
//
// Only a name the picker offers is taken: an unknown or deprecated name leaves the form's own
// default rather than pre-filling a value the save would refuse. The link was the Runtimes
// screen's "Use this", which pointed at ?runtime= for as long as nothing read it, so the button
// opened a form defaulting to whichever runtime sorted first.
func (f *Form) preselectRuntime(name string) {
	if name == "" {
		return
	}
	for _, rt := range f.RuntimeOptions {
		if rt.Name != name {
			continue
		}
		f.RuntimeKind = string(model.RuntimeCatalog)
		f.RuntimeRef = name
		if f.CodeKind == string(model.CodeSourceSnippet) {
			f.SnippetFilename = defaultFilename(name)
		}
		return
	}
}

// applyProject fills the git panel from a repository the author has just picked.
//
// The URL is display only from here on — the save path reads it from the library again — but it
// is still filled in, because what a job clones is the most consequential thing on this form and
// it has to be on the screen rather than implied by a name in a dropdown.
//
// The revision is *cleared* unless the library already names a commit, and that is the important
// line. ProjectSpec.DefaultRevision may be a branch, and model.Validate refuses a branch in a
// spec — so copying "main" into the revision field would pre-fill the form with a value the save
// is guaranteed to reject. Empty means "not pinned yet", which is what asks the forge (or the
// author) for a commit. Clearing rather than keeping the old value also matters: switching a job
// to another repository must not leave the previous repository's commit behind, which would be a
// job cloning a URL at a SHA that URL has never contained.
//
// Path and entrypoint keep the old rule — a blank default leaves whatever is in the form — since
// those are per-job details the library only suggests.
func (f *Form) applyProject(p ProjectOption) {
	f.GitProjectRef = p.Name
	f.GitURL = p.URL
	f.GitRevision = ""
	if model.IsCommitSHA(p.Revision) {
		f.GitRevision = p.Revision
	}
	if p.Path != "" {
		f.GitPath = p.Path
	}
	if p.Entrypoint != "" {
		f.GitEntrypoint = p.Entrypoint
	}
	f.GitCredentialRef = p.CredentialRef
}

// LibraryRevision is the branch, tag or commit the chosen repository declares.
//
// A method rather than a field so there is nowhere for it to go stale: it is read from the
// picker's own options at render time, and every path that renders the panel has loaded those
// already. It is what the panel shows as "the library says", and what the save path asks the
// forge about — never something a submission can set.
func (f Form) LibraryRevision() string {
	p, ok := f.Library.Project(f.GitProjectRef)
	if !ok {
		return ""
	}
	return p.Revision
}

// The two values of the panel's gitPin radio.
const (
	gitFollow = "follow"
	gitPin    = "pin"
)

// gitPinned reads the follow-or-pin radio.
//
// A body carrying neither value — a form rendered before v0.3.2, a test, a client posting by hand —
// keeps the rule it was written under: a typed revision is the one that runs. Read the other way
// round, an omission would silently replace a revision somebody chose with the repository's.
func (f Form) gitPinned() bool {
	switch f.GitPin {
	case gitPin:
		return true
	case gitFollow:
		return false
	}
	return f.GitRevision != ""
}

// GitFollows reports what the panel shows selected. A new template follows.
func (f Form) GitFollows() bool {
	if f.GitPin == "" {
		return f.GitRevision == "" || !model.IsCommitSHA(f.GitRevision)
	}
	return f.GitPin == gitFollow
}

// GitPinnedRevision is what the commit box shows: the template's own commit, never the branch a
// following template copied from its repository.
func (f Form) GitPinnedRevision() string {
	if model.IsCommitSHA(f.GitRevision) {
		return f.GitRevision
	}
	return ""
}

const (
	scheduleOnDemand = "on-demand"
	scheduleCron     = "cron"

	// defaultServiceAccount is the account the chart creates in the jobs namespace. Named here
	// because the authoring form no longer offers the field, so this is the value every new
	// definition gets and it has to be findable from the form rather than only from the validator.
	defaultServiceAccount = "krow-job-default"
)

func blankParam() ParamRow {
	return ParamRow{Type: string(model.ParameterTypeString), Required: "0"}
}

func blankSecret() SecretRow {
	return SecretRow{Target: string(model.SecretTargetEnv)}
}

func (f *Form) applyDefaults(spec model.DefinitionSpec) {
	f.ServiceAccount = spec.ServiceAccountName
	f.EgressMode = string(spec.Network.EgressMode)
	f.NotifyWhen = string(spec.Notify.When)
	f.NotifyTarget = spec.Notify.Target
	f.CPURequest = spec.Resources.CPURequest
	f.CPULimit = spec.Resources.CPULimit
	f.MemoryRequest = spec.Resources.MemoryRequest
	f.MemoryLimit = spec.Resources.MemoryLimit
	if spec.Execution.BackoffLimit != nil {
		f.BackoffLimit = strconv.Itoa(int(*spec.Execution.BackoffLimit))
	}
	if spec.Execution.TTLSecondsAfterFinished != nil {
		f.TTL = strconv.Itoa(int(*spec.Execution.TTLSecondsAfterFinished))
	}
}

// FormOf renders an existing definition back into the form, for editing.
func FormOf(d model.Definition, runtimes []RuntimeOption, lib LibraryOptions) Form {
	sp := d.Spec
	f := Form{
		Action:         jobURL(d.Name),
		IsNew:          false,
		Generation:     d.Generation,
		Organisation:   d.Organisation,
		Name:           d.Name,
		Namespace:      d.Namespace,
		Labels:         strings.Join(d.Tags, ", "),
		DisplayName:    sp.DisplayName,
		Description:    sp.Description,
		CodeKind:       string(sp.Code.Kind),
		RuntimeKind:    string(sp.Runtime.Kind),
		RuntimeRef:     sp.Runtime.Ref,
		CustomImage:    sp.Runtime.Image,
		RuntimeOptions: runtimes,
		Library:        lib,
		Command:        strings.Join(sp.Command, "\n"),
		Args:           strings.Join(sp.Args, "\n"),
		Requirements:   strings.Join(sp.Dependencies.Requirements, "\n"),
		CacheClaim:     sp.Dependencies.CacheClaim,
		InventoryRef:   sp.InventoryRef,
		ScheduleMode:   scheduleOnDemand,
		TimeZone:       "UTC",
		ServiceAccount: sp.ServiceAccountName,
		EgressMode:     string(sp.Network.EgressMode),
		NotifyWhen:     string(sp.Notify.When),
		NotifyTarget:   sp.Notify.Target,
		AllowCIDRs:     strings.Join(sp.Network.AllowCIDRs, "\n"),
		// The trigger, in the same one-per-line spelling the textareas submit.
		TriggerEvents:    strings.Join(sp.Trigger.Events, "\n"),
		TriggerRefs:      strings.Join(sp.Trigger.Refs, "\n"),
		TriggerActions:   strings.Join(sp.Trigger.Actions, "\n"),
		TriggerFollowRef: sp.Trigger.FollowRef,
		CPURequest:       sp.Resources.CPURequest,
		CPULimit:         sp.Resources.CPULimit,
		MemoryRequest:    sp.Resources.MemoryRequest,
		MemoryLimit:      sp.Resources.MemoryLimit,
	}
	for _, o := range sp.Options {
		if f.OptionValues == nil {
			f.OptionValues = map[string]string{}
		}
		f.OptionValues[o.Name] = o.Value
	}
	for _, b := range sp.Credentials {
		if f.BindingValues == nil {
			f.BindingValues = map[string]string{}
		}
		f.BindingValues[b.Contribution] = b.CredentialRef
	}
	if sn := sp.Code.Snippet; sn != nil {
		f.SnippetFilename, f.SnippetContent = sn.Filename, sn.Content
	}
	if g := sp.Code.Git; g != nil {
		f.GitURL, f.GitRevision, f.GitPath = g.URL, g.Revision, g.Path
		f.GitPin = gitFollow
		if g.Pinned {
			f.GitPin = gitPin
		}
		f.GitEntrypoint = g.Entrypoint
		f.GitProjectRef, f.GitCredentialRef = g.ProjectRef, g.CredentialRef
		if g.Depth > 0 {
			f.GitDepth = strconv.Itoa(int(g.Depth))
		}
	}
	if sc := sp.Schedule; sc != nil {
		f.ScheduleMode = scheduleCron
		f.Suspend = sp.Suspend
		f.Cron = sc.Cron
		f.ConcurrencyPolicy = string(sc.ConcurrencyPolicy)
		if sc.TimeZone != "" {
			f.TimeZone = sc.TimeZone
		}
		if sc.StartingDeadlineSeconds != nil {
			f.StartingDeadline = strconv.FormatInt(*sc.StartingDeadlineSeconds, 10)
		}
	}
	if sp.Execution.BackoffLimit != nil {
		f.BackoffLimit = strconv.Itoa(int(*sp.Execution.BackoffLimit))
	}
	if sp.Execution.TTLSecondsAfterFinished != nil {
		f.TTL = strconv.Itoa(int(*sp.Execution.TTLSecondsAfterFinished))
	}
	if sp.Execution.ActiveDeadlineSeconds != nil {
		f.ActiveDeadline = strconv.FormatInt(*sp.Execution.ActiveDeadlineSeconds, 10)
	}
	for _, p := range sp.Parameters {
		// Options and Description are separate fields. They used to share the description
		// column — the form joined the options into it and Spec() split them back out — and the
		// consequence was not cosmetic: a choice parameter could never carry a description,
		// because the split discarded it. A choice is exactly the question that needs one, since
		// nothing on the launch screen says what the options mean.
		if p.Hidden {
			f.AnsibleVars = append(f.AnsibleVars, EnvRow{Name: p.Name, Value: p.Default})
			continue
		}
		f.Params = append(f.Params, ParamRow{
			Name: p.Name, Type: string(p.Type), Default: p.Default,
			Required: boolValue(p.Required), Description: p.Description,
			Options: strings.Join(p.Options, ", "),
		})
	}
	for _, e := range sp.Env {
		f.Envs = append(f.Envs, EnvRow{Name: e.Name, Value: e.Value})
	}
	for _, r := range sp.SecretRefs {
		row := SecretRow{
			Name: r.Name, CredentialRef: r.CredentialRef, Key: r.Key,
			Target: string(r.Target), ResolvesTo: r.SecretName,
		}
		if r.Target == model.SecretTargetEnv {
			row.Destination = r.EnvName
		} else {
			row.Destination = r.MountPath
		}
		f.Secrets = append(f.Secrets, row)
	}
	placementRows(&f, sp.Placement)
	f.fillSecretKeys()
	return f
}

// attachRowErrors moves each secret row's messages onto the row itself.
//
// The index arithmetic is the reason this is a method rather than a template helper. Spec()
// skips rows the user never filled in, so the row at position 2 on screen can be
// secretRefs[1] in the spec that was validated — and the error paths come from the spec. This
// walks the rows with the same skip condition Spec() uses, so the two cannot disagree.
//
// Called after Errors is set, which in practice means from rejectForm: a form with no errors
// has nothing to attach.
func (f *Form) attachRowErrors() {
	if f.Errors == nil {
		return
	}
	i := 0
	for j := range f.Secrets {
		row := &f.Secrets[j]
		// The same condition as Spec(): a row that would not have produced a reference
		// cannot have produced an error either, and must not consume an index.
		if row.CredentialRef == "" && row.Name == "" {
			continue
		}
		field := fmt.Sprintf("secretRefs[%d]", i)
		row.CredentialErr = firstNonEmpty(
			f.Err(field+".credentialRef"), f.Err(field+".secretName"), f.Err(field+".name"))
		row.KeyErr = f.Err(field + ".key")
		// One column holds either destination, so it shows whichever message applies.
		row.DestErr = firstNonEmpty(
			f.Err(field+".envName"), f.Err(field+".mountPath"), f.Err(field+".target"))
		i++
	}
}

// fillSecretKeys populates each row's key picker from the credential it names.
//
// Called after decoding and after loading, never trusted from the request: the options a
// key picker offers are derived from the library, and a submitted list of options is a
// list the submitter chose.
func (f *Form) fillSecretKeys() {
	for i := range f.Secrets {
		row := &f.Secrets[i]
		row.Keys = f.Library.KeysOf(row.CredentialRef)
		row.ResolvesTo = ""
		if c, ok := f.Library.Credential(row.CredentialRef); ok {
			// Shown, not submitted: what the author will actually get mounted. Resolved
			// again from the library at save time by LibraryResolver — this is a preview
			// of that, and a submitted value would be ignored.
			row.ResolvesTo = c.SecretName
		}
	}
}

// DecodeForm reads a POST body back into a Form, unchanged and untrimmed except for
// surrounding whitespace on single-line fields. Nothing is validated here.
//
// What it does not read matters as much as what it does. There is no `secret.secretName`
// and no `gitCredentialsSecret`: both are resolved from the library by LibraryResolver, so
// a hand-made POST naming a Secret has nowhere to land. That is the mechanical half of the
// rule that krow mounts only Secrets registered in the library — the field does not exist
// on the wire, rather than existing and being checked.
//
// `gitURL` is now in that same list, and for the same kind of reason: a job clones the repository
// the library describes, so the URL is resolved from `gitProjectRef` and a submitted one has
// nowhere to land either. `gitRef` has gone too — the branch belongs to the repository, so there
// is no per-job copy of it to submit.
func DecodeForm(v url.Values, action string, isNew bool, runtimes []RuntimeOption, lib LibraryOptions) Form {
	get := func(k string) string { return strings.TrimSpace(v.Get(k)) }
	f := Form{
		Action:         action,
		IsNew:          isNew,
		RuntimeOptions: runtimes,
		Library:        lib,

		Name: get("name"),
		// Namespace is never read from the body: it is not a field the form offers,
		// and accepting one here would let a crafted POST place a job somewhere the
		// operator did not choose.
		DisplayName: get("displayName"),
		Labels:      get("labels"),
		Description: get("description"),

		CodeKind: get("codeKind"),
		// Content is the one field kept verbatim: leading whitespace is syntax in
		// Python and trailing newlines matter to some interpreters.
		SnippetFilename:  get("snippetFilename"),
		SnippetContent:   v.Get("snippetContent"),
		GitProjectRef:    get("gitProjectRef"),
		GitProjectWas:    get("gitProjectWas"),
		GitCredentialRef: get("gitCredentialRef"),
		Organisation:     get("organisation"),
		GitRevision:      get("gitRevision"),
		GitPin:           get("gitPin"),
		GitPath:          get("gitPath"),
		GitEntrypoint:    get("gitEntrypoint"),
		GitDepth:         get("gitDepth"),
		Command:          v.Get("command"),
		Args:             v.Get("args"),

		RuntimeKind:  get("runtimeKind"),
		RuntimeRef:   get("runtimeRef"),
		CustomImage:  get("customImage"),
		Requirements: v.Get("requirements"),
		CacheClaim:   get("cacheClaim"),
		InventoryRef: get("inventoryRef"),

		TriggerEvents:  v.Get("triggerEvents"),
		TriggerRefs:    v.Get("triggerRefs"),
		TriggerActions: v.Get("triggerActions"),
		// A checkbox, so absent means false and there is nothing to distinguish "unchecked" from
		// "not submitted" — which is fine here and is not the trap DecodeForm's header warns about:
		// that one is about *positional* rows, where a missing column shifts every later value. A
		// scalar checkbox reading false when the box is clear is exactly right.
		TriggerFollowRef: v.Get("triggerFollowRef") == "on",

		ScheduleMode:      get("scheduleMode"),
		Cron:              get("cron"),
		TimeZone:          get("timeZone"),
		ConcurrencyPolicy: get("concurrencyPolicy"),
		StartingDeadline:  get("startingDeadline"),
		Suspend:           get("suspend") == "1",

		BackoffLimit:   get("backoffLimit"),
		ActiveDeadline: get("activeDeadline"),
		TTL:            get("ttl"),
		CPURequest:     get("cpuRequest"),
		CPULimit:       get("cpuLimit"),
		MemoryRequest:  get("memoryRequest"),
		MemoryLimit:    get("memoryLimit"),
		// Defaulted here rather than left to model.Defaults(), because the screen no longer offers
		// the field: a new job submits nothing for it, and a validation error naming a field the
		// author cannot see is a dead end. The hidden input carries an existing definition's own
		// value through unchanged.
		ServiceAccount: firstNonEmpty(get("serviceAccount"), defaultServiceAccount),
		EgressMode:     get("egressMode"),
		NotifyWhen:     get("notifyWhen"),
		NotifyTarget:   get("notifyTarget"),
		AllowCIDRs:     v.Get("allowCIDRs"),
	}
	if g := get("generation"); g != "" {
		f.Generation, _ = strconv.ParseInt(g, 10, 64)
	}

	// Repeated rows are paired positionally. Every column is a text input or a
	// select, never a checkbox: an unchecked checkbox is simply absent from the POST
	// body, which would shift every later row's values into the wrong row.
	//
	// **A row whose every typed field is blank is dropped, because clearing a row is how the form
	// removes one.** The × appears only on a row added in this session — see templ rowX, and the
	// reasoning holds: a × on a row loaded from the saved definition would delete standing
	// configuration with one press and no confirmation. What that leaves for an existing row is
	// "clear the fields and save", which is the instruction the screen gives and which **did not
	// work**: nothing here dropped the blank row, so it reached model.Validate and came back as
	// "name is required" — an error on the row the author was trying to be rid of. So a secret
	// reference, an environment variable or a question could be added to a definition and never
	// removed again, by anybody, on any screen. Reported as "I still cannot delete a secret, and I
	// cannot save even with everything filled in": the second half is this error, on a *different*
	// row from the one being looked at.
	//
	// Judged on the typed fields only. `type`, `required` and `target` are selects, which always
	// submit something, so "empty" can only mean "empty of everything a person could have written".
	names, types := v["param.name"], v["param.type"]
	defaults, required, descs := v["param.default"], v["param.required"], v["param.description"]
	options := v["param.options"]
	for i := range names {
		row := ParamRow{
			Name:        strings.TrimSpace(names[i]),
			Type:        at(types, i),
			Default:     strings.TrimSpace(at(defaults, i)),
			Required:    at(required, i),
			Description: strings.TrimSpace(at(descs, i)),
			Options:     strings.TrimSpace(at(options, i)),
		}
		if row.Name == "" && row.Default == "" && row.Description == "" && row.Options == "" {
			continue
		}
		f.Params = append(f.Params, row)
	}
	avNames, avValues := v["avar.name"], v["avar.value"]
	for i := range avNames {
		row := EnvRow{Name: strings.TrimSpace(avNames[i]), Value: strings.TrimSpace(at(avValues, i))}
		if row.Name == "" && row.Value == "" {
			continue
		}
		f.AnsibleVars = append(f.AnsibleVars, row)
	}
	envNames, envValues := v["env.name"], v["env.value"]
	for i := range envNames {
		row := EnvRow{Name: strings.TrimSpace(envNames[i]), Value: at(envValues, i)}
		if row.Name == "" && strings.TrimSpace(row.Value) == "" {
			continue
		}
		f.Envs = append(f.Envs, row)
	}
	sNames, sCreds := v["secret.name"], v["secret.credentialRef"]
	sKeys, sTargets, sDests := v["secret.key"], v["secret.target"], v["secret.destination"]
	for i := range sNames {
		row := SecretRow{
			Name:          strings.TrimSpace(sNames[i]),
			CredentialRef: strings.TrimSpace(at(sCreds, i)),
			Key:           strings.TrimSpace(at(sKeys, i)),
			Target:        at(sTargets, i),
			Destination:   strings.TrimSpace(at(sDests, i)),
		}
		if row.Name == "" && row.CredentialRef == "" && row.Key == "" && row.Destination == "" {
			continue
		}
		f.Secrets = append(f.Secrets, row)
	}
	// The runtime's own controls, keyed by contribution name. Collected by prefix rather than from a
	// known list, because DecodeForm cannot see the catalog: an unknown name is kept and refused by
	// checkOptions with a message naming the runtime, which is a better answer than dropping it and
	// leaving the author to wonder where their value went.
	f.OptionValues = prefixed(v, "option.")
	f.BindingValues = prefixed(v, "credential.")
	decodePlacement(&f, v)
	f.fillSecretKeys()
	return f
}

// prefixed collects the submitted values whose field name starts with prefix, keyed by what follows
// it. First value only: these are single controls, and a repeated name is a crafted request rather
// than something the form can produce.
func prefixed(v url.Values, prefix string) map[string]string {
	var out map[string]string
	for name, values := range v {
		key, ok := strings.CutPrefix(name, prefix)
		if !ok || key == "" || len(values) == 0 {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[key] = strings.TrimSpace(values[0])
	}
	return out
}

// Spec converts the form into a spec, defaults applied.
//
// It reports only the errors Validate cannot: a number that is not a number, a time
// zone that does not exist. Everything semantic is left to model.Validate so there
// is exactly one place where the rules live.
func (f Form) Spec() (model.DefinitionSpec, *model.ValidationError) {
	v := &model.ValidationError{}
	num := func(field, raw string) *int64 {
		if raw == "" {
			return nil
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			v.Errors = append(v.Errors, model.FieldError{
				Field: field, Message: fmt.Sprintf("%q is not a whole number", raw),
			})
			return nil
		}
		return &n
	}

	sp := model.DefinitionSpec{
		DisplayName:        f.DisplayName,
		Description:        f.Description,
		Command:            lines(f.Command),
		Args:               lines(f.Args),
		ServiceAccountName: f.ServiceAccount,
	}

	sp.Code.Kind = model.CodeSourceKind(f.CodeKind)
	switch sp.Code.Kind {
	case model.CodeSourceSnippet:
		sp.Code.Snippet = &model.SnippetSource{
			Filename: f.SnippetFilename,
			Content:  strings.ReplaceAll(f.SnippetContent, "\r\n", "\n"),
		}
	case model.CodeSourceGit:
		// URL and CredentialsSecret are both absent on purpose: LibraryResolver derives them
		// from ProjectRef and CredentialRef, and is the only thing that may. Writing f.GitURL
		// here would put a value the browser sent back on the wire beside the one the library
		// says, and one of the two would have to win.
		g := &model.GitSource{
			ProjectRef: f.GitProjectRef, CredentialRef: f.GitCredentialRef,
			Revision: f.GitRevision, Path: f.GitPath,
			Entrypoint: f.GitEntrypoint,
			Pinned:     f.gitPinned(),
		}
		if d := num("code.git.depth", f.GitDepth); d != nil {
			g.Depth = int32(*d)
		}
		sp.Code.Git = g
	}

	sp.Runtime.Kind = model.RuntimeSelectorKind(f.RuntimeKind)
	switch sp.Runtime.Kind {
	case model.RuntimeCatalog:
		sp.Runtime.Ref = f.RuntimeRef
	case model.RuntimeCustomImage:
		sp.Runtime.Image = f.CustomImage
	}

	for _, p := range f.Params {
		if p.Name == "" {
			continue // a blank row is a row the user did not fill in
		}
		ps := model.ParameterSpec{
			Name:     p.Name,
			Type:     model.ParameterType(p.Type),
			Default:  p.Default,
			Required: p.Required == "1",
		}
		// Both, always. The description is what the person launching the job reads; the options
		// are what they pick from. Overwriting one with the other is how a choice question ended
		// up with no explanation at all.
		ps.Description = p.Description
		if ps.Type == model.ParameterTypeChoice {
			ps.Options = splitList(p.Options)
		}
		sp.Parameters = append(sp.Parameters, ps)
	}
	for _, a := range f.AnsibleVars {
		// A fixed extra-var: a hidden string parameter, never asked, its value the default.
		sp.Parameters = append(sp.Parameters, model.ParameterSpec{
			Name: a.Name, Type: model.ParameterTypeString, Default: a.Value, Hidden: true,
		})
	}
	for _, e := range f.Envs {
		// Every row decode kept reaches Validate, which names a missing name (audit BUG-12). Decode
		// already dropped the rows with neither half, which is how a row is deleted; a value typed
		// without a name used to be dropped here instead, and vanished at save with no message.
		sp.Env = append(sp.Env, model.EnvVar{Name: e.Name, Value: e.Value})
	}
	for _, s := range f.Secrets {
		// A row is filled in once it names a credential. An untouched row has neither a
		// credential nor a label and is skipped; a row with a label and no credential is
		// kept, so Validate can say what is missing instead of the row vanishing.
		if s.CredentialRef == "" && s.Name == "" {
			continue
		}
		// SecretName is left empty here — LibraryResolver fills it from CredentialRef.
		ref := model.SecretRef{
			Name:          firstNonEmpty(s.Name, s.CredentialRef),
			CredentialRef: s.CredentialRef,
			Key:           s.Key,
			Target:        model.SecretTargetKind(s.Target),
		}
		if ref.Target == model.SecretTargetFile {
			ref.MountPath = s.Destination
		} else {
			ref.EnvName = s.Destination
		}
		sp.SecretRefs = append(sp.SecretRefs, ref)
	}

	sp.Dependencies.Requirements = lines(f.Requirements)
	// The trigger. `lines` drops blanks and normalises CRLF, so an empty textarea yields a nil slice
	// and the zero trigger — which is what every definition meant before this field existed: accept
	// any delivery, run the pinned revision.
	sp.Trigger = model.TriggerSpec{
		Events:    lines(f.TriggerEvents),
		Refs:      lines(f.TriggerRefs),
		Actions:   lines(f.TriggerActions),
		FollowRef: f.TriggerFollowRef,
	}
	// The name of the library inventory, or "" for none.
	//
	// A picker now and not a textarea, so there is no CRLF to normalise here: the file is typed
	// once, on the inventory's own screen, and normalised there. That a browser's line endings had
	// to be fixed in three separate textareas — the private key, the known_hosts and this — is part
	// of the reason the third one stopped being a textarea at all.
	sp.InventoryRef = f.InventoryRef
	// The runtime's contributions. Sorted by name in both cases, and that is a correctness
	// requirement rather than tidiness: these lists are in the spec, therefore in the spec hash, and
	// a map iteration order that varied would make an unchanged definition look edited on every save.
	for _, name := range sortedKeys(f.OptionValues) {
		if f.OptionValues[name] == "" {
			// An empty string option and an unchecked box are both "not set". Storing them as empty
			// entries would put a value in the spec hash for a control nobody touched.
			continue
		}
		sp.Options = append(sp.Options, model.OptionValue{Name: name, Value: f.OptionValues[name]})
	}
	for _, contribution := range sortedKeys(f.BindingValues) {
		if f.BindingValues[contribution] == "" {
			continue
		}
		// SecretName and Keys are absent on purpose: LibraryResolver fills them from the credential,
		// and it is the only thing that may.
		sp.Credentials = append(sp.Credentials, model.CredentialBinding{
			Contribution:  contribution,
			CredentialRef: f.BindingValues[contribution],
		})
	}

	sp.Dependencies.CacheClaim = f.CacheClaim
	// Manager is derived from the runtime, never asked for: it is the one place the
	// two axes are not orthogonal, and making the user restate it is how you get a
	// definition claiming pip on a Node image.
	sp.Dependencies.Manager = f.managerFromRuntime()

	if f.ScheduleMode == scheduleCron {
		sc := &model.ScheduleSpec{
			Cron:              f.Cron,
			ConcurrencyPolicy: model.ConcurrencyPolicy(f.ConcurrencyPolicy),
		}
		if f.TimeZone != "" && f.TimeZone != "UTC" {
			sc.TimeZone = f.TimeZone
		}
		if err := cronspec.ValidateTimeZone(sc.TimeZone); err != nil {
			v.Errors = append(v.Errors, model.FieldError{Field: "schedule.timeZone", Message: err.Error()})
		}
		sc.StartingDeadlineSeconds = num("schedule.startingDeadlineSeconds", f.StartingDeadline)
		sp.Schedule = sc
		// Inside this branch: with no schedule there is nothing to suspend, and a job switched back to
		// on-demand should not go on being listed as suspended.
		sp.Suspend = f.Suspend
	}

	if n := num("execution.backoffLimit", f.BackoffLimit); n != nil {
		b := int32(*n)
		sp.Execution.BackoffLimit = &b
	}
	if n := num("execution.ttlSecondsAfterFinished", f.TTL); n != nil {
		t := int32(*n)
		sp.Execution.TTLSecondsAfterFinished = &t
	}
	sp.Execution.ActiveDeadlineSeconds = num("execution.activeDeadlineSeconds", f.ActiveDeadline)

	sp.Resources = model.ResourceRequirements{
		CPURequest: f.CPURequest, CPULimit: f.CPULimit,
		MemoryRequest: f.MemoryRequest, MemoryLimit: f.MemoryLimit,
	}
	sp.Network.EgressMode = model.EgressMode(f.EgressMode)
	sp.Placement = placementSpec(f, v)
	// The target follows the condition: "never" carries no recipient.
	//
	// This closes a dead end, and it is worth spelling out because every piece of it was individually
	// reasonable. model.NotifySpec.Validate refuses a target with the condition `never` — deliberately,
	// because a target that notifies nothing means somebody believes they configured alerting. The
	// picker offers only the configured target names, with no empty entry, because a name typed by hand
	// is a dangling reference. Together: choose a target once, and turning notifications *off* is
	// refused — with an error naming the condition, while the field you would have to clear to satisfy
	// it has no empty option in it. Reported as "I still cannot set the recipient to none".
	//
	// Fixed here rather than by weakening the rule or by adding a blank option to the picker. A blank
	// option would have to be labelled, and the honest label is awkward: an empty target *is* the
	// target named "default" — see NotifySpec.TargetName — so "none" would be a lie wherever the
	// condition is not `never`. Dropping the target when nothing is being sent is true in every case,
	// leaves Validate guarding the shape a CR or a crafted POST can still reach, and makes "Never" do
	// what it says on a form that already had a target on it.
	notify := model.NotifySpec{When: model.NotifyWhen(f.NotifyWhen), Target: f.NotifyTarget}
	if notify.When == model.NotifyNever {
		notify.Target = ""
	}
	sp.Notify = notify
	sp.Network.AllowCIDRs = lines(f.AllowCIDRs)

	sp.Defaults()
	if len(v.Errors) == 0 {
		return sp, nil
	}
	return sp, v
}

// managerFromRuntime looks the package manager up in the catalog options the form was
// built with. An empty result with requirements listed is caught by Validate.
func (f Form) managerFromRuntime() model.DependencyManager {
	if len(lines(f.Requirements)) == 0 {
		return model.DependencyManagerNone
	}
	if f.RuntimeKind != string(model.RuntimeCatalog) {
		return model.DependencyManagerNone
	}
	for _, opt := range f.RuntimeOptions {
		if opt.Name == f.RuntimeRef {
			return model.DependencyManager(opt.Manager)
		}
	}
	return model.DependencyManagerNone
}

// WithPreview fills the next-run preview. It takes the clock as an argument because
// a view struct that reads the wall clock itself cannot be tested.
func (f *Form) WithPreview(now func() time.Time) {
	f.SchedulePreview, f.ScheduleGap = nil, ""
	if f.ScheduleMode != scheduleCron || f.Cron == "" {
		return
	}
	tz := f.TimeZone
	if tz == "UTC" {
		tz = ""
	}
	sched, err := cronspec.Parse(f.Cron, tz)
	if err != nil {
		return
	}
	for _, t := range sched.Next(now(), 3) {
		f.SchedulePreview = append(f.SchedulePreview, t.Format("Mon 2 Jan 15:04 MST"))
	}
	f.ScheduleGap = sched.Describe(now())
}

// ---------------------------------------------------------------------------

// LaunchView is the on-demand prompt: one field per declared parameter.
type LaunchView struct {
	ID          string
	Name        string
	DisplayName string
	Namespace   string
	// Scheduled changes the copy: for a definition with no schedule this launch is
	// the only way it ever runs, and the form says so.
	Scheduled bool
	Params    []LaunchParam
	// Options are the runtime options the descriptor marks promptOnLaunch, pre-filled with the
	// definition's frozen values. This is AWX's prompt-on-launch, and the reason it matters is the
	// one operational gesture Ansible is unusable without: "replay this play on those three hosts,
	// in check mode".
	//
	// Whatever is entered here reaches this run and nothing else. It is not stored, and it does not
	// enter the spec hash — the same rule the inventory's resolved addresses follow, and for the
	// same reason: a one-off run must not read as an edit to the definition.
	Options    []LaunchOption
	Notice     string
	NoticeKind string
}

// LaunchOption is one prompt-on-launch control.
type LaunchOption struct {
	Name        string
	Label       string
	Description string
	Type        string
	Choices     []string
	Value       string
	Error       string
}

// LaunchParam is one prompt, pre-filled with the declared default.
type LaunchParam struct {
	Name        string
	Type        string
	Description string
	Value       string
	Error       string
	Required    bool
	Options     []string
}

// NewLaunchView builds the prompt from the declared parameters and the runtime's promptable options.
//
// The contributions are passed in rather than looked up, because this type must stay renderable
// without a catalog: an instance whose descriptor was removed still has to be able to show the
// survey. Pass nil and the launch screen is exactly what it was before options existed.
func NewLaunchView(d model.Definition, contributions []model.Contribution) LaunchView {
	l := LaunchView{
		ID:          d.UID,
		Name:        d.Name,
		DisplayName: firstNonEmpty(d.Spec.DisplayName, d.Name),
		Namespace:   d.Namespace,
		Scheduled:   d.Spec.Schedule != nil,
	}
	for _, p := range d.Spec.Parameters {
		// A fixed variable is not a question: the run gets its default (frozenParameters).
		if p.Hidden {
			continue
		}
		l.Params = append(l.Params, LaunchParam{
			Name: p.Name, Type: string(p.Type), Description: p.Description,
			Value: p.Default, Required: p.Required, Options: p.Options,
		})
	}
	frozen := map[string]string{}
	for _, o := range d.Spec.Options {
		frozen[o.Name] = o.Value
	}
	for _, c := range contributions {
		if c.When != model.ContributionOption || !c.PromptOnLaunch {
			continue
		}
		l.Options = append(l.Options, LaunchOption{
			Name:        c.Name,
			Label:       firstNonEmpty(c.Label, c.Name),
			Description: c.Description,
			Type:        string(c.Type),
			Choices:     c.Options,
			Value:       frozen[c.Name],
		})
	}
	return l
}

// LaunchOptionsPrompted is the hidden field that says a body came through the launch form. One
// constant so both ends agree on the name; see LaunchOptions for why it exists.
const LaunchOptionsPrompted = "prompted"

// LaunchValues reads the submitted prompt, reporting missing required values.
//
// Required means required: a run started with a blank mandatory input is a run that
// fails in the container for a reason nobody will connect back to this form.
func (l *LaunchView) LaunchValues(v url.Values) (map[string]string, bool) {
	out := make(map[string]string, len(l.Params))
	ok := true
	for i := range l.Params {
		p := &l.Params[i]
		p.Value = strings.TrimSpace(v.Get("p." + p.Name))
		if p.Value == "" && p.Required {
			p.Error = "required"
			ok = false
			continue
		}
		if p.Value == "" {
			continue
		}
		switch model.ParameterType(p.Type) {
		case model.ParameterTypeInt:
			if _, err := strconv.ParseInt(p.Value, 10, 64); err != nil {
				p.Error = fmt.Sprintf("%q is not a whole number", p.Value)
				ok = false
				continue
			}
		case model.ParameterTypeBool:
			// Typed on its way to the playbook (model.ParameterJSON), so it has to be one.
			if !model.ValueFitsType(model.ParameterTypeBool, p.Value) {
				p.Error = fmt.Sprintf("%q is not true or false", p.Value)
				ok = false
				continue
			}
		case model.ParameterTypeChoice:
			if len(p.Options) > 0 && !containsString(p.Options, p.Value) {
				p.Error = fmt.Sprintf("%q is not one of the declared options", p.Value)
				ok = false
				continue
			}
		}
		out[p.Name] = p.Value
	}
	return out, ok
}

// LaunchOptions reads the submitted prompt-on-launch controls.
//
// Only the options this view offers are read, and the view only offers those the descriptor marks
// promptOnLaunch. That is the first of two filters: model.EffectiveOptions applies the same rule at
// the bottom of the stack, so a request that named a frozen option directly would be ignored there
// even if this one were bypassed. Belt and braces, because the interesting option to tamper with is
// the one that decides which hosts a play touches.
func (l *LaunchView) LaunchOptions(v url.Values) (map[string]string, bool) {
	// No prompt, no overrides.
	//
	// Below, every option gets a value — including an empty one, which EffectiveOptions applies over
	// the definition's frozen value. Right for a form somebody cleared a box on; wrong for a body that
	// never held the form, which is what Run now posts. That ran a job frozen with `--check` for real.
	//
	// A marker on the form, not a per-field presence test: an unchecked checkbox is absent either way,
	// so the question is about the request.
	if v.Get(LaunchOptionsPrompted) == "" {
		return nil, true
	}
	out := make(map[string]string, len(l.Options))
	ok := true
	for i := range l.Options {
		o := &l.Options[i]
		if model.ParameterType(o.Type) == model.ParameterTypeBool {
			// An absent checkbox is "off", which is unambiguous because the field is named rather
			// than positional. Normalised to "1"/"" so the emitter's OptionEnabled sees one shape.
			if v.Get("o."+o.Name) != "" {
				o.Value = "1"
			} else {
				o.Value = ""
			}
			out[o.Name] = o.Value
			continue
		}
		o.Value = strings.TrimSpace(v.Get("o." + o.Name))
		if o.Value == "" {
			// Nothing typed means "as the definition has it", which for an option is the same as
			// "not set" — there is no such thing as a required option: the definition already
			// carries a usable value or the flag is simply absent.
			out[o.Name] = ""
			continue
		}
		switch model.ParameterType(o.Type) {
		case model.ParameterTypeInt:
			if _, err := strconv.ParseInt(o.Value, 10, 64); err != nil {
				o.Error = fmt.Sprintf("%q is not a whole number", o.Value)
				ok = false
				continue
			}
		case model.ParameterTypeChoice:
			if len(o.Choices) > 0 && !containsString(o.Choices, o.Value) {
				o.Error = fmt.Sprintf("%q is not one of the declared options", o.Value)
				ok = false
				continue
			}
		}
		out[o.Name] = o.Value
	}
	return out, ok
}

// errorSummary is the one-line header above a rejected form. The per-field messages
// carry the detail; this exists so a validation failure is obvious on a long page
// where the bad field may be scrolled out of view.
//
// Fields are deduplicated, and that is not cosmetic. Several checks deliberately report
// against the same field — the library resolver says why a credential did not resolve, and
// model.Validate independently refuses the unresolved reference — so a summary counting raw
// errors would tell the user two fields need attention when one input is wrong, and name it
// twice. It counts inputs to fix, which is the number they care about.
func errorSummary(f Form) string {
	seen := map[string]bool{}
	fields := make([]string, 0, len(f.Errors.Errors))
	for _, fe := range f.Errors.Errors {
		if seen[fe.Field] {
			continue
		}
		seen[fe.Field] = true
		fields = append(fields, f.fieldLabel(fe.Field))
	}
	if len(fields) == 1 {
		return "One field needs attention: " + fields[0]
	}
	return fmt.Sprintf("%d fields need attention: %s", len(fields), strings.Join(fields, ", "))
}

// fieldLabel names a parameter error by the row the reader sees. Spec puts the filled questions first
// and the Ansible variables after them, so "parameters[3]" is either a question or a fixed variable,
// and the index alone sends nobody to the right row. Any other field keeps its path.
func (f Form) fieldLabel(field string) string {
	var k int
	var rest string
	if n, _ := fmt.Sscanf(field, "parameters[%d]%s", &k, &rest); n < 1 {
		return field
	}
	var questions []string
	for _, p := range f.Params {
		if p.Name != "" {
			questions = append(questions, p.Name)
		}
	}
	switch {
	case k < len(questions):
		return "question " + questions[k]
	case k-len(questions) < len(f.AnsibleVars):
		return "Ansible variable " + f.AnsibleVars[k-len(questions)].Name
	}
	return field
}

func itoa(n int) string     { return strconv.Itoa(n) }
func itoa64(n int64) string { return strconv.FormatInt(n, 10) }
func containsString(haystack []string, needle string) bool {
	return slices.Contains(haystack, needle)
}

// lines splits a textarea into non-empty trimmed lines. Used for argv, requirements
// and CIDRs — all of which are lists people paste rather than click.
func lines(s string) []string {
	var out []string
	for raw := range strings.SplitSeq(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(raw); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func splitList(s string) []string {
	var out []string
	for raw := range strings.SplitSeq(s, ",") {
		if t := strings.TrimSpace(raw); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func at(vals []string, i int) string {
	if i < len(vals) {
		return vals[i]
	}
	return ""
}

// sortedKeys is what makes a map-shaped submission produce a deterministic spec. Named rather than
// inlined because the two callers are the option and binding lists, and both are in the spec hash.
func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func boolValue(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// defaultFilename guesses an extension from the runtime name so the first field is
// pre-filled with something plausible rather than empty.
func defaultFilename(runtime string) string {
	switch {
	case strings.HasPrefix(runtime, "python"):
		return "main.py"
	case strings.HasPrefix(runtime, "node"):
		return "main.js"
	case strings.HasPrefix(runtime, "go"):
		return "main.go"
	case strings.HasPrefix(runtime, "bash"), strings.HasPrefix(runtime, "shell"):
		return "run.sh"
	default:
		return "main.txt"
	}
}

// NotifyHint is the (i) text for the currently selected condition.
//
// A method on Form rather than a call chain in the template: templ's parser does not accept
// model.NotifyWhen(f.NotifyWhen).Hint() inside an `if`, and pushing the expression into Go is the
// better answer anyway — the template then contains no type conversions and the hint is testable.
func (f Form) NotifyHint() string {
	return model.NotifyWhen(f.NotifyWhen).Hint()
}

// TriggerEventList is the accepted forge event names as prose, for the hint under the events box.
//
// In Go for the same reason as NotifyHint: templ has no import block, so a strings.Join in the markup
// does not compile — and the expression belongs here regardless, where it is testable.
func (f Form) TriggerEventList() string { return strings.Join(f.TriggerEventNames, ", ") }

// AdvancedOpen decides whether the collapsed Advanced section renders open.
//
// Only when a save was refused over one of its fields. A closed <details> hiding the one input with
// a red border under it is a rejection the author cannot see: the summary at the top says "there
// were errors", the visible fields all look fine, and the form reads as broken rather than as
// refused. Everything else — a fresh form, an ordinary edit — starts closed, which is the point of
// the section.
func (f Form) AdvancedOpen() bool {
	if f.Errors == nil {
		return false
	}
	for _, e := range f.Errors.Errors {
		for _, prefix := range []string{
			"execution.", "resources.", "network.", "notify.", "dependencies.cacheClaim", "placement.",
			// The account is shown read-only in this section, and its refusal is printed under it.
			"serviceAccountName",
		} {
			if strings.HasPrefix(e.Field, prefix) {
				return true
			}
		}
	}
	return false
}

// OrganisationLabel is the owner's display name, for the read-only view.
//
// Falls back to the raw id when the organisation is not among the offered choices, which happens when a
// non-admin edits a definition owned by an organisation they have left. Showing the id is worse than
// showing a name and much better than showing nothing: "owned by something you cannot see" is the fact,
// and hiding it would make the read-only field look like an empty one.
func (f Form) OrganisationLabel() string {
	if f.Organisation == "" {
		return "not assigned"
	}
	for _, o := range f.Organisations {
		if o.ID == f.Organisation {
			return o.Label
		}
	}
	return f.Organisation + " (not one of yours)"
}

// TimeoutHint says what "blank" means, which depends on the instance.
//
// Without a ceiling, blank means no deadline — the job runs until it finishes or its node dies. With one,
// blank means the ceiling, because a ceiling that left the blank case unbounded would not be one. Saying
// which is true here rather than in a static sentence is the difference between a hint and a guess: the
// same field means two different things on two instances.
func (f Form) TimeoutHint() string {
	if f.MaxActiveDeadline > 0 {
		return fmt.Sprintf("Seconds. activeDeadlineSeconds, enforced by the Job controller — not by krow, "+
			"so it holds with the product switched off. This instance caps a job at %d seconds and applies "+
			"that when you leave this blank.", f.MaxActiveDeadline)
	}
	return "Seconds. activeDeadlineSeconds, enforced by the Job controller — not by krow, so it holds with " +
		"the product switched off. Blank means no deadline at all: the job runs until it finishes or its " +
		"node dies."
}

// FixedOptions are the runtime options a launch cannot change: set on the form, frozen into every run.
func (f Form) FixedOptions() []OptionField {
	var out []OptionField
	for _, o := range f.Options {
		if !o.PromptOnLaunch {
			out = append(out, o)
		}
	}
	return out
}

// PromptedOptions are the ones a launch may change, which the form shows in the Survey beside the
// questions: together they are everything the launch screen asks.
func (f Form) PromptedOptions() []OptionField {
	var out []OptionField
	for _, o := range f.Options {
		if o.PromptOnLaunch {
			out = append(out, o)
		}
	}
	return out
}

// copyForm is the new-template form pre-filled from d: everything d says, a blank name, and a display
// name that says it is a copy. A copy of a scheduled template starts disabled: two CronJobs firing the
// same work at the same minute is the one way a copy can do harm before anybody has looked at it.
func copyForm(d model.Definition, runtimes []RuntimeOption, lib LibraryOptions) Form {
	f := FormOf(d, runtimes, lib)
	f.Action, f.IsNew = "/jobs", true
	f.Name = ""
	f.DisplayName = firstNonEmpty(d.Spec.DisplayName, d.Name) + " (copy)"
	if d.Spec.Schedule != nil {
		f.Suspend = true
	}
	return f
}
