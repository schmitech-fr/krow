package ui

import (
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/auth"
	"krow/internal/krow/catalog"
	"krow/internal/krow/crd"
	"krow/internal/krow/cronspec"
	"krow/internal/krow/follow"
	"krow/internal/krow/model"
	"krow/internal/krow/oidc"
	"krow/internal/krow/port"
	"krow/internal/krow/store"
)

//go:embed assets
var assetsFS embed.FS

// Server renders the screens and owns the authoring path.
//
// It reaches the cluster only through Applier, never with a client of its own: every
// write goes through one interface that can be replaced with a stub, which is why the
// UI is testable without a cluster and why "what happens when there is no cluster" is
// answered in exactly one place.
type Server struct {
	Defs    *store.Store
	Arc     ArchiveReader
	Logs    archive.LogSource
	Catalog *catalog.Loader
	Applier port.Applier

	// SSO is the OIDC provider, or nil. Nil is the ordinary state and means the login screen offers
	// the password form alone — an instance with no identity provider must not show a button that
	// leads nowhere.
	SSO *oidc.Provider
	// SSOMapping is the identity half: which claim is the username, which groups mean which role.
	// Ignored when SSO is nil.
	SSOMapping SSOConfig
	// SSOLabel is the sign-in button's text, e.g. "Sign in with Okta". The operator's own word for
	// their provider, because "Sign in with SSO" is a phrase nobody's internal documentation uses.
	SSOLabel string
	// Secrets is the write-only secret path (option B). Never nil: when the flag is
	// off it is a refusing implementation, so there is no nil check at the call site
	// and no way to accidentally skip the refusal.
	Secrets port.SecretWriter
	// MaxActiveDeadline caps how long an emitted job may run, in seconds. Zero means no cap.
	//
	// It is also *applied* when a job names no timeout — see capActiveDeadline for why a ceiling that only
	// refused larger explicit values would not be a ceiling at all.
	MaxActiveDeadline int64

	// Activity is the Activity Stream's store: every change made through krow, recorded by the guard.
	// Nil records nothing.
	Activity ActivityLog

	// Live follows a run in progress, for the screen a launch redirects to.
	//
	// Nil is supported and means the launch flow behaves as it did before: a redirect to the definition
	// rather than to a stream. Nothing depends on it — a pod already created finishes whatever happens to
	// krow, which is what keeps a live view a window rather than a wire.
	Live port.LiveLogs
	// liveStreams caps how many runs may be followed at once across the instance. Built on first use, so a
	// Server literal in a test needs nothing.
	liveStreams *auth.Gate
	liveOnce    sync.Once

	// SecretsPresent lists which of krow's Secrets exist, for the library's drift report and the
	// definition page's derived status.
	//
	// Metadata only: the implementation returns names, never values. Nil is supported and makes the
	// screen say it could not check — which must never be rendered as "the library is clean".
	SecretsPresent port.SecretInventory

	// Inspector reads back what the cluster holds for a definition — the CronJob's existence, its
	// spec-hash annotation, its field managers — for the derived status on the definition page.
	//
	// Nil is supported (no cluster attached) and renders as "could not check", the same honesty
	// rule as SecretsPresent: absence of a checker is not evidence of absence of drift.
	Inspector port.WorkloadInspector

	// Active lists the runs in progress, read from the cluster. Nil with no cluster attached. Read
	// only through activeRuns, which applies the reader's scope.
	Active port.ActiveRuns
	// Runners lists ARC's runner pods in progress in RunnerNamespace, for an unrestricted reader only.
	// Nil, or an empty namespace, shows none.
	Runners port.ActiveRunners
	// LiveRunners reads one runner pod in progress. Nil means a running runner has no page of its own.
	LiveRunners     port.LiveRunners
	RunnerNamespace string

	// Materialiser mirrors the library into the cluster as ConfigMaps.
	Materialiser port.Materialiser
	// RepoSync starts a repository's sync Job, and RepoVars reads what it wrote: a repository's
	// host_vars and group_vars, for the inventory screens. Both nil-able — the screens then show every
	// repository as not synced.
	RepoSync RepoSyncer
	RepoVars RepoVarsReader
	// Watcher is the archiving watcher, for the overview's recording badge only. Nil is a
	// supported state and is reported as "not wired" rather than as healthy: every figure on
	// that screen is downstream of this component, so a build without one must say so.
	Watcher RecordingReporter

	// JobServiceAccounts are the ServiceAccounts a job may run under besides the default one, which is
	// always allowed. The operator's list (--job-service-accounts, the chart's jobs.serviceAccounts),
	// checked by checkServiceAccount on every save; empty is the ordinary state and allows the default
	// alone.
	JobServiceAccounts []string
	// RepoSyncServiceAccount is the repository sync Job's account, in the same namespace as the jobs.
	// Refused as a job's account even when JobServiceAccounts lists it: it may write a repository's
	// variables ConfigMap, and a job holding it could rewrite what the inventory screens show. Empty
	// refuses nothing extra.
	RepoSyncServiceAccount string

	// Notifier is the configured notification targets, for the authoring form.
	//
	// The form offers a picker over the names and refuses one that is not configured — at the
	// form, rather than at the first failed run. Nil means no targets, which the form says plainly
	// instead of offering a policy that would silently notify nobody.
	Notifier TargetSource

	// WebhookSecret authenticates a forge delivery: an HMAC-SHA256 over the request body, verified
	// by Guard before any handler runs.
	//
	// **Empty refuses every delivery.** That is fail-closed rather than "no secret expected, so no
	// check": the route creates Jobs, and an endpoint that runs code for anyone who discovers its
	// URL is the worst thing this product could ship. It is krow's own configuration credential,
	// from the environment like the bootstrap password — never a library credential, which krow
	// would have to read a secret value to use.
	WebhookSecret string

	// HostKeys scans a host for its SSH host keys, for the credential form.
	//
	// **Nil is fully supported** and has the same standing as a nil HostKeys: the credential form then
	// offers no Scan hosts control and says known_hosts has to be pasted, which is how it worked
	// before this existed. Nothing outside the authoring form may call it — a job
	// verifies host keys against what was stored when its credential was registered, and a scan on
	// the path of a running job would be trust-on-first-use wearing verification's clothes.
	HostKeys port.HostKeyScanner

	// Identity is the accounts half. **Nil disables authentication entirely**, which is a
	// supported mode: an install already behind an authenticating proxy has no reason to grow a
	// second login. When it is nil, Guard passes every request through and the product behaves
	// as it did before identity existed — so a deployment that means to be protected must check
	// that it is, which is what the startup log line and /debug/info are for.
	Identity IdentityStore
	// Auth configures the cookie and the login screen.
	Auth AuthConfig
	// Throttle rate-limits sign-in. Never nil when Identity is set; the composition root wires
	// one, and a nil throttle with identity enabled is refused at startup rather than treated
	// as "no limit".
	Throttle *auth.Throttle
	// Gate bounds how many passwords are hashed at once. Unkeyed, which is the point: a keyed
	// throttle cannot limit total CPU because the attacker chooses the keys. Never nil when
	// Identity is set.
	Gate *auth.Gate

	// Diagnostics is the body of /debug/info, supplied by the composition root because it
	// reports on things the UI cannot see: the kubeconfig source, the schema versions, the
	// watcher.
	//
	// The *route* lives here rather than in cmd/krow for one reason, and it is a security one:
	// routePolicies must remain a complete description of the mux, and a route registered
	// elsewhere could not appear in it. /debug/info discloses paths, the apiserver host and the
	// jobs namespace, so it is an admin route — which was audit finding SEC-5, open until this
	// existed.
	Diagnostics http.HandlerFunc
	// ProjectRefusals and InventoryRefusals report the custom resources the two library reconcilers
	// would not store.
	//
	// **Nil is the ordinary state** — an instance without --crd has no reconciler and therefore no
	// refusals — and it renders as nothing at all rather than as "none".
	//
	// Two fields rather than one reporter carrying a kind, because the *screens* are what differ:
	// a refused repository belongs above the Repositories table and nowhere else. One field per
	// screen means no screen can list another kind's refusals, and a screen with no reconciler
	// behind it renders nothing rather than "none refused" — which from a component that is not
	// running would be a reassurance nobody checked.
	ProjectRefusals   RefusalReporter
	InventoryRefusals RefusalReporter

	// JobNetworkPolicies mirrors emit.Builder.NetworkPolicies, so the screens can tell the truth
	// about what is enforced rather than about what was chosen.
	//
	// It is here rather than derived, because the UI has no emitter: the composition root owns the
	// decision and both halves have to be told. False is the default, and false is the state where
	// the screens have work to do — a page printing "dns-only" over a job with unrestricted egress
	// is the one failure this product is least willing to ship.
	//
	// It is the only switch: an organisation used to be able to require policies on its own, and that
	// override went with migration 0029. What it does not say is whether a given job's policy is in the
	// cluster — the derived status checks that (audit SEC-19).
	JobNetworkPolicies bool

	// AllowSecretCreation drives the credential form. With it off there is no form at all
	// and the screen says why: a credential exists only if krow created the Secret behind
	// it, so an instance that cannot write one cannot register one.
	AllowSecretCreation bool

	// DefaultNamespace pre-fills the new-job form.
	DefaultNamespace string
	// DefaultOrganisation owns what is created when nothing could have been chosen.
	//
	// The organisation *id*, not its name — the column holds an id, and `model.DefaultOrganisation`
	// is a name. The composition root ensures that row exists on every start and puts its id here,
	// which is why no create path has to check it back.
	//
	// It exists for one case: authentication off, where there is no identity model, no picker, and no
	// value in the POST. Writing "" there was a real defect rather than a harmless zero value — no
	// scope admits "", so the rows became invisible the day somebody switched authentication on.
	// Empty here is the pre-wiring fallback and means "keep the old behaviour", so a Server built
	// without a store cannot be made to refuse every save.
	DefaultOrganisation string
	// ClusterNote is shown on every authoring screen when writes cannot reach a
	// cluster. Empty when they can. A Run button that silently does nothing is worse
	// than no Run button, so the reason is stated before the user presses it.
	ClusterNote string

	CatalogDir string
	Demo       bool
	Logger     *slog.Logger

	// now is injectable so the schedule preview is testable.
	now func() time.Time
}

// Now is the clock, defaulting to the wall clock.
func (s *Server) Now() time.Time {
	if s.now == nil {
		return time.Now()
	}
	return s.now()
}

// ArchiveReader is the read side of the archive the UI needs.
//
// The last two methods are the batched forms, and they are on this interface rather than on
// archive.ExecutionReader because they exist for one screen: the definitions list needs a
// summary per definition, and asking for it one definition at a time made the cost of that
// page grow with the number of jobs a user has.
// RefusalReporter is a per-object reconciler, seen from a screen. All three implement it.
//
// An interface with one method because the UI must not import the CRD machinery to render a list of
// names and sentences — and because nil then means "no reconciler", which is a state this product
// has by default and has to render honestly.
type RefusalReporter interface {
	Refused() []crd.Refusal
}

type ArchiveReader interface {
	Get(ctx context.Context, id string) (archive.Execution, error)
	List(ctx context.Context, q archive.ExecutionQuery) (archive.ExecutionPage, error)
	Stats(ctx context.Context, kind archive.SourceKind, key string, since time.Time) (archive.ExecutionStats, error)
	// StatsBySource and LatestBySource answer for many keys in one query each. A key with no
	// executions is absent from the result rather than zeroed, because "never run" and "ran
	// nothing in the window" are the same thing to display.
	StatsBySource(ctx context.Context, kind archive.SourceKind, keys []string, since time.Time) (map[string]archive.ExecutionStats, error)
	LatestBySource(ctx context.Context, kind archive.SourceKind, keys []string) (map[string]archive.Execution, error)
}

// Routes returns the UI mux. Go 1.22+ pattern routing, no third-party router.
//
// Every mutation is a POST. Not because of REST, but because a GET that changes state
// is a GET a browser prefetcher, a link checker or a bookmark will eventually fire on
// its own — and one of these mutations creates a Job.
func (s *Server) Routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("GET /assets/", http.StripPrefix("/assets/", s.assets()))
	// Browsers request /favicon.ico on their own, whatever the <link> tags say, and a 404 for it
	// lands in the access log of every page view. Served from the same embedded bytes rather than
	// redirected, so it costs one response instead of two.
	mux.Handle("GET /favicon.ico", http.StripPrefix("/", s.assets()))
	// The overview is the landing screen. Jobs keep their own URL rather than sharing "/", so a
	// link to the list stays a link to the list.
	mux.HandleFunc("GET /{$}", s.dashboard)
	mux.HandleFunc("GET /jobs", s.definitions)
	mux.HandleFunc("GET /executions", s.activity)
	// The paging fragment. Under "-" because every other segment after /executions/ is a Job's
	// name, and a DNS label cannot be "-": a fragment at /executions/rows would hide a Job called
	// rows behind it.
	mux.HandleFunc("GET /executions/-/rows", s.activityRows)
	// The sidebar's count of runs in progress, polled by every page.
	mux.HandleFunc("GET /executions/-/running", s.runningBadge)
	mux.HandleFunc("GET /schedules", s.schedules)
	mux.HandleFunc("GET /activity-stream", s.activityStream)

	// The addresses before URLs carried names. GET only — see moved.
	mux.HandleFunc("GET /definitions", moved(definitionsMoved))
	mux.HandleFunc("GET /definitions/{rest...}", moved(definitionsMoved))
	mux.HandleFunc("GET /activity", moved(func(*http.Request) string { return "/executions" }))
	mux.HandleFunc("GET /activity/rows", moved(func(*http.Request) string { return "/executions/-/rows" }))

	// The Runners screen: ARC's ephemeral runner pods, as the archiving watcher observed them.
	// A GET and read-only, because krow neither creates nor deletes these pods — a button here
	// would claim an authority over ARC that this product deliberately does not have.
	mux.HandleFunc("GET /runners", runnersMoved("/executions"))
	mux.HandleFunc("GET /runners/rows", runnersMoved("/executions/-/rows"))

	// "new" is a route and not a job: the save refuses the name, so the literal can never hide one.
	mux.HandleFunc("GET /jobs/new", s.newDefinition)
	mux.HandleFunc("POST /jobs", s.createDefinition)
	// The job templates. Read-only: Use is a link to GET /jobs/new?template=<name>, which renders
	// a form and writes nothing, so a template can produce a job only through the POST above.
	mux.HandleFunc("GET /templates", s.templates)
	// Fragment endpoints for the form: blank rows and the schedule preview. Both are
	// pure renderers with no store access, so they cannot mutate anything.
	mux.HandleFunc("GET /form/rows/{kind}", s.formRow)
	mux.HandleFunc("GET /form/secrets", s.formSecrets)
	mux.HandleFunc("GET /form/schedule-preview", s.schedulePreview)
	// The git panel, re-rendered when a repository is picked from the library. A GET: it
	// reads the library and renders, and changes nothing.
	//
	// It is also the one route that makes *krow* reach a third party, which used to be a POST for
	// exactly that reason — a GET is fired by prefetchers and reachable cross-site, so a GET that
	// fetches on the server's behalf is a GET somebody else can aim. What makes it safe here is
	// that nothing about the request chooses the target: the forge is asked about a repository
	// already registered in the library, at the branch that library row declares. The worst a
	// forged request achieves is a repeated lookup of something this instance already knows, and
	// it needs an author's session to achieve it (SameSite=Lax, plus the guard's role check).
	mux.HandleFunc("GET /form/git-source", s.gitSource)
	// The runtime's own controls — its options and the credentials it takes — re-rendered when the
	// runtime picker changes. A GET for the same reason: it reads the catalog and the library, and
	// changes nothing.
	mux.HandleFunc("GET /form/runtime-extras", s.formRuntimeExtras)

	// Single sign-on. A POST to begin — it sets a cookie and makes krow issue an outbound request,
	// which a prefetcher must not be able to trigger — and a GET to finish, because that is where
	// the provider sends the browser. Nothing the callback reads is trusted on its own: the state is
	// compared against the cookie and the code is spent once at the token endpoint.
	mux.HandleFunc("POST /login/sso", s.startSSO)
	mux.HandleFunc("GET /login/sso/callback", s.completeSSO)

	// The forge webhooks. Signature-authenticated rather than session-authenticated — see
	// policy.signed in guard.go, which verifies before these handlers are reached.
	//
	// One route per engine and not one route with an {engine} parameter, so the authorisation table
	// still names every reachable path: a parameterised segment would make "which forges may post
	// here" a runtime question rather than a reviewable list.
	mux.HandleFunc("POST /hooks/github/{definition}", s.githubHook)
	mux.HandleFunc("POST /hooks/gitlab/{definition}", s.gitlabHook)
	mux.HandleFunc("POST /hooks/bitbucket/{definition}", s.bitbucketHook)

	mux.HandleFunc("GET /executions/{id}/logs/{container}", s.rawLog)
	// A job by name — or by id, which byJob resolves the same way. See urls.go.
	mux.HandleFunc("GET /jobs/{name}", s.job)
	mux.HandleFunc("POST /jobs/{name}", s.byJob(s.updateDefinition))
	mux.HandleFunc("GET /jobs/{name}/edit", s.byJob(s.editDefinition))
	mux.HandleFunc("GET /jobs/{name}/rows", s.byJob(s.definitionRows))
	mux.HandleFunc("GET /jobs/{name}/launch", s.byJob(s.launchForm))
	// The live view became the run's own page, /executions/<Job name>: the address before it moves there.
	mux.HandleFunc("GET /jobs/{name}/live", liveMoved)
	mux.HandleFunc("POST /jobs/{name}/launch", s.byJob(s.launch))
	mux.HandleFunc("POST /jobs/{name}/cancel", s.byJob(s.cancel))
	mux.HandleFunc("POST /jobs/{name}/delete-run", s.byJob(s.removeFinished))
	mux.HandleFunc("POST /jobs/{name}/schedule", s.byJob(s.setSchedule))
	mux.HandleFunc("POST /jobs/{name}/suspend", s.byJob(s.setSuspend))
	mux.HandleFunc("POST /jobs/{name}/notify", s.byJob(s.setNotify))
	mux.HandleFunc("POST /jobs/{name}/delete", s.byJob(s.deleteDefinition))

	// The two things a user registers before authoring a job. AWX's Project and Credential,
	// minus AWX's subsystems.
	//
	// One noun per URL, because the URL is the screen in this product: these were all under
	// /library, which was the code's name for the grouping and not a word anybody was looking
	// for. Nothing is registered under the old paths and no redirect exists for them — see
	// newProject for why moving them was worth the one rule it breaks.
	mux.HandleFunc("GET /inventories", s.inventories)
	mux.HandleFunc("GET /inventories/new", s.newInventory)
	mux.HandleFunc("POST /inventories", s.createInventory)
	// A POST although it stores nothing, because it opens outbound TCP connections to addresses
	// that came out of a form. "Every mutation is a POST" is about what a prefetcher may fire, and
	// a GET that dials sixty-four hosts is exactly that.
	mux.HandleFunc("POST /inventories/keyscan", s.inventoryKeyscan)
	mux.HandleFunc("GET /inventories/{id}/edit", s.editInventory)
	mux.HandleFunc("GET /inventories/{id}/hosts/{host}", s.hostVars)
	mux.HandleFunc("POST /inventories/{id}", s.updateInventory)
	mux.HandleFunc("POST /inventories/{id}/delete", s.deleteInventory)

	// The forges this instance talks to, and the endpoints they talk to it on. Instance
	// configuration rather than a tenant object, so the writes are admin — see routePolicies.

	mux.HandleFunc("GET /repositories", s.repositories)
	mux.HandleFunc("GET /repositories/new", s.newProject)
	// A POST for the same reason as the inventory scan: it opens an outbound TCP connection to an
	// address that came out of a form, and a GET that dials a host is one a prefetcher will fire.
	mux.HandleFunc("POST /repositories/keyscan", s.projectKeyscan)
	mux.HandleFunc("POST /repositories", s.createProject)
	mux.HandleFunc("GET /repositories/{id}", s.projectDetail)
	mux.HandleFunc("GET /repositories/{id}/edit", s.editProject)
	mux.HandleFunc("POST /repositories/{id}/sync", s.syncRepository)
	mux.HandleFunc("POST /repositories/{id}", s.updateProject)
	mux.HandleFunc("POST /repositories/{id}/delete", s.deleteProject)
	mux.HandleFunc("GET /repositories/{name}/run", s.quickRunForm)
	mux.HandleFunc("POST /repositories/{name}/run", s.quickRun)
	mux.HandleFunc("GET /credentials", s.credentials)
	mux.HandleFunc("GET /credentials/new", s.newCredential)
	mux.HandleFunc("POST /credentials", s.createCredential)
	mux.HandleFunc("GET /credentials/fields", s.credentialFields)
	mux.HandleFunc("GET /credentials/{id}/edit", s.editCredential)
	mux.HandleFunc("POST /credentials/{id}", s.updateCredential)
	mux.HandleFunc("POST /credentials/{id}/delete", s.deleteCredential)

	mux.HandleFunc("GET /executions/{ref}", s.execution)
	// The output of a run in progress, as an event stream. Its own route because the page is HTML a
	// browser can bookmark and reload, and the stream is what stays open — one route serving both would
	// mean a reload re-entering the stream rather than the page.
	mux.HandleFunc("GET /executions/{ref}/stream", s.liveRun)
	mux.HandleFunc("GET /executions/{ref}/pipeline", s.pipelineTiles)
	mux.HandleFunc("GET /executions/{ref}/steps/{container}", s.stepLog)
	mux.HandleFunc("GET /runtimes", s.runtimes)
	mux.HandleFunc("GET /runtimes/custom", s.customRuntime)

	// Identity. Registered unconditionally even when authentication is off, so the route set is
	// the same in both modes and routePolicies stays a complete description of the mux —
	// TestEveryRouteHasAnExplicitPolicy compares the two, and a conditional registration would
	// make that comparison depend on configuration.
	mux.HandleFunc("GET /login", s.loginForm)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("GET /account", s.accountPage)
	mux.HandleFunc("POST /account/password", s.changeOwnPassword)

	mux.HandleFunc("GET /admin/accounts", s.adminAccounts)
	mux.HandleFunc("POST /admin/accounts", s.createAccount)
	mux.HandleFunc("POST /admin/accounts/{id}", s.updateAccount)
	mux.HandleFunc("POST /admin/accounts/{id}/password", s.resetPassword)
	mux.HandleFunc("POST /admin/accounts/{id}/delete", s.deleteAccount)
	mux.HandleFunc("GET /admin/organisations", s.adminOrganisations)
	mux.HandleFunc("POST /admin/organisations", s.createOrganisation)
	mux.HandleFunc("POST /admin/organisations/{id}/delete", s.deleteOrganisation)
	mux.HandleFunc("POST /admin/organisations/{id}/members", s.setMember)
	mux.HandleFunc("POST /admin/organisations/{id}/members/{account}/delete", s.removeMember)

	mux.HandleFunc("GET /debug/info", s.diagnostics)

	// The read-only JSON API. See api.go: the same guard, the same scope, nothing written.
	mux.HandleFunc("GET /api/v1/jobs", s.apiJobs)
	mux.HandleFunc("GET /api/v1/executions", s.apiExecutions)
	mux.HandleFunc("GET /api/v1/executions/{ref}/logs", s.apiExecutionLogs)
	mux.HandleFunc("GET /api/v1/repositories", s.apiRepositories)
	mux.HandleFunc("GET /api/v1/credentials", s.apiCredentials)
	mux.HandleFunc("GET /api/v1/inventories", s.apiInventories)
	mux.HandleFunc("GET /api/v1/runtimes", s.apiRuntimes)
	return mux
}

func (s *Server) assets() http.Handler {
	sub, err := fsSub(assetsFS, "assets")
	if err != nil {
		panic("ui: embedded assets missing: " + err.Error())
	}
	fileServer := http.FileServerFS(sub)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Two kinds of request reach here, and only one of them may be cached hard.
		//
		// Pages link assets through AssetURL, which appends a content fingerprint: that URL
		// names exact bytes, so it can be immutable and never revalidated. A rebuilt binary
		// serves a different URL and is picked up on the next ordinary reload.
		//
		// A request without the fingerprint — someone typing /assets/app.css, or a page from
		// before this existed — names "whatever is current", which is precisely the thing
		// that must not be pinned. A one-hour cache on that URL cost real debugging time
		// here: new HTML against a stylesheet the browser refused to re-fetch, with a hard
		// reload as the only cure and no way to guess it.
		if r.URL.Query().Get("v") != "" {
			w.Header().Set("cache-control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("cache-control", "no-cache")
		}
		fileServer.ServeHTTP(w, r)
	})
}

func (s *Server) nav(r *http.Request, title, active string) Nav {
	n := Nav{Title: title, Active: active, Demo: s.Demo, ClusterNote: s.ClusterNote, Path: r.URL.Path}
	if s.Identity == nil {
		// Authentication disabled: no token to embed and nothing to show in the chrome. Guard
		// lets everything through in this mode, so Nav.Can must agree — see its comment.
		return n
	}
	n.AuthEnabled = true
	n.Principal = PrincipalFrom(r.Context())
	n.CSRF = s.CSRFToken(r)
	return n
}

// definitions is the landing page: every definition plus its derived status.
//
// The status — last run, success rate, warnings — is recomputed here on every
// request and never stored. That is the point: if it were persisted it would be
// product state that has to be kept correct, and a stale badge is worse than a
// computed one.
func (s *Server) definitions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	defs, err := s.Defs.List(ctx, "", s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// Filtered here, immediately after the scoped read and before anything else looks at the set.
	// That order is the same one filterExecutions keeps and for the same reason: a filter may only
	// narrow what the reader could already see, and doing it first means every step below is working
	// inside that set rather than being trusted to.
	//
	// It also means the two archive reads below are issued for the filtered keys only, so searching
	// makes this screen cheaper rather than more expensive.
	f := s.definitionFilter(r)
	families := s.runtimeFamilyIndex()
	// The labels in use, read before the filter narrows the set: the choices must not shrink to the one
	// already chosen.
	var labels []string
	for _, d := range defs {
		labels = append(labels, d.Tags...)
	}
	slices.Sort(labels)
	labels = slices.Compact(labels)
	if f.Active() {
		kept := defs[:0]
		for _, d := range defs {
			if f.Matches(d, families.Of) {
				kept = append(kept, d)
			}
		}
		defs = kept
	}
	since := time.Now().Add(-7 * 24 * time.Hour)

	// Two queries for the whole page, not two per definition. This used to be a loop issuing
	// both reads per row, so the cost of the most-visited screen grew with the number of jobs
	// someone had — the thing users add most.
	keys := make([]string, 0, len(defs))
	for _, d := range defs {
		keys = append(keys, d.UID)
	}
	latest, err := s.Arc.LatestBySource(ctx, archive.SourceKindDefinition, keys)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	stats, err := s.Arc.StatsBySource(ctx, archive.SourceKindDefinition, keys, since)
	if err != nil {
		s.fail(w, r, err)
		return
	}

	rows := make([]DefinitionRow, 0, len(defs))
	for _, d := range defs {
		var last *archive.Execution
		if e, ok := latest[d.UID]; ok {
			// Copied into a local so the pointer does not alias the map's value across
			// iterations.
			e := e
			last = &e
		}
		row := NewDefinitionRow(d, last, stats[d.UID], s.warnings(d))
		row.Badge = s.badgeFor(d.Spec.Runtime)
		rows = append(rows, row)
	}
	table := newTable("/jobs", r.URL.Query(), jobColumns)
	sortJobs(rows, table.Sort)
	notice, noticeKind := outcomeNotice(r.URL.Query())
	view := DefinitionsView{
		Rows:       rows,
		Labels:     labels,
		Table:      table,
		Notice:     notice,
		NoticeKind: noticeKind,
		Filter:     f,
		Runtimes:   families.Options,
		Filtered:   f.Active(),
	}
	s.render(w, r, NextDefinitionsPage(s.navRunning(r, "Templates", "definitions"), view))
}

// warnings is the derived-status placeholder until the informers land: it reports
// only what can be known without a cluster. Everything it will eventually add —
// drift, missing secrets, a contested field manager — is computed from the informer
// caches at read time, never persisted.
func (s *Server) warnings(d model.Definition) []string {
	var out []string
	if d.Spec.Dependencies.CacheClaim != "" && d.Spec.Schedule != nil &&
		d.Spec.Schedule.ConcurrencyPolicy == model.AllowConcurrent {
		out = append(out, "cache + concurrent")
	}
	return out
}

func (s *Server) activity(w http.ResponseWriter, r *http.Request) {
	// The runner pods ARC ran: their own view, filters and admin-only rule — see runners.go.
	if r.URL.Query().Get("source") == activitySourceRunners {
		s.runners(w, r)
		return
	}
	f := s.activityFilter(r)
	table := newTable("/executions", r.URL.Query(), executionColumns)
	q, err := s.filterExecutions(r, archive.ExecutionQuery{Limit: 50, Order: executionOrder(table.Sort)}, f)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	page, err := s.Arc.List(r.Context(), q)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	v := ActivityView{
		Rows:        toRows(page.Items),
		NextCursor:  page.NextCursor,
		Endpoint:    activityRowsEndpoint(f, table.Sort),
		Filter:      f,
		Table:       table,
		Runtimes:    s.runtimeFamilyIndex().Options,
		Filtered:    f.Active(),
		ShowSources: s.mayReadObservedRuns(r),
	}
	s.render(w, r, NextActivityPage(s.navRunning(r, "Jobs", "activity"), v))
}

func (s *Server) activityRows(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("source") == activitySourceRunners {
		s.runnerRows(w, r)
		return
	}
	// The filter is re-read from this request rather than remembered between them. Paging state on the
	// server would be state on the critical path of a screen, and it goes stale the moment two tabs are
	// open: page 2 of one filter arriving in the table of another.
	f := s.activityFilter(r)
	sort := executionColumns.parse(r.URL.Query())
	q, err := s.filterExecutions(r, archive.ExecutionQuery{
		Limit: 50, Cursor: r.URL.Query().Get("cursor"), Order: executionOrder(sort),
	}, f)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	page, err := s.Arc.List(r.Context(), q)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// The fragment follows the skin of the page that asked for it: the cookie travels with the request.
	s.render(w, r, NextExecutionRows(s.nav(r, "", ""), toRows(page.Items), page.NextCursor, activityRowsEndpoint(f, sort)))
}

// withCursor appends the cursor to a paging endpoint that may already carry a query.
//
// One function so there is one place that knows the answer, called from the template. The endpoint used to
// be a bare path and the template used to write "?cursor=", which was correct for exactly as long as no
// endpoint had a query of its own.
func withCursor(endpoint, cursor string) string {
	sep := "?"
	if strings.Contains(endpoint, "?") {
		sep = "&"
	}
	return endpoint + sep + "cursor=" + url.QueryEscape(cursor)
}

// activityRowsEndpoint is the paging URL with the filter already in it.
//
// Assembled here, in Go, rather than by concatenating in the template: the cursor is appended to this string
// by ExecutionRows, and a template that had to decide between "?" and "&" would get it wrong on the day
// somebody adds the second filter — which is the day the bug is invisible, because a dropped filter still
// returns rows.
//
// The sort travels with it for the same reason the filter does: page 2 of "longest first" fetched in the
// default order would splice a different list onto the first page.
func activityRowsEndpoint(f ActivityFilter, sort SortState) string {
	v, _ := url.ParseQuery(f.Query())
	if sort != executionColumns.parse(nil) {
		v.Set("sort", sort.Key)
		v.Set("order", map[bool]string{false: "asc", true: "desc"}[sort.Desc])
	}
	if q := v.Encode(); q != "" {
		return "/executions/-/rows?" + q
	}
	return "/executions/-/rows"
}

func (s *Server) definition(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	d, err := s.Defs.Get(ctx, id, s.scope(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	page, err := s.Arc.List(ctx, archive.ExecutionQuery{
		SourceKind: archive.SourceKindDefinition, SourceKey: id, Limit: 50,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	stats, err := s.Arc.Stats(ctx, archive.SourceKindDefinition, id, time.Now().Add(-7*24*time.Hour))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var last *archive.Execution
	if len(page.Items) > 0 {
		last = &page.Items[0]
	}

	row := NewDefinitionRow(d, last, stats, s.warnings(d))
	row.Badge = s.badgeFor(d.Spec.Runtime)
	// The flag says whether a policy is emitted; whether this job's policy is actually in the cluster is
	// the derived status's question, and the egress line is restated below if it is not.
	detail := buildDefinitionDetail(d, row, s.JobNetworkPolicies)
	detail.Executions = toRows(page.Items)
	detail.NextCursor = page.NextCursor
	detail.TimeZone = "UTC"
	if sc := d.Spec.Schedule; sc != nil {
		detail.HasSchedule = true
		detail.Cron = sc.Cron
		if sc.TimeZone != "" {
			detail.TimeZone = sc.TimeZone
		}
		// Computed for display on every read, never stored: nothing triggers on it, and
		// a persisted "next run" is a value that goes stale the moment the schedule
		// changes anywhere else.
		if sched, err := cronspec.Parse(sc.Cron, sc.TimeZone); err == nil {
			for _, t := range sched.Next(s.Now(), 3) {
				detail.NextRuns = append(detail.NextRuns, t.Format("Mon 2 Jan 15:04 MST"))
			}
			detail.ScheduleGap = sched.Describe(s.Now())
		}
	}
	// The choices are read only to name the owner. The picker itself is on the edit form; here the list is
	// the lookup table that turns an id into the name a person recognises.
	//
	// No choices means the concept does not apply to this reader — authentication off, or no organisations —
	// and the line is then left empty so the page omits it. It used to render `labelOf` unconditionally, which
	// on an install with authentication off put a bare `org00000000000000000000DEF` on the screen: the id of a
	// thing that install has no way to see, name or change.
	if choices := s.organisationChoices(r); len(choices) > 0 {
		detail.OrganisationLabel = labelOf(choices, d.Organisation)
	}

	detail.BehindRepository = s.behindRepository(ctx, r, d)
	findings, unchecked := s.derivedStatus(ctx, d)
	detail.ClusterFindings = findings
	if slices.Contains(findings, networkPolicyMissing) {
		// The egress line was written from the flag; the cluster has just contradicted it, and the line
		// is the one somebody auditing this job's network reads.
		detail.markPolicyMissing(d.Spec)
	}
	if len(unchecked) > 0 {
		detail.ClusterUnchecked = "Could not check: " + strings.Join(unchecked, "; ") + "."
	}
	// Clean is earned, not assumed: only when something was checkable, everything checkable was
	// checked, and nothing was found.
	detail.ClusterClean = len(findings) == 0 && len(unchecked) == 0 &&
		(d.Spec.Schedule != nil || len(d.Spec.SecretRefs) > 0 ||
			(d.Spec.Code.Git != nil && d.Spec.Code.Git.CredentialsSecret != ""))

	// Whether the launch screen has anything to ask, answered by the view that screen is built from
	// rather than by counting parameters here — the two must agree, and one of them already knows.
	prompt := NewLaunchView(d, s.contributionsOf(d))
	detail.PromptsOnLaunch = len(prompt.Params) > 0 || len(prompt.Options) > 0
	detail.SurveyOptions = prompt.Options
	detail.Tab = jobTab(r.URL.Query().Get("tab"))
	if d.Spec.Trigger.Configured() {
		detail.Trigger = describeTrigger(d.Spec.Trigger)
	}
	if s.WebhookSecret != "" {
		for _, e := range model.ForgeEngines() {
			detail.HookURLs = append(detail.HookURLs, "/hooks/"+string(e)+"/"+d.Name)
		}
	}
	detail.NotifyWhen, detail.NotifyTarget = string(d.Spec.Notify.When), d.Spec.Notify.TargetName()
	detail.NotifyWhens, detail.NotifyTargets = s.notifyChoices()
	if detail.Tab == tabManifest {
		detail.Manifest, detail.ManifestNote = s.renderManifest(ctx, d)
	}

	detail.Notice, detail.NoticeKind = outcomeNotice(r.URL.Query())
	s.render(w, r, NextDefinitionPage(s.navRunning(r, d.Name, "definitions"), detail))
}

// behindRepository is the tooltip of the template's "Behind repository" badge, or "" when it is in step.
// A repository the reader cannot see, or cannot be read, says nothing: the template page is not where a
// library read failure is reported, and the badge must never claim what it could not check.
func (s *Server) behindRepository(ctx context.Context, r *http.Request, d model.Definition) string {
	g := d.Spec.Code.Git
	if d.Spec.Code.Kind != model.CodeSourceGit || g == nil || g.ProjectRef == "" || g.Pinned {
		return ""
	}
	p, err := s.Defs.GetProjectByName(ctx, d.Namespace, g.ProjectRef, s.scope(r))
	if err != nil {
		return ""
	}
	behind, reason := follow.Behind(d.Spec, p)
	if !behind {
		return ""
	}
	kind := p.Spec.DefaultRefKind
	if kind == "" {
		kind = model.GitRefCommit
	}
	tip := fmt.Sprintf("%s: %s %s · this template: %s %s", p.Name, kind, p.Spec.DefaultRevision,
		cmp.Or(g.RefKind, model.GitRefCommit), g.Revision)
	if reason != nil {
		tip += " · " + reason.Error()
	}
	return tip
}

// outcomeNotice turns the redirect's query string into the confirmation line.
//
// State goes in the URL rather than in a session or a flash store: a flash message is
// server-side state whose only purpose is to survive one redirect, and this product
// keeps no state it does not need.
func outcomeNotice(q url.Values) (string, string) {
	if problem := q.Get("problem"); problem != "" {
		return "That change was refused — " + q.Get("detail"), "error"
	}
	switch q.Get("saved") {
	case "created":
		return "Template created.", "ok"
	case "updated":
		return "Changes saved.", "ok"
	case "scheduled":
		return "This job now runs on a schedule. The CronJob is the trigger from here on; " +
			"krow no longer needs to be running for it to fire.", "ok"
	case "unscheduled":
		return "The schedule is gone. This job now runs only when you press Run, " +
			"which needs krow to be up at that moment.", "ok"
	case "suspended":
		return "Disabled. kube-controller-manager honours the flag, so it stays disabled " +
			"even if krow stops.", "ok"
	case "resumed":
		return "Enabled.", "ok"
	case "notify":
		return "Notifications saved.", "ok"
	case "deleted":
		// BUG-4: deleteDefinition redirected with this and nothing rendered it, so forgetting a job looked
		// like nothing had happened — on the one screen where "did that work?" matters most, because the
		// thing you were looking at is gone and there is no other confirmation.
		return "The template is deleted. Its emitted objects are still in the cluster: krow does not " +
			"delete a CronJob as a side effect of deleting a record, because that would stop scheduled " +
			"work from a screen that says nothing about it.", "ok"
	case "moved":
		return "Moved. Only members of that organisation — and any administrator — can see this job now. " +
			"Nothing about what it does has changed: no new generation, and no manifest was touched.", "ok"
	case "project":
		return "Repository registered. It is now offered when you create a job.", "ok"
	case "project-updated":
		// The followers were re-applied by the save (package follow); a pinned template was not.
		return "Repository updated. Templates that follow it are re-applied.", "ok"
	case "project-deleted":
		return "Repository deleted. Jobs already created from it are unaffected — " +
			"choosing a repository copies its values, it does not link to them.", "ok"
	case "credential":
		return "Credential registered. krow holds the reference; it cannot read the value.", "ok"
	case "credential-updated":
		// Distinct from "credential", which says *registered*, and distinct from the rotation below.
		// An edit that reports "Credential registered." is a message that answers a question nobody
		// asked and leaves the one that was asked — did the material change? — unanswered.
		return "Changes saved. The material behind this credential was not touched: no value was " +
			"filled in, so nothing reached the cluster.", "ok"
	case "credential-rotated":
		return "Credential updated and its material replaced. The Secret was rewritten under the " +
			"same name, so every job referencing it needs no change — the next run picks the new " +
			"value up.", "ok"
	case "credential-deleted":
		if secret := q.Get("secret"); secret != "" {
			return "Credential deleted. The Secret " + secret + " is still in the cluster: " +
				"krow has no permission to delete secrets, so removing it is a kubectl away.", "warn"
		}
		return "Credential deleted.", "ok"
	case "launched":
		if job := q.Get("job"); job != "" {
			return "Launched Job " + job + ". It will appear below once the watcher archives it — " +
				"krow is not waiting for it.", "ok"
		}
		return "Launched.", "ok"
	default:
		return "", ""
	}
}

func (s *Server) definitionRows(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// Checked here even though the page that renders this fragment already checked: the fragment has its
	// own URL, so a member of one organisation could ask for another's history by id and read the runs of
	// a definition they cannot see. "The page above it checked" is the sentence that precedes every
	// missing check on an endpoint reachable on its own.
	if !s.mayReadDefinition(r, id) {
		http.Error(w, "No such job.", http.StatusNotFound)
		return
	}
	page, err := s.Arc.List(r.Context(), archive.ExecutionQuery{
		SourceKind: archive.SourceKindDefinition, SourceKey: id,
		Limit: 50, Cursor: r.URL.Query().Get("cursor"),
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// The fragment follows the skin of the page that asked for it: the cookie travels with the request.
	s.render(w, r, NextExecutionRows(s.nav(r, "", ""), toRows(page.Items), page.NextCursor, jobHere(r, "rows")))
}

// runtimeSummarises answers whether this run's runtime prints a per-host summary.
//
// Resolved through the definition and the catalog rather than stored on the row, because both are
// still the source of truth for "what is this runtime" and a copy would be a second answer that goes
// stale when a descriptor is edited. False whenever the chain breaks — the definition was deleted,
// the runtime left the catalog, it was a custom image — and false is the right answer to all three:
// krow cannot say the summary is missing if it cannot say one was ever expected.
//
// Scoped like every other read, even though the caller has already passed mayReadExecution. That
// check answers "may this run be read", which is not the same question as "may this definition be
// read", and a scoped read whose scope is widened for convenience is how the two drift apart.
func (s *Server) runtimeSummarises(r *http.Request, e archive.Execution) bool {
	if e.SourceKind != archive.SourceKindDefinition || e.SourceKey == "" {
		return false
	}
	d, err := s.Defs.Get(r.Context(), e.SourceKey, s.scope(r))
	if err != nil || d.Spec.Runtime.Kind != model.RuntimeCatalog {
		return false
	}
	rt, ok := s.Catalog.Get(d.Spec.Runtime.Ref)
	return ok && rt.Spec.Logs.HostResults != nil
}

func (s *Server) execution(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	// The one read where an unchecked answer hands over a secret. See mayReadExecution: a job can print
	// its own mounted credential and krow archives what a job prints, so reading another organisation's
	// logs is a way to obtain a credential you could never have mounted. executionByRef applies it to
	// every run it considers, by id or by name.
	//
	// Not found rather than forbidden, like every other out-of-scope read: "forbidden" confirms that the
	// run exists.
	e, attempts, byID, err := s.executionByRef(r, r.PathValue("ref"))
	if err != nil {
		// Not archived yet is the ordinary state of a run that is still going: the watcher writes the row
		// when the pod ends. The page is then the live one, rendered from the Job itself.
		if errors.Is(err, port.ErrNotFound) && s.liveRunnerPage(w, r, r.PathValue("ref")) {
			return
		}
		if errors.Is(err, port.ErrNotFound) && s.Live != nil {
			s.liveExecution(w, r, r.PathValue("ref"))
			return
		}
		s.fail(w, r, err)
		return
	}
	if byID {
		if to := s.executionCanonical(r, e); to != "" {
			http.Redirect(w, r, to, http.StatusMovedPermanently)
			return
		}
	}
	detail := buildExecutionDetail(e)
	if len(attempts) > 1 {
		for i := len(attempts) - 1; i >= 0; i-- {
			a := attempts[i]
			detail.Attempts = append(detail.Attempts, AttemptLink{
				Label:   fmt.Sprintf("%d", len(attempts)-i),
				Href:    executionURL(a.JobName, a.ID) + "?pod=" + url.QueryEscape(a.PodName),
				Phase:   string(a.Phase),
				Current: a.ID == e.ID,
			})
		}
	}
	detail.RuntimeSummarises = s.runtimeSummarises(r, e)
	detail.Pipeline = s.archivedPipeline(r, e)
	detail.CanLaunch = s.nav(r, "", "").Can(model.RoleOperator)
	detail.CanDeleteJob = detail.CanLaunch && s.jobRemains(r, e)

	switch e.LogState {
	case archive.LogStateStored, archive.LogStateTruncated:
		bundle, err := s.Logs.Bundle(ctx, e.ID)
		if err != nil {
			detail.LogNote = "Logs could not be read: " + err.Error()
			break
		}
		for _, sec := range bundle.Sections {
			rc, err := s.Logs.Open(ctx, e.ID, sec.Container)
			if err != nil {
				detail.LogNote = "Logs could not be read: " + err.Error()
				break
			}
			// The tail, not the whole thing. See maxRenderedLogBytes: reading a 32 MiB section into a
			// string per viewer costs a few hundred megabytes across three of them, and the <pre> at
			// the other end freezes the tab. What is dropped is one click away, and the page says so.
			body, clipped, err := tailOf(rc, maxRenderedLogBytes)
			rc.Close()
			if err != nil {
				detail.LogNote = "Logs could not be read: " + err.Error()
				break
			}
			text := string(body)
			detail.Sections = append(detail.Sections, LogSectionView{
				Container: sec.Container,
				IsInit:    sec.IsInit,
				Body:      text,
				Lines:     strings.Count(text, "\n"),
				Size:      humanBytes(sec.Length),
				Clipped:   clipped,
				Shown:     humanBytes(int64(len(body))),
				RawURL:    "/executions/" + url.PathEscape(e.ID) + "/logs/" + url.PathEscape(sec.Container),
			})
		}
		if e.LogState == archive.LogStateTruncated {
			detail.LogNote = "Output exceeded the 32 MiB cap: the middle was dropped, and a [krow: …] line marks where."
		}
	case archive.LogStateMissing:
		detail.LogNote = "The pod was collected before its logs could be captured. " +
			"The run itself is recorded; its output is not recoverable."
	case archive.LogStateExpired:
		detail.LogNote = "Logs for this day have passed retention and the shard file was removed."
	case archive.LogStateFailed:
		detail.LogNote = "Log capture failed: " + e.Message
	default:
		detail.LogNote = "No output was captured for this execution."
	}

	// In demo mode the reason there is no output is not a capture failure — it is that no
	// container ran. Saying so here rather than only in the nav badge is the same rule the rest
	// of the product follows: the explanation belongs next to the thing it explains, and
	// "no output was captured" would invite someone to go looking for the bug.
	if s.Demo && detail.Sections == nil {
		detail.LogNote = "Demo mode: no container ran, so there is no output. This execution was " +
			"produced by a fake kubelet and archived by the real watcher — which is what makes the " +
			"history here exercise the same code path a cluster would."
	}

	s.render(w, r, NextExecutionPage(s.nav(r, "Job", "activity"), detail))
}

func (s *Server) runtimes(w http.ResponseWriter, r *http.Request) {
	entries := s.Catalog.List()
	v := RuntimesView{
		CatalogDir: s.CatalogDir,
		// The custom-runtime tile leads to the authoring form, so it is hidden from a viewer.
		// Presentation only: Guard refuses the form itself either way.
		CanAuthor: s.nav(r, "", "").Can(model.RoleAuthor),
	}
	for _, rt := range entries {
		v.Tiles = append(v.Tiles, NewRuntimeTile(rt))
	}
	v.Table = newTable("/runtimes", r.URL.Query(), runtimeColumns)
	sortRuntimes(v.Tiles, v.Table.Sort)

	s.render(w, r, NextRuntimesPage(s.nav(r, "Runtimes", "runtimes"), v))
}

// ---------------------------------------------------------------------------

type renderer interface {
	Render(ctx context.Context, w io.Writer) error
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, c renderer) {
	w.Header().Set("content-type", "text/html; charset=utf-8")
	if err := c.Render(r.Context(), w); err != nil {
		// The status line is long gone by the time a render fails mid-stream, so
		// there is nothing to do but record it. Swallowing it silently would leave a
		// truncated page and no trace of why.
		s.Logger.Error("render page", "path", r.URL.Path, "err", err)
	}
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, port.ErrNotFound), errors.Is(err, archive.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, port.ErrConflict):
		// BUG-3: a concurrent edit reported itself as a server fault. 409 rather than 500, because the
		// remedy is the caller's — reload and retry — and 500 tells them to go and read logs for a
		// condition the product handled correctly. The single-field mutations redirect with a sentence
		// instead of reaching here at all; this is the backstop for anything that does not.
		status = http.StatusConflict
	}
	s.Logger.Error("request failed", "path", r.URL.Path, "status", status, "err", err)
	http.Error(w, http.StatusText(status), status)
}

func toRows(items []archive.Execution) []ExecutionRow {
	out := make([]ExecutionRow, 0, len(items))
	for _, e := range items {
		out = append(out, NewExecutionRow(e))
	}
	return out
}

// launchedBy is who a launch is recorded against: the signed-in account, or nothing when authentication
// is off — the run then reads "—" rather than a name nobody signed in as.
func launchedBy(r *http.Request) string {
	if p := PrincipalFrom(r.Context()); p != nil {
		return p.Account.Username
	}
	return ""
}

// actor names who did something, for a log line, and survives there being nobody.
//
// PrincipalFrom returns a nil *Principal when authentication is off — which is the default — so
// reaching through it for a username panics the request on exactly the installs that are least
// protected. A log field is never worth a 500.
//
// Every handler that logs who acted goes through this, the identity handlers and the definition
// save among them.
func actor(r *http.Request) string {
	p := PrincipalFrom(r.Context())
	if p == nil || p.Account.Username == "" {
		return "(authentication disabled)"
	}
	return p.Account.Username
}
