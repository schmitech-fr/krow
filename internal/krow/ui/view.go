// Package ui renders the product's screens.
//
// The templates are deliberately dumb: everything they display is pre-formatted
// into the view structs below. That keeps formatting decisions — how a duration
// reads, what a phase is called, which badge colour a state gets — in Go where they
// can be tested, and keeps the .templ files to structure only.
package ui

import (
	"fmt"
	"strings"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

// Nav is the shared chrome state: which top-level item is highlighted.
type Nav struct {
	Title  string
	Active string
	Demo   bool
	// ClusterNote is rendered as a bar on every page when writes cannot reach a
	// cluster. It sits in the chrome rather than on the authoring screens because the
	// history is also affected: with no cluster there is no watcher, so nothing new
	// will ever appear in the archive either.
	ClusterNote string

	// CSRF is the session's token, embedded by every form on every page.
	//
	// Carried on Nav rather than on each view model, and that is the whole reason Nav is now
	// built from the request. Every page already receives Nav, so there is exactly one place the
	// token is injected and no page can be constructed without it — whereas a per-view field is
	// a field the next view model forgets, and a forgotten token is a form that stops working
	// rather than a form that stops being safe. (It fails closed, which is the right direction,
	// but a broken form gets "fixed" by removing the check.)
	CSRF string
	// Principal is who is signed in, for the chrome: the account chip, the sign-out button and
	// whether the admin links are shown. Nil when authentication is disabled.
	Principal *model.Principal
	// AuthEnabled distinguishes "nobody is signed in" from "there is no sign-in", which are
	// different things to render and would otherwise both be a nil Principal.
	AuthEnabled bool
	// Path is the page being rendered, which the runs-in-progress blocks poll.
	Path string
	// Running is the runs in progress the reader may see, filled only by the screens that show
	// them (Overview, Jobs, Templates, a Template); nil everywhere else. See next_running.go.
	Running []RunningRow
}

// Can is the chrome's authorisation question, so a template can hide a control the guard would
// refuse anyway.
//
// Hiding is presentation, never protection: the same decision is enforced by Guard on the way in,
// and a hidden button that was reachable by URL would be exactly the bug this comment exists to
// deny. With authentication disabled everything is permitted, which matches what Guard does.
func (n Nav) Can(role model.Role) bool {
	if !n.AuthEnabled {
		return true
	}
	return n.Principal.Can(role)
}

// HasIdentity reports whether the identity screens exist at all.
//
// A different question from Can, and conflating the two was a crash. `Can` answers "is this
// permitted", and with authentication disabled the answer is yes to everything — which correctly
// matches what Guard does. But the *account* and *admin* screens are not permissions, they are
// features: their handlers need an identity store, and with authentication off there is none.
//
// The chrome used to gate the Admin link on `Can("admin")` alone, so with authentication disabled —
// the default — it rendered a link to a handler that then dereferenced a nil store. Clicking a
// visible link in the default configuration panicked the request. Gate on both.
func (n Nav) HasIdentity() bool { return n.AuthEnabled }

// User is the handle to show in the chrome, or empty.
func (n Nav) User() string {
	if n.Principal == nil {
		return ""
	}
	return firstNonEmpty(n.Principal.Account.DisplayName, n.Principal.Account.Username)
}

// Role is the signed-in account's global role, for the chip's tooltip.
func (n Nav) Role() string {
	if n.Principal == nil {
		return ""
	}
	return string(n.Principal.Account.Role)
}

// DefinitionRow is one line of the definitions table.
type DefinitionRow struct {
	// Badge identifies the language at a glance, which is the one thing a developer
	// scanning a list of jobs actually wants to filter on.
	Badge       Badge
	ID          string
	Name        string
	DisplayName string
	Namespace   string
	Source      string // "snippet" | "git" | "in-image", with detail
	Runtime     string
	Schedule    string
	Suspended   bool
	// Description is the author's own line about the template; the modern list shows its first line.
	Description string

	LastPhase  string
	LastClass  string
	LastWhen   string
	SuccessPct string
	Median     string
	Runs7d     string

	// Warnings are the derived-state findings: drift, missing secrets, contested
	// ownership. Recomputed on every read and never stored.
	Warnings []string

	// Tags are the template's labels.
	Tags []string

	// The raw values behind the formatted columns, for sorting: "3 min ago" and "92%" do not sort.
	lastAt  int64
	success float64 // -1 when the job has no run in the window, so it sorts below 0%
	runs    int64
	median  int64
}

// ExecutionRow is one line of any execution table.
type ExecutionRow struct {
	ID string
	// Href is the run's page, by its Job's name. See executionURL.
	Href       string
	Definition string
	Phase      string
	PhaseClass string
	Started    string
	StartedAbs string
	Duration   string
	Trigger    string
	// LaunchedBy is who launched the run, or "" for a scheduled one.
	LaunchedBy string
	ExitCode   string
	LogState   string
	LogClass   string
	Pod        string
	// Observed is a run krow did not emit (an ARC runner pod): it has no template to open or relaunch.
	Observed bool
}

// DefinitionsView is the Definitions screen.
//
// A struct rather than a growing parameter list, and the same shape as ActivityView on purpose: the two
// screens carry the same filter controls, so the thing a reader compares them against should be the same
// thing. Notice and NoticeKind are the post-redirect message a mutation leaves behind.
type DefinitionsView struct {
	Rows []DefinitionRow
	// Labels are the labels in use on the templates the reader can see, for the filter.
	Labels     []string
	Table      Table
	Notice     string
	NoticeKind string
	Filter     DefinitionFilter
	// Runtimes is the choice list for the runtime filter: one technology per entry — not one per
	// version of one — plus the pinned-image case. See runtime_family.go.
	Runtimes []RuntimeFamilyOption
	// Filtered says the rows are a filtered set. Without it an empty list would offer "Create the first
	// job" to someone who has dozens and simply mistyped a search — the emptiness would be reported as a
	// fact about their account rather than about the box they just typed in.
	Filtered bool
}

// RefusedRow is one custom resource krow declined, in the words it declined it with.
type RefusedRow struct {
	Name string
	// Reason is the validator's own message, which names the field and what to do. Passed through
	// rather than summarised: "invalid definition" would send somebody back to kubectl, which is
	// where they already were.
	Reason string
	Since  string
}

// ActivityView is the Activity screen: the rows, the cursor that continues them, and the filter that
// produced them.
//
// The filter travels with the view rather than being read from the request in the template, because the
// paging endpoint has to carry it too — see ActivityFilter.Query. Endpoint is that URL, already assembled,
// so the template never concatenates a query string.
type ActivityView struct {
	// ShowSources offers the runner pods beside the jobs' runs. Only to a reader the archive's runner
	// rows are open to (an unrestricted scope): a runner pod belongs to no organisation.
	ShowSources bool
	Rows        []ExecutionRow
	Table       Table
	NextCursor  string
	Endpoint    string
	Filter      ActivityFilter
	// Runtimes is the choice list for the runtime filter: one technology per entry, plus the
	// pinned-image case. The same list Definitions offers, because the two screens are read
	// against each other. See runtime_family.go.
	Runtimes []RuntimeFamilyOption
	// Filtered says the rows are a filtered set, so an empty table can say *why* it is empty. That is the
	// one thing a filtered list must never leave the reader to guess: "no runs" and "no runs matching" are
	// different facts, and only one of them is about the cluster.
	Filtered bool
}

// DefinitionDetail is the definition page.
type DefinitionDetail struct {
	Row        DefinitionRow
	Definition model.Definition

	// Tab is the one tab this page renders; see jobTabs. The others are links, so each tab is an
	// address and only the open one costs a read.
	Tab string
	// SurveyOptions are the runtime options asked at launch, beside the parameters: the two things a
	// launch prompts for, on one tab.
	SurveyOptions []LaunchOption
	// Trigger is the forge trigger in one line, or "" when none is configured. HookURLs are the paths a
	// forge posts to, without the secrets, which stay on the edit form an author opens.
	Trigger  string
	HookURLs []string
	// NotifyWhen and NotifyTarget are the notification policy as stored.
	NotifyWhen, NotifyTarget string
	// NotifyWhens and NotifyTargets are what the tab's form offers; no targets means the instance has
	// none configured, which the tab says rather than offering a picker over nothing.
	NotifyWhens   []model.NotifyWhen
	NotifyTargets []string
	// Manifest is the YAML an apply would send; ManifestNote says why there is none.
	Manifest, ManifestNote string

	// OrganisationLabel is the owner's display name. Only a label: this page reports who owns the job and
	// the edit form is where that is changed, so there is one control for one value.
	OrganisationLabel string

	// ClusterFindings are the derived-state problems: the CronJob missing or drifted, a referenced
	// Secret gone, a foreign field manager. Computed on every read from the cluster and the secret
	// inventory, never stored — stored status is status that lies the moment anything changes.
	ClusterFindings []string
	// BehindRepository is set when the template follows its repository and holds another revision
	// than the repository's (follow.Behind): the tooltip of the badge, naming both revisions and what
	// refused the repository's. Derived on every read like the findings above, never stored.
	BehindRepository string
	// ClusterUnchecked is why the findings could not be computed, empty when they could. The
	// distinction is the dashboard rule again: "could not check" must never render as "clean".
	ClusterUnchecked string
	// ClusterClean is true only when the checks ran and found nothing — the one state that has
	// earned a positive sentence.
	ClusterClean bool

	CodeKind     string
	CodeFilename string
	CodeBody     string
	GitURL       string
	GitRevision  string
	GitPath      string
	// GitProject and GitCredential are the library entries this git source was authored
	// from; GitSecret is what the credential resolved to at save time. All three are
	// provenance rather than indirection — the emitter uses GitSecret, and nothing
	// re-reads the library when a job runs.
	GitProject    string
	GitCredential string
	GitSecret     string

	RuntimeKind  string
	RuntimeRef   string
	Command      string
	Dependencies []string
	// Inventory is the declared host list, verbatim; empty when none.
	Inventory string

	Parameters []ParameterView
	SecretRefs []SecretRefView
	EnvVars    []KV
	Policy     []KV
	Resources  []KV
	// Placement is shown as written: three short lists, read where Resources is.
	Placement model.PlacementSpec

	Executions []ExecutionRow
	NextCursor string

	// Cron and TimeZone back the inline schedule editor on the detail page, which is
	// the whole "turn this into a cron job" gesture: one field and one button, because
	// underneath it is only a nullable field on the spec.
	Cron        string
	TimeZone    string
	HasSchedule bool
	NextRuns    []string
	ScheduleGap string

	// NetworkPolicies says a NetworkPolicy is emitted for this job: the instance flag,
	// Server.JobNetworkPolicies, which is the only switch since migration 0029. Every sentence on this
	// page that describes what the job may reach has to be conditioned on it, not only the Egress row.
	NetworkPolicies bool

	// PromptsOnLaunch is true when the launch screen has something to ask: a parameter, or an option
	// the runtime marks promptable. It decides whether Run now goes through that screen or posts
	// straight to the launch route, and it is computed in the handler because only there is the
	// catalog in hand — the runtime's contributions are not on the definition.
	PromptsOnLaunch bool
	Notice          string
	NoticeKind      string
}

// ParameterView is one declared parameter.
type ParameterView struct {
	Name, Type, Default, Description string
	Required                         bool
	Options                          string
}

// SecretRefView is one secret pointer. There is no value field, here or anywhere.
//
// Credential and Secret are both shown: the credential is what the author picked, the
// Secret is what it resolved to. Printing only the Secret name would hide the library
// entry the rule is enforced against; printing only the credential would hide what is
// actually mounted.
type SecretRefView struct {
	Name, Credential, Secret, Key, Target, Destination string
}

// KV is a labelled value in a definition list.
type KV struct{ Key, Value string }

// ExecutionDetail is the execution page.
type ExecutionDetail struct {
	Row        ExecutionRow
	Namespace  string
	Workload   string
	Job        string
	Node       string
	Image      string
	Digest     string
	SpecHash   string
	Scheduled  string
	Archived   string
	Message    string
	Reason     string
	Parameters []KV
	// Options are the runtime flags this occurrence ran with — Ansible's --limit and friends.
	// Separate from the parameters on the page as well as in the archive: a reader asking "why did
	// this run only touch three hosts" is asking about these.
	Options []KV
	// Hosts is the per-host summary the runtime printed, or nil when it printed none.
	//
	// A pointer rather than a slice, so "no summary" and "a summary with no rows" cannot be confused
	// at the call site. Only the first is possible today; the pointer is what stops the second from
	// quietly becoming an empty table if that changes.
	Hosts *HostSummary
	// CanLaunch gates the replay button on the viewer's role, so a viewer is not shown a control the
	// guard would refuse them — the same rule the launch form itself follows.
	CanLaunch bool
	// CanDeleteJob is true for an operator while the finished Job is still in the cluster.
	CanDeleteJob bool
	// RuntimeSummarises says the runtime that produced this run declares a per-host summary, so an
	// empty table is a finding rather than a non-question. See ExpectsHosts.
	RuntimeSummarises bool
	// Pipeline is the step and task tiles above the output. Not drawn for a run with a single step.
	Pipeline PipelineView
	// Dependencies are what the installer actually put on disk, name to version.
	//
	// The answer to "which code ran on 12 March", which the definition alone cannot give: it records
	// what was asked for, and a pinned collection still pulls in its own requirements at whatever
	// version they allowed.
	Dependencies []KV
	Sections     []LogSectionView
	LogNote      string
	SourceID     string
	SourceName   string
	// RunName and RunURL are the forge run an observed runner served, when known: the page is titled
	// with it, and the scale set (SourceName) becomes the line under it.
	RunName string
	RunURL  string
	// Attempts are the runs of the same Job, oldest first, when it ran more than once: the name in the
	// address opens the newest, and these reach the others.
	Attempts []AttemptLink
	// Revision is the commit the clone actually checked out, or "" for a run that cloned nothing.
	Revision string
}

// AttemptLink is one retry of a Job, as a link.
type AttemptLink struct {
	Label, Href, Phase string
	Current            bool
}

// HostSummary is the per-host table, plus what it adds up to.
//
// The totals exist so the page can lead with one sentence — "3 unreachable, 1 failed, 12 changed" —
// before a table of two hundred rows. They are sums of what was printed and nothing more: they are
// not an outcome, and the page must not present them as one. The occurrence's phase comes from the
// pod's exit code and is rendered separately, above.
type HostSummary struct {
	Rows []HostResultRow
	// Totals across every host. Only the three worth leading with; a total for `ok` would be a
	// number nobody acts on.
	Unreachable int
	Failed      int
	Changed     int
	// The hosts behind those totals, by name, in table order. Names rather than counts because the
	// totals above count *tasks*: "1 failed" was printed above an 11-row table and still read as
	// all-clear — the reader has to find the one red cell among nine yellow ones. Naming the host
	// is the answer the reader came for. A host that is unreachable is listed there only, by the
	// same precedence as Outcome.
	UnreachableHosts []string
	FailedHosts      []string
	// Which optional columns any host actually used. A column of zeros pushes the two that matter
	// off a narrow screen.
	HasSkipped bool
	HasRescued bool
	HasIgnored bool
}

// Hosts is the row count, for the heading.
func (s *HostSummary) Hosts() int { return len(s.Rows) }

// Clean reports whether every host came back ok and unchanged.
func (s *HostSummary) Clean() bool {
	return s.Unreachable == 0 && s.Failed == 0 && s.Changed == 0
}

// Attention reports whether some host did not converge — the case the run page leads with.
func (s *HostSummary) Attention() bool {
	return len(s.UnreachableHosts) > 0 || len(s.FailedHosts) > 0
}

// HostResultRow is one host's line.
type HostResultRow struct {
	Host                                                        string
	OK, Changed, Unreachable, Failed, Skipped, Rescued, Ignored int
	// Outcome is "ok", "changed", "failed" or "unreachable" — the row's colour class.
	Outcome string
}

// LogSectionView is one container's captured output.
type LogSectionView struct {
	Container string
	IsInit    bool
	Body      string
	Lines     int
	Size      string
	// Clipped says Body is the tail of the section rather than all of it, and the page must say so:
	// a log silently missing its first half is worse than no log, because it reads as evidence that
	// something did not happen.
	Clipped bool
	// Shown is how much of the section Body is, when Clipped. RawURL is where the whole of it is.
	Shown  string
	RawURL string
}

// Badge is a runtime's visual identity: a monogram and a brand colour, both from
// catalog data.
//
// Not the language's official logo. Those are trademarks krow has no licence to
// redistribute, and an air-gapped product cannot fetch them anyway — so the colour
// carries the recognition and the letters carry the meaning. Empty Text means the
// descriptor declared none, and the UI shows nothing rather than a guess.
type Badge struct {
	Text string
	// Color is validated as strict hex by the catalog loader before it reaches here,
	// because it is interpolated into a style attribute.
	Color string
}

// Set reports whether there is a badge to render at all.
func (b Badge) Set() bool { return b.Text != "" }

// Style is the inline custom property the stylesheet reads.
func (b Badge) Style() string {
	if b.Color == "" {
		return ""
	}
	return "--badge-bg: " + b.Color
}

// RuntimeRow is one catalog entry.
type RuntimeRow struct {
	Badge                                Badge
	Name, DisplayName, Language, Version string
	Image, Digest                        string
	Deps                                 string
	Detection                            []string
	Deprecated                           bool
}

// ---------------------------------------------------------------------------
// builders
// ---------------------------------------------------------------------------

// NewDefinitionRow flattens a definition plus its derived status into a table line.
func NewDefinitionRow(d model.Definition, last *archive.Execution, stats archive.ExecutionStats, warnings []string) DefinitionRow {
	row := DefinitionRow{
		ID:          d.UID,
		Name:        d.Name,
		DisplayName: firstNonEmpty(d.Spec.DisplayName, d.Name),
		Namespace:   d.Namespace,
		Source:      describeSource(d.Spec.Code),
		Runtime:     describeRuntime(d.Spec.Runtime),
		Schedule:    describeSchedule(d.Spec.Schedule),
		Suspended:   d.Spec.Suspend,
		Description: d.Spec.Description,
		Tags:        d.Tags,
		Warnings:    warnings,
		LastPhase:   "never run",
		LastClass:   "muted",
		LastWhen:    "—",
		SuccessPct:  "—",
		Median:      "—",
		Runs7d:      "0",
		success:     -1,
	}
	if last != nil {
		row.lastAt = last.CreatedAt.UnixMilli()
		row.LastPhase = string(last.Phase)
		row.LastClass = phaseClass(last.Phase)
		row.LastWhen = relative(last.CreatedAt)
	}
	if stats.Total > 0 {
		row.Runs7d = fmt.Sprintf("%d", stats.Total)
		row.SuccessPct = fmt.Sprintf("%.0f%%", 100*float64(stats.Succeeded)/float64(stats.Total))
		row.Median = shortDuration(stats.MedianDuration)
		row.runs, row.median = stats.Total, int64(stats.MedianDuration)
		row.success = float64(stats.Succeeded) / float64(stats.Total)
	}
	return row
}

// NewExecutionRow flattens an execution into a table line.
func NewExecutionRow(e archive.Execution) ExecutionRow {
	row := ExecutionRow{
		ID:         e.ID,
		Href:       executionURL(e.JobName, e.ID),
		Definition: firstNonEmpty(e.SourceName, "(unowned)"),
		Phase:      string(e.Phase),
		PhaseClass: phaseClass(e.Phase),
		Started:    relative(e.CreatedAt),
		StartedAbs: e.CreatedAt.Format("2006-01-02 15:04:05 MST"),
		Duration:   shortDuration(time.Duration(e.DurationMS) * time.Millisecond),
		Trigger:    string(e.Trigger),
		LaunchedBy: e.LaunchedBy,
		ExitCode:   "—",
		LogState:   string(e.LogState),
		LogClass:   logClass(e.LogState),
		Pod:        e.PodName,
		Observed:   e.SourceKind == archive.SourceKindObserved,
	}
	// A runner's row is named after the run it served when its output said which — "cairn-ci" on every
	// line of an organisation-scoped scale set tells nobody which repository is building.
	if row.Observed && e.ExternalRunName != "" {
		row.Definition = e.ExternalRunName
	}
	if e.ExitCode != nil {
		row.ExitCode = fmt.Sprintf("%d", *e.ExitCode)
	}
	return row
}

func describeSource(c model.CodeSource) string {
	switch c.Kind {
	case model.CodeSourceSnippet:
		if c.Snippet != nil {
			return "snippet · " + c.Snippet.Filename
		}
		return "snippet"
	case model.CodeSourceGit:
		if c.Git != nil {
			return "git · " + shortRev(c.Git.Revision)
		}
		return "git"
	case model.CodeSourceInImage:
		return "in-image"
	}
	return string(c.Kind)
}

func describeRuntime(r model.RuntimeSelector) string {
	if r.Kind == model.RuntimeCustomImage {
		return "custom · " + shortImage(r.Image)
	}
	return r.Ref
}

func describeSchedule(s *model.ScheduleSpec) string {
	if s == nil {
		return "on demand"
	}
	if s.TimeZone == "" {
		return s.Cron
	}
	return s.Cron + " (" + s.TimeZone + ")"
}

func phaseClass(p archive.Phase) string {
	switch p {
	case archive.PhaseSucceeded:
		return "ok"
	case archive.PhaseFailed:
		return "fail"
	default:
		return "warn"
	}
}

// logClass distinguishes "we have the logs" from "they expired" from "we lost
// them". Conflating the three is how an archive starts lying about itself.
func logClass(s archive.LogState) string {
	switch s {
	case archive.LogStateStored:
		return "ok"
	case archive.LogStateTruncated, archive.LogStateExpired:
		return "warn"
	case archive.LogStateMissing, archive.LogStateFailed:
		return "fail"
	default:
		return "muted"
	}
}

func shortDuration(d time.Duration) string {
	switch {
	case d <= 0:
		return "—"
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

func relative(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func shortRev(rev string) string {
	if len(rev) > 7 {
		return rev[:7]
	}
	return rev
}

func shortImage(ref string) string {
	repo, digest, ok := strings.Cut(ref, "@")
	if !ok {
		return ref
	}
	slash := strings.LastIndex(repo, "/")
	if slash >= 0 {
		repo = repo[slash+1:]
	}
	if len(digest) > 14 {
		digest = digest[:14]
	}
	return repo + "@" + digest
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGT"[exp])
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// NavSection is one entry of the side navigation, as the breadcrumb needs it.
type NavSection struct{ Label, Href string }

// navSections maps Nav.Active to the list page a screen belongs to. The labels are the sidebar's,
// so a breadcrumb never names a section differently from the link that leads to it.
var navSections = map[string]NavSection{
	"overview":        {"Overview", "/"},
	"activity":        {"Jobs", "/executions"},
	"definitions":     {"Templates", "/jobs"},
	"schedules":       {"Schedules", "/schedules"},
	"activity-stream": {"Activity Stream", "/activity-stream"},
	"templates":       {"Presets", "/templates"},
	"repositories":    {"Repositories", "/repositories"},
	"credentials":     {"Credentials", "/credentials"},
	"inventories":     {"Inventories", "/inventories"},
	"runtimes":        {"Runtimes", "/runtimes"},
	"organisations":   {"Organisations", "/admin/organisations"},
	"accounts":        {"Accounts", "/admin/accounts"},
}

// Section is the list page this screen belongs to, for the breadcrumb.
func (n Nav) Section() (NavSection, bool) {
	s, ok := navSections[n.Active]
	return s, ok
}
