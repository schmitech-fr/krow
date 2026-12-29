package ui

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"io"
	"krow/internal/archive"
	"net/http"
	"net/url"
	"strings"

	"krow/internal/krow/model"
)

// Authorisation: who may reach which route, decided in one table.
//
// The shape of this file is the whole security argument, so it is worth stating before the code.
// Authorisation is *not* a check inside each handler. It is a table, applied by middleware, with
// a **fail-closed default**: a request whose route has no entry is refused as if it required
// admin, and `TestEveryRouteHasAnExplicitPolicy` fails the build if a route is registered
// without one.
//
// The alternative — `if !p.Can(...)` at the top of every handler — has one failure mode that no
// amount of care removes: a handler added later without the check. There is nothing to grep for,
// nothing fails, and the endpoint is simply open. Twenty-five handlers today, and the count only
// goes up. A table cannot be forgotten because the test enumerates the mux, not the table.

// policy is the role required to reach one route pattern.
type policy struct {
	// pattern is the exact mux pattern, so the table and the router cannot drift: the test
	// compares these strings against the registered set.
	pattern string
	// need is the minimum global role. RoleViewer means "any signed-in account".
	need model.Role
	// public marks the handful of routes reachable with no session at all.
	public bool
	// why is the sentence a reviewer reads. Present on every entry that is not the obvious
	// case, because "operator" on a launch route and "author" on an edit route is the
	// distinction the whole model exists to make.
	why string
	// signed marks a route authenticated by an HMAC over the request body instead of by a
	// session and a CSRF token.
	//
	// **Not an exception to the CSRF rule — a different mechanism.** A forge posts from its own
	// infrastructure: it has no session, and it sends neither Origin nor Referer, so the checks
	// that protect a browser form cannot apply. What replaces them is stronger for this case,
	// because it authenticates the *payload* and not merely the origin of the request.
	//
	// The verification lives in Guard rather than in the handler, and that placement is the
	// safety property: a handler cannot be reached unsigned, so a future maintainer cannot add a
	// webhook route and forget the check. With no secret configured the route refuses everything
	// — fail closed, never "accept unsigned because none was expected".
	signed bool
}

// routePolicies is the complete authorisation table.
//
// Ordered as the router registers them, so a reviewer can read the two side by side. Every entry
// is a deliberate decision; none is a default.
var routePolicies = []policy{
	// --- Public: no session required. ---
	//
	// Five routes, and each one is here for a reason that survives being questioned.
	{pattern: "GET /assets/", public: true,
		why: "the stylesheet and htmx must load on the login page itself, before any session exists"},
	{pattern: "GET /favicon.ico", public: true,
		why: "browsers fetch it unprompted, including on the login page; it is a fixed image " +
			"embedded in the binary and reveals nothing a session would protect"},
	{pattern: "GET /login", public: true,
		why: "the form"},
	{pattern: "POST /login", public: true,
		why: "the only unauthenticated write in the product; rate-limited by auth.Throttle " +
			"because it is also the only one that costs the server 600k PBKDF2 iterations"},
	{pattern: "POST /login/sso", public: true,
		why: "beginning a federated sign-in. Public for the same reason the password form is — " +
			"nobody is signed in yet — and a POST because it sets a cookie and makes krow issue an " +
			"outbound request, neither of which a link prefetcher may trigger"},
	{pattern: "GET /login/sso/callback", public: true,
		why: "where the identity provider sends the browser back, so it cannot be anything but a " +
			"public GET. Nothing it reads is trusted on its own: the state is compared against the " +
			"cookie set at the start, and the code is spent once against the token endpoint over TLS"},
	{pattern: "POST /logout", public: true,
		why: "ending a session must work even if the session is already invalid, or a user " +
			"holding a stale cookie can never clear it"},

	// --- Read: any signed-in account. ---
	{pattern: "GET /{$}", need: model.RoleViewer},
	{pattern: "GET /jobs", need: model.RoleViewer},
	{pattern: "GET /executions", need: model.RoleViewer},
	{pattern: "GET /executions/-/rows", need: model.RoleViewer},
	{pattern: "GET /executions/-/running", need: model.RoleViewer},
	{pattern: "GET /schedules", need: model.RoleViewer,
		why: "the scheduled jobs, read through the same scoped list as the Jobs screen. The Enable and " +
			"Disable buttons on it post to the job's own suspend route, which is where the operator " +
			"grant is checked"},
	{pattern: "GET /activity-stream", need: model.RoleAdmin,
		why: "who changed what, across every organisation: an entry names objects the reader's scope may not " +
			"admit, so it is the administrator's view, as AWX's is by default"},
	{pattern: "GET /jobs/{name}", need: model.RoleViewer},
	{pattern: "GET /jobs/{name}/rows", need: model.RoleViewer},
	{pattern: "GET /executions/{ref}", need: model.RoleViewer},
	// --- Moved: the addresses before names. Each one only redirects, to a route that applies its own
	// policy, so a viewer reaching one learns no more than the address it already had.
	{pattern: "GET /definitions", need: model.RoleViewer},
	{pattern: "GET /definitions/{rest...}", need: model.RoleViewer},
	{pattern: "GET /activity", need: model.RoleViewer},
	{pattern: "GET /activity/rows", need: model.RoleViewer},
	{pattern: "GET /executions/{id}/logs/{container}", need: model.RoleViewer,
		why: "the whole of one container's output, because the run page shows only its tail. Same " +
			"role and the same per-row check as the page: rawLog calls mayReadExecution, which is " +
			"what stops one organisation reading a credential another organisation's job printed"},
	{pattern: "GET /runtimes", need: model.RoleViewer},
	{pattern: "GET /credentials", need: model.RoleViewer,
		why: "credential *metadata* only — names and key names. No value is readable anywhere " +
			"in the product, by any role, which is a property of the code and not of this table"},
	{pattern: "GET /inventories", need: model.RoleViewer,
		why: "the registered fleets and whether their host keys are complete. No secret is in an " +
			"inventory: a host list is configuration, and a host key is public by construction — " +
			"every client is handed one on connect. Viewer for the same reason a repository is"},
	{pattern: "GET /inventories/{id}/hosts/{host}", need: model.RoleViewer,
		why: "what a repository's host_vars and group_vars define for one machine, vault values masked " +
			"in the sync Job before krow ever reads them. Public configuration, as the repository page is"},
	{pattern: "GET /repositories", need: model.RoleViewer,
		why: "the registered repositories: URLs, revisions and the name of the credential each " +
			"clones with. No secret, and viewer for the same reason one repository's own page is"},
	{pattern: "GET /account", need: model.RoleViewer,
		why: "one's own profile and password change"},
	{pattern: "POST /account/password", need: model.RoleViewer,
		why: "changing one's own password. Verifies the current password again regardless of " +
			"the session, so a borrowed browser cannot be used to take the account over"},

	// --- Run: operator. ---
	//
	// The level that exists because it is the one most often asked for: the person on call
	// re-runs last night's job and must not be able to change what it does.
	{pattern: "GET /jobs/{name}/launch", need: model.RoleOperator,
		why: "the launch form is gated with the launch itself, so a viewer is not shown a " +
			"button that will refuse them"},
	{pattern: "POST /jobs/{name}/launch", need: model.RoleOperator,
		why: "creates a Job in the cluster — the most consequential POST in the product"},
	{pattern: "POST /jobs/{name}/cancel", need: model.RoleOperator,
		why: "deletes one Job that is already running — the same grant as launching it, because " +
			"stopping a run and starting one are the same operational authority. Never the CronJob: " +
			"apply.Cluster.Cancel cannot express that, so no route can reach it"},
	{pattern: "POST /jobs/{name}/delete-run", need: model.RoleOperator,
		why: "deletes one finished Job whose output is archived, which Kubernetes would do by itself " +
			"later. Less than cancel, which the same role holds"},
	{pattern: "POST /jobs/{name}/suspend", need: model.RoleOperator,
		why: "stopping a schedule is an operational act, not an authoring one"},

	// --- Author: change what runs. ---
	{pattern: "GET /jobs/new", need: model.RoleAuthor},
	{pattern: "GET /templates", need: model.RoleAuthor,
		why: "the same role as the form each template opens, so a viewer is not shown a row of buttons " +
			"that all refuse them. Nothing on it is sensitive: templates are shipped data"},
	{pattern: "POST /jobs", need: model.RoleAuthor},
	{pattern: "GET /jobs/{name}/edit", need: model.RoleAuthor},
	{pattern: "POST /jobs/{name}", need: model.RoleAuthor},
	{pattern: "POST /jobs/{name}/notify", need: model.RoleAuthor,
		why: "the same two fields as the edit form, which is author: it changes the spec, and who is told"},
	{pattern: "POST /jobs/{name}/schedule", need: model.RoleAuthor,
		why: "changing a cron expression changes what the cluster does unattended"},
	{pattern: "POST /jobs/{name}/delete", need: model.RoleAuthor},
	{pattern: "GET /repositories/new", need: model.RoleAuthor,
		why: "the registration form. Author and not viewer for the same reason as the authoring " +
			"fragments: it renders a picker over the credential library, and a viewer has no " +
			"business enumerating which credentials exist"},
	{pattern: "GET /credentials/new", need: model.RoleAuthor,
		why: "the credential form. Author because reaching it is the first half of the write it " +
			"submits to, and hiding a control while leaving its screen open is not a boundary"},
	{pattern: "POST /repositories", need: model.RoleAuthor},
	{pattern: "GET /repositories/{id}/edit", need: model.RoleAuthor,
		why: "the edit form, author for the same reason as the registration form it resembles: it " +
			"renders a picker over the credential library, and reaching it is the first half of the " +
			"write it submits to"},
	{pattern: "POST /repositories/{id}", need: model.RoleAuthor,
		why: "it changes the clone URL, the branch and the credential the *next* job authored from " +
			"this repository will carry. Author and not operator: a job saved on a screen copied these " +
			"values when it was saved and does not move, so this changes what can be authored, which is " +
			"precisely the author's boundary."},
	{pattern: "POST /repositories/{id}/delete", need: model.RoleAuthor},
	{pattern: "POST /repositories/{id}/sync", need: model.RoleAuthor,
		why: "starts a Job that clones the repository with its credential: the act of running something, " +
			"which a viewer never does. It writes nothing but the repository's variables ConfigMap"},
	{pattern: "GET /repositories/{name}/run", need: model.RoleAuthor,
		why: "the one-screen launch. Author for the same reason as the job form: it renders pickers " +
			"over the credential library and the inventories, and reaching it is the first half of the " +
			"write it submits to"},
	{pattern: "POST /repositories/{name}/run", need: model.RoleAuthor,
		why: "creates a definition and a Job in one press, so it needs the higher of the two grants. " +
			"Author and not operator: an operator may run what exists and must not be able to decide " +
			"what runs, and this route decides it"},
	{pattern: "GET /credentials/fields", need: model.RoleAuthor,
		why: "the credential form's field set. Author and not viewer: it is an authoring fragment, " +
			"and it returns field descriptions only — no values, nothing from the database, and " +
			"nothing about any existing credential: the fragment is fetched by the type picker on " +
			"the *add* form, which knows of no credential yet"},
	{pattern: "GET /inventories/new", need: model.RoleAuthor,
		why: "the registration form, author for the same reason as the other two: reaching it is " +
			"the first half of the write it submits to, and hiding a control while leaving its " +
			"screen open is not a boundary"},
	{pattern: "POST /inventories", need: model.RoleAuthor},
	{pattern: "GET /inventories/{id}/edit", need: model.RoleAuthor},
	{pattern: "POST /inventories/{id}", need: model.RoleAuthor,
		why: "this is the one library edit that reaches jobs already in the cluster. A definition " +
			"copies a repository's URL when it is saved and merely *names* an inventory, so adding " +
			"or removing a host here changes what scheduled jobs connect to at their next run. " +
			"Author and not operator all the same: it changes what a job does, which is the " +
			"authoring boundary, and the form says so above the fields"},
	{pattern: "POST /inventories/{id}/delete", need: model.RoleAuthor},
	{pattern: "POST /repositories/keyscan", need: model.RoleAuthor,
		why: "the forge half of the same capability as the inventory scan below: it aims krow's own " +
			"network access at an address out of a form. Author because it is a step in registering " +
			"a repository and useless without that write"},
	{pattern: "POST /inventories/keyscan", need: model.RoleAuthor,
		why: "it makes krow open SSH connections to addresses out of a form, so it is the one route " +
			"that aims the server's own network access. Author because it is a step in registering " +
			"an inventory and useless without that write. What it discloses to somebody who already " +
			"holds the role is bounded by the fixed port: whether something answers SSH there, and " +
			"the host key, which every client receives on connect"},
	{pattern: "POST /credentials", need: model.RoleAuthor,
		why: "this is the route that causes a Kubernetes Secret to be written, so it is the " +
			"highest-value non-admin capability in the product"},
	{pattern: "POST /credentials/{id}/delete", need: model.RoleAuthor},
	{pattern: "GET /repositories/{id}", need: model.RoleViewer,
		why: "one repository and the jobs authored from it. Viewer, unlike the credential screens beside it: a repository is a URL and a revision, carries no secret, and the definitions it lists are filtered to what the caller may already read"},
	{pattern: "GET /credentials/{id}/edit", need: model.RoleAuthor,
		why: "the rotation form, for the same reason as the credential form it resembles: reaching " +
			"it is the first half of the write it submits to. It also says which keys have material " +
			"behind them, which is metadata krow recorded rather than anything read back from a " +
			"Secret — but it is still a credential's shape, and not a viewer's business"},
	{pattern: "POST /credentials/{id}", need: model.RoleAuthor,
		why: "it replaces the Secret behind a credential, which is the same capability as writing " +
			"one — deleting the old object and creating a new one under the same name"},

	// --- Authoring helpers: fragments the form fetches over HTMX. ---
	//
	// Author and not viewer, even though they only render markup. Two of them echo submitted
	// values back, and one resolves a repository from the library — a viewer has no business
	// reaching any of it, and "it is only a fragment" is how an information leak gets shipped.
	{pattern: "GET /form/rows/{kind}", need: model.RoleAuthor},
	{pattern: "GET /form/secrets", need: model.RoleAuthor},
	{pattern: "GET /form/schedule-preview", need: model.RoleAuthor},
	{pattern: "GET /jobs/{name}/live", need: model.RoleViewer,
		why: "only redirects, to the run's page, which applies its own check"},
	{pattern: "GET /executions/{ref}/pipeline", need: model.RoleViewer,
		why: "the step tiles of a run, polled by its live page. Scoped like the page: an archived run " +
			"through mayReadExecution, a run in progress by the definition its Job's own label names. One " +
			"read of the pod per poll and no log stream, so it is not under the live-stream cap. A runner in " +
			"progress belongs to no organisation: an unrestricted reader only, as on the Runners screen"},
	{pattern: "GET /executions/{ref}/steps/{container}", need: model.RoleViewer,
		why: "one step's or one task's output, the panel a tile opens. The same checks as the run page and " +
			"the live stream, for the same reason: a job can print its own mounted credential. Bounded like " +
			"the page — the tail of the step, or of the task's lines"},
	{pattern: "GET /executions/{ref}/stream", need: model.RoleViewer,
		why: "the output of a run in progress. Viewer, like the archived log viewer it becomes, and scoped " +
			"inside the handler by the definition the Job's own label names, because a job can print its own " +
			"mounted credential and this streams whatever it prints. Holds a request and an apiserver log " +
			"stream open for as long as somebody watches, so it is capped instance-wide: the cost is total, " +
			"and a keyed limit cannot bound it"},

	{pattern: "GET /form/git-source", need: model.RoleAuthor,
		why: "the only route that makes krow call a third party, since the manual resolve button was " +
			"replaced by resolving the library's branch when a repository is picked. Author rather " +
			"than viewer because it spends this instance's API quota and, with a token configured, " +
			"reads through this instance's access to private repositories — a viewer must not be " +
			"able to probe which repositories exist"},
	{pattern: "GET /form/runtime-extras", need: model.RoleAuthor,
		why: "the runtime's own controls. It lists the credentials of one type from the library, so it " +
			"is author and scoped inside the handler — a viewer must not be able to enumerate " +
			"another organisation's machine credentials through a fragment"},
	// --- Signature-authenticated. See policy.signed; Guard verifies before the handler runs. ---
	{pattern: "POST /hooks/github/{definition}", signed: true,
		why: "the only route a machine outside the cluster may reach. It creates a Job, so it is " +
			"the highest-value endpoint in the product — authenticated by an HMAC over the body " +
			"rather than by a session, because a forge has neither a session nor an Origin header. " +
			"No secret configured means every request is refused, not accepted"},
	{pattern: "POST /hooks/gitlab/{definition}", signed: true,
		why: "the same endpoint for GitLab, which sends the shared secret in X-Gitlab-Token rather " +
			"than signing the body. Weaker and not something krow can improve on — so the secret is " +
			"derived per definition *and per engine*, and reading one plaintext token buys nothing " +
			"on the signed routes"},
	{pattern: "POST /hooks/bitbucket/{definition}", signed: true,
		why: "the same endpoint for Bitbucket, which signs the body like GitHub and puts the digest " +
			"in X-Hub-Signature"},

	{pattern: "GET /runtimes/custom", need: model.RoleAuthor,
		why: "the catalog-entry generator. Author rather than viewer because it is an authoring " +
			"tool, even though it only produces text and writes nothing"},

	// --- Admin: identity, and the diagnostics that describe the deployment. ---
	{pattern: "GET /runners", need: model.RoleAdmin,
		why: "observed runner pods, which belong to no krow organisation: nobody in this product " +
			"created them, there is no definition behind them and no owner label on them. Every " +
			"scoped read here takes a model.Scope built from organisations, so there is no scope " +
			"that can express \"your runners\" and no honest way to invent one — showing the rows " +
			"to every signed-in account would hand one tenant the shape of another's CI: which " +
			"repositories build, how often and when they break. Admin is the same answer " +
			"mayReadExecution already gives for a single observed run, reached through the same " +
			"question (Scope.Unrestricted), so the two cannot disagree"},
	{pattern: "GET /runners/rows", need: model.RoleAdmin,
		why: "the paging fragment behind that screen, and the same rows. A fragment gated more " +
			"weakly than its page is the leak, because it is the endpoint nobody re-reads"},
	{pattern: "GET /admin/accounts", need: model.RoleAdmin},
	{pattern: "POST /admin/accounts", need: model.RoleAdmin},
	{pattern: "POST /admin/accounts/{id}", need: model.RoleAdmin},
	{pattern: "POST /admin/accounts/{id}/password", need: model.RoleAdmin,
		why: "an admin reset. Sets must-change-password and ends every session of that " +
			"account, so a reset is not a way to share an account quietly"},
	{pattern: "POST /admin/accounts/{id}/delete", need: model.RoleAdmin},
	{pattern: "GET /admin/organisations", need: model.RoleAdmin},
	{pattern: "POST /admin/organisations", need: model.RoleAdmin},
	{pattern: "POST /admin/organisations/{id}/delete", need: model.RoleAdmin},
	{pattern: "POST /admin/organisations/{id}/members", need: model.RoleAdmin},
	{pattern: "POST /admin/organisations/{id}/members/{account}/delete", need: model.RoleAdmin},

	// Diagnostics. Admin because it discloses the data directory, the catalog directory, the
	// jobs namespace and the apiserver host — a map of the deployment rather than a credential,
	// which is why the audit filed it as SEC-5 rather than as a leak.
	//
	// /healthz and /readyz are deliberately NOT here: they are registered on an outer mux that
	// the guard never sees, because a probe that has to authenticate is a probe that reports the
	// pod unhealthy the moment identity breaks — turning an authentication bug into an outage.
	{pattern: "GET /debug/info", need: model.RoleAdmin,
		why: "closes audit finding SEC-5"},

	// --- The read-only JSON API: what the matching screens show, to the same reader. ---
	//
	// Viewer, like every list screen, because each handler reads through the same scope the screen does.
	// Credentials are metadata here as there: names, types and key names, and no value — krow has none.
	{pattern: "GET /api/v1/jobs", need: model.RoleViewer},
	{pattern: "GET /api/v1/executions", need: model.RoleViewer},
	{pattern: "GET /api/v1/executions/{ref}/logs", need: model.RoleViewer,
		why: "the whole of a run's stored output, which can contain anything the job printed. The same " +
			"per-run check as the page and the download: executionByRef applies mayReadExecution"},
	{pattern: "GET /api/v1/repositories", need: model.RoleViewer},
	{pattern: "GET /api/v1/credentials", need: model.RoleViewer},
	{pattern: "GET /api/v1/inventories", need: model.RoleViewer},
	{pattern: "GET /api/v1/runtimes", need: model.RoleViewer},
}

// policyFor resolves a pattern. The second return is false when there is no entry, which the
// middleware treats as "refuse".
func policyFor(pattern string) (policy, bool) {
	for _, p := range routePolicies {
		if p.pattern == pattern {
			return p, true
		}
	}
	return policy{}, false
}

// principalKey is the context key for the resolved identity. An unexported type so nothing
// outside this package can inject one — a context key another package could construct is a
// context key another package can use to forge an identity.
type principalKey struct{}

// PrincipalFrom returns the identity resolved by the middleware, or nil.
func PrincipalFrom(ctx context.Context) *model.Principal {
	p, _ := ctx.Value(principalKey{}).(*model.Principal)
	return p
}

// withPrincipal is how the middleware passes the identity down.
func withPrincipal(ctx context.Context, p *model.Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// sessionKey carries the guard's resolved sessionInfo alongside the principal, so a handler that
// needs the CSRF token does not resolve the session a second time. resolveSession is three
// queries, and before this every authenticated page ran them twice — once in Guard, once when
// nav() asked for the token (audit PERF-3).
type sessionKey struct{}

func withSessionInfo(ctx context.Context, s sessionInfo) context.Context {
	return context.WithValue(ctx, sessionKey{}, s)
}

func sessionInfoFrom(ctx context.Context) (sessionInfo, bool) {
	s, ok := ctx.Value(sessionKey{}).(sessionInfo)
	return s, ok
}

// Guard wraps the product's mux with authentication, authorisation and CSRF.
//
// It is one handler and not three, because the order between them is load-bearing and splitting
// it into composable middlewares makes the order a wiring detail somebody can get wrong:
//
//  1. resolve the session (who is this),
//  2. resolve the route pattern (what were they asking for),
//  3. refuse anonymous access to anything not public,
//  4. check CSRF on unsafe methods — *after* authentication, so an attacker cannot use the CSRF
//     failure to probe which routes exist,
//  5. check the role,
//  6. force a password change if one is pending.
//
// maxRequestBody bounds what a mutating request may carry, before any handler parses it.
//
// 2 MiB: the largest legitimate write is a snippet (capped at 900 KB by the ConfigMap budget) plus
// an inventory (64 KB) plus form overhead — everything else is fields. Without this, ParseForm
// reads up to Go's 10 MB default per request, allocated before validation looks at a byte; with
// it, an oversized body is refused by the reader itself and the handler's ParseForm returns an
// error naming the limit (audit SEC-3).
const maxRequestBody = 2 << 20

func (s *Server) Guard(next *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The body cap applies to every write, before anything reads it — including the signed
		// webhook path below, which additionally enforces its own tighter limit.
		if !isSafeMethod(r.Method) && r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
		}

		// Signature-authenticated routes are settled first, *before* the identity
		// short-circuit below. That order is the whole of it: with `--auth` off — which is the
		// default — Guard passes every request straight through, so a webhook checked after
		// that line would be an unauthenticated route that creates Jobs in the default
		// configuration. Checked here, it is authenticated in every mode krow runs in.
		if pol, known := policyFor(patternOf(next, r)); known && pol.signed {
			s.serveSigned(w, r, next)
			return
		}

		// With identity switched off the product behaves exactly as it did before this
		// existed. Kept as a supported mode because an install already behind an
		// authenticating proxy has no reason to grow a second login, and because it is what
		// the chart's `auth.enabled=false` renders.
		if s.Identity == nil {
			// The origin check still applies here, and it is the only CSRF defence this mode has:
			// there is no session to bind a token to. Without it, any page the user visits could
			// post a form to /jobs and then to its launch, which is code running in the cluster
			// (audit SEC-37). A proxy or a VPN in front does not help — the browser posting is
			// already inside both. The check needs no session, only the request.
			if !isSafeMethod(r.Method) {
				if err := checkOrigin(r); err != nil {
					s.Logger.Warn("rejected a write on origin grounds",
						"pattern", patternOf(next, r), "reason", err, "origin", r.Header.Get("Origin"))
					http.Error(w, "This request did not come from a krow page, so it was refused and "+
						"nothing was changed. Submit the form from krow itself.", http.StatusForbidden)
					return
				}
			}
			// The confirmation still applies here. It is not an authorisation check and does
			// not depend on knowing who is asking — it exists so that one click cannot destroy
			// something, which is as true of an instance behind a proxy as of one with its own
			// login. With no session there is nothing to bind the token to, so it is keyed on
			// the process instead; see confirmKeyFor.
			if s.askFirst(w, r, patternOf(next, r), sessionInfo{}) {
				return
			}
			s.serveRecorded(w, r, next, patternOf(next, r), "")
			return
		}

		principal, session := s.resolveSession(r)
		ctx := withSessionInfo(withPrincipal(r.Context(), principal), session)
		r = r.WithContext(ctx)

		// The pattern the router *would* match. Asking the mux rather than parsing the path
		// ourselves means the table is keyed on the same strings the router uses, so the two
		// cannot drift apart on a trailing slash.
		pattern := patternOf(next, r)
		pol, known := policyFor(pattern)

		switch {
		case pattern == "":
			// No route at all: an ordinary 404, not the policy bug below (audit SEC-22). Every stale
			// bookmark and every scanner lands here, so it is logged at Debug and the path — chosen by
			// whoever sent it — is bounded before it reaches the log.
			s.Logger.Debug("no route", "method", r.Method, "path", boundedPath(r.URL.Path))
			http.NotFound(w, r)
			return
		case !known:
			// Fail closed. A route registered without a policy is unreachable rather than
			// open, and the test that enumerates the mux turns this from a runtime surprise
			// into a build failure.
			s.Logger.Error("refusing a route with no authorisation policy; add it to "+
				"routePolicies in guard.go", "pattern", pattern, "path", r.URL.Path)
			http.Error(w, "This route has no authorisation policy and is refused. "+
				"This is a bug in krow, not a permission problem.", http.StatusForbidden)
			return
		case pol.public:
			// Still CSRF-checked below if it is a write: POST /login is unauthenticated and
			// must not be submittable from another origin.
		case principal.Anonymous() && isSafeMethod(r.Method):
			// A read: send them to the form and remember where they were going.
			s.redirectToLogin(w, r)
			return
		case principal.Anonymous():
			// A write: refuse, and do not redirect. Two reasons, and the second is the one that
			// matters. A redirect loses the body, so the "helpful" behaviour does not work
			// anyway — and any scheme that preserved it would be storing an unauthenticated
			// mutation to replay after a login the user might not realise authorises it. An
			// anonymous write is simply refused; the client can retry once signed in.
			http.Error(w, "Sign in before making changes. This request was refused and nothing "+
				"was created, changed or deleted.", http.StatusUnauthorized)
			return
		}

		if !isSafeMethod(r.Method) {
			if err := s.checkCSRF(r, session); err != nil {
				// Deliberately not "invalid token": the message names the cause a real user
				// would hit, which is a session that expired while a form was open.
				s.Logger.Warn("rejected a write on CSRF grounds",
					"pattern", pattern, "reason", err, "origin", r.Header.Get("Origin"))
				http.Error(w, "This form could not be submitted safely — most likely the "+
					"session expired while it was open. Reload the page and try again.",
					http.StatusForbidden)
				return
			}
		}

		if !pol.public && !principal.Can(pol.need) {
			// 403 with the role named, because "forbidden" sends someone to read logs while
			// "this needs the author role, you have viewer" sends them to their admin.
			w.WriteHeader(http.StatusForbidden)
			s.renderForbidden(w, r, pol.need)
			return
		}

		// A pending password change blocks everything except reading and setting it. Placed
		// last so it cannot be used to bypass authorisation: by here the request is already
		// authenticated and authorised, and this only narrows what it may reach.
		if !pol.public && principal.Account.MustChangePassword &&
			!strings.HasPrefix(r.URL.Path, "/account") {
			http.Redirect(w, r, "/account?change=required", http.StatusSeeOther)
			return
		}

		// Ask before changing or removing something that already exists. Last, and after every
		// check above, for two reasons. A caller who may not reach this route must get the 403
		// and not a confirmation page — the page names the object and describes what would
		// happen, which is more than a refusal should disclose. And a confirmation is not a
		// security boundary: it is the step that separates meaning to do something from having
		// clicked, so it belongs after the question of whether they are allowed to at all.
		//
		// See confirm.go. The table is the whole of it; no handler participates.
		if s.askFirst(w, r, pattern, session) {
			return
		}

		s.serveRecorded(w, r, next, pattern, launchedBy(r))
	})
}

// isSafeMethod reports whether a method is read-only per RFC 9110.
//
// The list is deliberately a whitelist of safe methods rather than a blacklist of unsafe ones:
// a method nobody thought about must land in the checked branch.
func isSafeMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

// checkCSRF applies two independent checks, and requires both.
//
// Belt and braces on purpose, because the two fail in different situations:
//
//   - **The token.** A value bound to the session, embedded in every form, compared in constant
//     time. This is the check that works regardless of browser behaviour and regardless of
//     whether the deployment is behind a proxy that rewrites headers.
//   - **The origin.** `Origin` (or `Referer` when Origin is absent) must match the host being
//     served. This catches the case the token cannot: a form posted from another site by a
//     browser that has been talked into sending the cookie anyway.
//
// SameSite=Lax on the cookie is a third layer and is set where the cookie is written. It is not
// relied on here: Lax still permits top-level POST navigations in some browser versions, and
// "no modern browser does that" is not a sentence to build an authorisation boundary on.
func (s *Server) checkCSRF(r *http.Request, session sessionInfo) error {
	if err := checkOrigin(r); err != nil {
		return err
	}
	// POST /login has no session yet, so there is no token to compare. The origin check above
	// is what protects it, plus the throttle: a cross-origin login CSRF can at worst log a
	// victim into an account the attacker already controls, and the origin check refuses it.
	if session.CSRFToken == "" {
		return nil
	}
	submitted := r.Header.Get("X-CSRF-Token")
	if submitted == "" {
		// ParseForm is safe to call here and is idempotent: the handler calls it again and gets
		// the cached values.
		if err := r.ParseForm(); err != nil {
			return errCSRF("the form could not be parsed")
		}
		submitted = r.PostFormValue(csrfField)
	}
	if !sameToken(session.CSRFToken, submitted) {
		return errCSRF("the form's token did not match the session")
	}
	return nil
}

// patternOf asks the router which pattern would match.
//
// Asking the mux rather than parsing the path means the table is keyed on the same strings the
// router uses, so the two cannot drift apart on a trailing slash.
func patternOf(mux *http.ServeMux, r *http.Request) string {
	_, pattern := mux.Handler(r)
	return pattern
}

// serveSigned admits a request that carries a valid signature over its body, and nothing else.
//
// The body is read here, verified, and put back for the handler: an HMAC is over bytes, so it has to
// be computed before anything parses them. maxWebhookBody is what keeps that from being a memory
// exhaustion an unauthenticated caller controls — the cap comes before the signature check, because
// a check that must buffer everything first cannot protect the buffer.
//
// Every refusal is the same sentence and the same status. A forge is not a user and gains nothing
// from a diagnosis, whereas an attacker learns from "wrong signature" versus "no secret configured".
func (s *Server) serveSigned(w http.ResponseWriter, r *http.Request, next *http.ServeMux) {
	const refusal = "This request was not accepted. Nothing was created, changed or deleted."

	if s.WebhookSecret == "" {
		// Fail closed. A route marked `signed` with nothing to verify against is unreachable, not
		// open: the alternative is an endpoint that creates Jobs for anyone who finds the URL.
		s.Logger.Warn("refused a signed route with no secret configured; set KROW_WEBHOOK_SECRET",
			"path", r.URL.Path)
		http.Error(w, refusal, http.StatusUnauthorized)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
	if err != nil {
		http.Error(w, refusal, http.StatusBadRequest)
		return
	}
	if len(body) > maxWebhookBody {
		s.Logger.Warn("refused an oversized webhook body", "path", r.URL.Path, "bytes", len(body))
		http.Error(w, refusal, http.StatusRequestEntityTooLarge)
		return
	}
	// The signing key is derived per definition, not the instance secret itself.
	//
	// One shared secret meant that whoever could trigger any definition could trigger every
	// definition: the URL names what runs, so a hook configured for a harmless report could be
	// re-pointed at the job that deploys production, by anyone holding the value pasted into a
	// repository's settings. Repositories hand that value to whoever administers them, and those are
	// not the same people.
	//
	// Derived rather than stored, exactly like model.CredentialSecretName: there is no column to leak
	// and no rotation bookkeeping, the screen can compute what to paste, and rotating the instance
	// secret rotates every hook at once. HMAC is one-way, so holding one definition's secret says
	// nothing about another's.
	engine, _, ok := hookRoute(r.URL.Path)
	if !ok || !validHookAuth(engine, s.webhookSecretForPath(r.URL.Path), r, body) {
		s.Logger.Warn("refused a webhook with a bad or missing signature",
			"path", r.URL.Path, "engine", string(engine))
		http.Error(w, refusal, http.StatusUnauthorized)
		return
	}

	// The handler parses the body itself, so it is handed back unread.
	r.Body = io.NopCloser(bytes.NewReader(body))
	s.serveRecorded(w, r, next, patternOf(next, r), string(engine)+" webhook")
}

// maxWebhookBody caps a delivery. GitHub's own limit is 25 MiB; this is far below it on purpose,
// because krow reads a repository name and an event type and has no use for a large payload.
const maxWebhookBody = 1 << 20

// webhookSecretForPath derives the signing key for a signed route from what the route targets.
//
// The path is parsed here and not read from r.PathValue: this runs *before* the mux dispatches,
// which is deliberate — see the ordering comment in Guard — so no path values are bound yet. Every
// signed route in this product is `/hooks/<engine>/{definition}`; a signed route with a different
// shape returns "", which validHookAuth never accepts.
func (s *Server) webhookSecretForPath(urlPath string) string {
	engine, definition, ok := hookRoute(urlPath)
	if !ok {
		return ""
	}
	return webhookSecretForEngine(s.WebhookSecret, s.DefaultNamespace, definition, engine)
}

// hookRoute splits `/hooks/<engine>/<definition>`. Anything else is refused rather than guessed at:
// a path this cannot read is a path whose secret cannot be derived, and deriving the wrong one
// would be a hook that silently never works.
func hookRoute(urlPath string) (model.ForgeEngine, string, bool) {
	parts := strings.Split(strings.Trim(urlPath, "/"), "/")
	if len(parts) != 3 || parts[0] != "hooks" || parts[2] == "" {
		return "", "", false
	}
	engine := model.ForgeEngine(parts[1])
	if !engine.Valid() {
		return "", "", false
	}
	return engine, parts[2], true
}

// validHookAuth is the engine's own way of proving a delivery came from it.
//
// Three schemes because there are three forges and no two agree. GitHub and Bitbucket both sign the
// body with HMAC-SHA256 and disagree only about the header name. GitLab sends the shared secret
// itself in a header — weaker, because it is replayable by anyone who sees one request, and not
// something krow can improve on: it is what the product sends.
func validHookAuth(engine model.ForgeEngine, secret string, r *http.Request, body []byte) bool {
	if secret == "" {
		return false
	}
	switch engine {
	case model.ForgeGitHub:
		return validSignature(secret, r.Header.Get("X-Hub-Signature-256"), body)
	case model.ForgeBitbucket:
		return validSignature(secret, r.Header.Get("X-Hub-Signature"), body)
	case model.ForgeGitLab:
		// Constant time, because the value compared is one the caller supplies and can vary — the
		// same timing-oracle shape hmac.Equal exists for.
		return subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Gitlab-Token")), []byte(secret)) == 1
	}
	return false
}

// webhookSecretFor is the derivation, pure so the screen and the verifier cannot disagree.
//
// The namespace is in the input because a definition's identity is (namespace, name) everywhere else
// in this product, and two instances pointed at different namespaces with the same instance secret
// should not accept each other's deliveries. The version prefix is there so the derivation can change
// later without silently accepting hooks configured under the old one.
//
// An empty instance secret returns the empty string, which validSignature never accepts and
// serveSigned refuses before reaching here. Fail closed in both places rather than either.
func webhookSecretFor(instanceSecret, namespace, definition string) string {
	if instanceSecret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(instanceSecret))
	mac.Write([]byte("krow-webhook-v1:" + namespace + "/" + definition))
	return hex.EncodeToString(mac.Sum(nil))
}

// webhookSecretForEngine separates the forges, so one definition's GitLab token cannot sign its
// GitHub deliveries.
//
// That separation is not decoration: GitLab sends the secret in a header, so anyone who can read
// one GitLab delivery holds that value — and if it were also the HMAC key for the GitHub route,
// reading a plaintext header would buy the ability to forge signed deliveries. GitHub keeps the v1
// derivation unchanged, because hooks configured under it are already pasted into repositories.
func webhookSecretForEngine(instanceSecret, namespace, definition string, engine model.ForgeEngine) string {
	if engine == model.ForgeGitHub {
		return webhookSecretFor(instanceSecret, namespace, definition)
	}
	if instanceSecret == "" || !engine.Valid() {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(instanceSecret))
	mac.Write([]byte("krow-webhook-v2:" + string(engine) + ":" + namespace + "/" + definition))
	return hex.EncodeToString(mac.Sum(nil))
}

// validSignature compares an X-Hub-Signature-256 header against the body.
//
// hmac.Equal and not ==: the comparison is against a value an attacker submits and can vary, which
// is the textbook shape of a timing oracle. The hex decode happens first so a malformed header is
// refused rather than compared, and the "sha256=" prefix is required rather than tolerated — an
// unprefixed digest would mean accepting a format GitHub does not send.
func validSignature(secret, header string, body []byte) bool {
	const prefix = "sha256="
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	want, err := hex.DecodeString(strings.TrimPrefix(header, prefix))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), want)
}

// checkOrigin compares the request's declared origin against the host it reached.
func checkOrigin(r *http.Request) error {
	raw := r.Header.Get("Origin")
	if raw == "" {
		// No Origin. Fall back to Referer, and refuse when neither is present: a browser sends
		// one of them on a cross-origin form post, so a request with neither is either not a
		// browser or is hiding, and neither deserves a write.
		raw = r.Header.Get("Referer")
	}
	if raw == "" {
		return errCSRF("the request carried neither an Origin nor a Referer header")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errCSRF("the Origin header was not a URL")
	}
	if !strings.EqualFold(u.Host, r.Host) {
		return errCSRF("the request came from " + u.Host + " but reached " + r.Host)
	}
	return nil
}

type csrfError string

func (e csrfError) Error() string { return string(e) }
func errCSRF(why string) error    { return csrfError(why) }

// scope is the organisation filter for a request's reads.
//
// **With authentication disabled it is unrestricted, and that is not a loophole.** Guard passes every
// request through when s.Identity is nil, there are no organisations to be a member of, and the whole
// instance is one trust domain — the startup log says as much. Deriving the scope from a principal that
// does not exist would return model.ScopeFor(nil), which admits nothing, and the default configuration
// would show an empty product. That failure would at least be visible; the inverse never is, which is
// why the zero value is the one that hides rows.
//
// One helper, called by every handler that reads definitions, so the mapping from request to visibility
// exists once. A handler that forgets it does not compile — the store's reads take the scope as a
// parameter.
func (s *Server) scope(r *http.Request) model.Scope {
	if s.Identity == nil {
		return model.AllOrganisations()
	}
	return model.ScopeFor(PrincipalFrom(r.Context()))
}

// OrganisationChoice is one option in the ownership picker.
type OrganisationChoice struct {
	ID    string
	Label string
}

// organisationChoices lists the organisations this request may assign something to.
//
// An admin may assign to any; anybody else only to organisations they belong to. That asymmetry is the
// point: assigning a definition to an organisation you are not in would be a way to hand your work to
// a group you cannot see, and taking one *out* of an organisation is how you remove it from your team's
// oversight. Both are administrative acts.
//
// Empty when authentication is disabled or no organisations exist, which the form renders as no picker
// at all rather than as an empty select — there is nothing to choose between.
//
// **It is a rendering helper and no write path may ask it whether an empty owner is acceptable.** It
// used to be asked exactly that, and the failed-read branch below is why that was a defect: a
// transient database error made it return nil, nil made "no owner" look like the only possible state,
// and the save wrote a row belonging to nobody. Server.ownerOf decides that from configuration
// instead — see the comment there.
func (s *Server) organisationChoices(r *http.Request) []OrganisationChoice {
	if s.Identity == nil {
		return nil
	}
	all, err := s.Identity.ListOrganisations(r.Context())
	if err != nil {
		// Not fatal. A form that cannot list organisations offers no picker, which leaves ownership
		// unchanged — and unchanged is always a safe answer here.
		s.Logger.Warn("could not list organisations for the ownership picker", "err", err)
		return nil
	}
	p := PrincipalFrom(r.Context())
	admin := p.Can(model.RoleAdmin)

	out := make([]OrganisationChoice, 0, len(all))
	for _, o := range all {
		if !admin && !p.MemberOf(o.UID) {
			continue
		}
		label := o.DisplayName
		if label == "" {
			label = o.Name
		}
		out = append(out, OrganisationChoice{ID: o.UID, Label: label})
	}
	return out
}

// ownerOf resolves the organisation a newly created object belongs to.
//
// The forms mark the picker `required`, and this is what makes that true for a hand-made POST — which is
// the only version of the rule that counts. Separate from mayAssign because the two answer different
// questions: mayAssign asks "may you use *that* organisation", this asks "is there an owner at all".
//
// Three outcomes, and the last is the point of returning a value rather than a bool:
//
//   - an organisation was named: it is used, and mayAssign and organisationExists then decide whether
//     it may be;
//   - nothing was named and an identity model exists: refused. The caller says so in its own words,
//     because a refused job, a refused repository and a refused credential each have a different
//     consequence to state;
//   - nothing was named and there is no identity model at all — authentication off — the default
//     organisation. Nobody could have chosen anything, so this is not a gap somebody left; and writing
//     "" instead is what made an auth-off database become invisible the day authentication was
//     switched on, since no scope admits "".
//
// **The empty case is no longer decided by reading the organisation list, and that is a fix rather than
// a tidy-up.** It used to be allowed whenever organisationChoices came back empty — and that function
// returns nil for a *failed* read just as much as for an install with nothing to choose between. So one
// database hiccup during one POST wrote a permanently unowned row, silently, on an install that had
// organisations and required them. Ownership must not be downgraded by a transient error, so the
// decision comes from configuration (is there an identity model) and not from a query that can fail.
//
// The other behaviour this changes: a signed-in account that belongs to no organisation used to get an
// unowned row and now gets a refusal. Both are invisible to that author; only one of them says so.
func (s *Server) ownerOf(org string) (string, bool) {
	if org = strings.TrimSpace(org); org != "" {
		return org, true
	}
	if s.Identity != nil {
		return "", false
	}
	return s.DefaultOrganisation, true
}

// mayAssign reports whether this request may set an object's owner to org.
//
// "" is always allowed, and it stays that way now that no create path can produce one. This function is
// also asked about the *current* owner of a row that already exists — `mayAssign(r, existing.Organisation)`
// in updateDefinition, and again in updateCredential — so refusing "" here would not close a hole, it
// would make every row written before organisations were required uneditable by anybody but an
// administrator. The rule that an owner must exist belongs to the create path, which is where
// Server.ownerOf puts it.
func (s *Server) mayAssign(r *http.Request, org string) bool {
	if org == "" || s.Identity == nil {
		return true
	}
	p := PrincipalFrom(r.Context())
	return p.Can(model.RoleAdmin) || p.MemberOf(org)
}

// visibleSources restricts an archive query to the runs the caller may read.
//
// The archive has no organisation column, and deliberately so: internal/archive is shared with KubeCron
// and knows nothing about krow's identity model. What it does carry is the source key — the definition id
// — so the filter is built here, from the definitions the caller's scope admits.
//
// **This is the leak it closes, and it was the worst one.** Definitions and the library were scoped and
// the archive was not, so Activity and the log viewer showed every organisation's runs to every signed-in
// account. Logs are the sharpest part of that: a job can print its own mounted credential, and krow
// archives what a job prints — so a viewer in one organisation could read a secret from another that they
// could never have mounted themselves. Scoping the definitions without scoping their history would have
// been a boundary with a window in it.
//
// Observed executions — pods carrying no krow definition — belong to no organisation and so are visible to
// nobody but an administrator. That is the right answer rather than an omission: nobody can claim them.
func (s *Server) visibleSources(r *http.Request, q archive.ExecutionQuery) (archive.ExecutionQuery, error) {
	scope := s.scope(r)
	if scope.Unrestricted() {
		return q, nil
	}
	defs, err := s.Defs.List(r.Context(), "", scope)
	if err != nil {
		return q, err
	}
	keys := make([]string, 0, len(defs))
	for _, d := range defs {
		keys = append(keys, d.UID)
	}
	// Restricted even when the list is empty. A reader entitled to no definitions must see no runs, and
	// leaving the restriction off in that case is the inversion this whole mechanism exists to prevent.
	q.SourceKeys = keys
	q.RestrictToSourceKeys = true
	return q, nil
}

// mayReadExecution reports whether the caller may read one archived run, and its logs.
//
// The log viewer is reached by execution id, and it was not checked at all: `s.Arc.Get(ctx, id)` returned
// any row to anybody signed in. The ids are derived from pod UIDs so they are not guessable, but "hard to
// guess" is not an authorisation model — and every id in a scoped list is handed to the reader anyway, so
// one leaked link was enough.
//
// It matters more here than anywhere else in the product. A job can print its own mounted credential, and
// krow archives what a job prints; so an unchecked log read is a way to obtain a secret from another
// organisation that the reader could never have mounted. Scoping the definitions and leaving this open
// would have been a boundary with a window in it.
//
// An observed execution — a pod carrying no krow definition — belongs to no organisation, so only an
// administrator may read it. Nobody else can claim it, and guessing which organisation it "should" belong
// to would be inventing an owner.
func (s *Server) mayReadExecution(r *http.Request, e archive.Execution) bool {
	scope := s.scope(r)
	if scope.Unrestricted() {
		return true
	}
	if e.SourceKind != archive.SourceKindDefinition || e.SourceKey == "" {
		return false
	}
	// Resolved through the scoped read rather than compared against a list: Defs.Get already answers
	// "may this caller see this definition", and asking it twice in two ways is how the two answers
	// eventually disagree.
	if _, err := s.Defs.Get(r.Context(), e.SourceKey, scope); err != nil {
		return false
	}
	return true
}

// mayReadDefinition is the same question for a definition id, for the handlers that take one and would
// otherwise read its history without ever fetching it.
func (s *Server) mayReadDefinition(r *http.Request, id string) bool {
	if _, err := s.Defs.Get(r.Context(), id, s.scope(r)); err != nil {
		return false
	}
	return true
}

// labelOf names an organisation from a list of choices.
//
// Falls back to the raw id when the organisation is not among them, which happens when a non-admin looks at
// something owned by a group they are not in. Showing the id is worse than showing a name and much better
// than showing nothing: "owned by something you cannot see" is the fact, and an empty field reads as unowned
// — which since migration 0007 is a state that should not exist.
func labelOf(choices []OrganisationChoice, id string) string {
	if id == "" {
		return "not assigned"
	}
	for _, c := range choices {
		if c.ID == id {
			return c.Label
		}
	}
	return id
}

// askFirst answers a request that must not reach its handler yet, and reports whether it did.
//
// A route in routeConfirmations asks unless the request carries its token. A probe (see confirm.go)
// is a question about the request and never the request itself: it is answered here — the question
// for a route that asks, 204 for one that does not — and reaches a handler only for the deletes that
// ask by name, whose handlers answer it before they act. Any other handler never sees a probe, so no
// handler has to know probes exist to be safe from them.
func (s *Server) askFirst(w http.ResponseWriter, r *http.Request, pattern string, session sessionInfo) bool {
	if isSafeMethod(r.Method) {
		return false
	}
	if spec, ok := routeConfirmations[pattern]; ok && (isProbe(r) || !confirmedRequest(r, session)) {
		s.renderConfirm(w, r, session, spec)
		return true
	}
	if _, byName := nameConfirmations[pattern]; isProbe(r) && !byName {
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	return false
}

// boundedPath is a request path cut to a length a log line can carry. The path is chosen by the client,
// and an unbounded one is a way to write as much as the server accepts into every log line it lands in.
func boundedPath(p string) string {
	const max = 256
	if len(p) <= max {
		return p
	}
	return p[:max] + "…"
}
