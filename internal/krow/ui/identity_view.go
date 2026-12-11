package ui

import (
	"net/http"

	"krow/internal/krow/model"
)

// The view models for the identity screens, and the render helpers that pair with them.
//
// One rule governs every type here: **nothing carries a password or a verifier.** LoginView
// keeps the username so a failed attempt does not make the user retype it, and deliberately
// does not keep the password — a password echoed into a value attribute ends up in the browser's
// cache, in a proxy log and in any screenshot of the failure.

// LoginView is the sign-in form.
type LoginView struct {
	// Username is echoed back after a failure. The password never is.
	Username string
	// Next is the already-validated redirect target (see safeNext), so the template embeds it
	// without further checking.
	Next string
	// Notice is the one message every failure produces, or a session-expired note.
	Notice string
	// SSONote is the operator's own sentence about federated sign-in. Empty by default. It predates
	// the OIDC flow below and still has a use: an install fronted by an authenticating proxy has no
	// button to offer and something to explain.
	SSONote string

	// SSOEnabled turns on the sign-in button. It means this instance speaks OIDC itself — see
	// internal/krow/oidc — rather than that a proxy in front of it does.
	SSOEnabled bool
	// SSOLabel is what the button says, e.g. "Sign in with Okta". The operator's word for their own
	// provider: "Sign in with SSO" is a phrase nobody's internal documentation uses.
	SSOLabel string
	// SSOOnly hides the password form. For an install whose policy forbids local passwords, and
	// off by default — the bootstrap administrator is the way back in when the provider is
	// unreachable, and being locked out of a job runner by an outage somewhere else is worse.
	SSOOnly bool
	// ProviderSignOutURL is the link offered after a federated account signs out, or "". Taken from
	// the provider's discovery document and never from the request.
	ProviderSignOutURL string
}

// AccountView is one's own profile and password form.
type AccountView struct {
	Account model.Account
	CSRF    string
	// Required is true when a password change is being forced. The page then explains why
	// rather than presenting an optional-looking form the guard will keep redirecting to.
	Required bool
	MinChars int
	Notice   string
	Error    string
	// Organisations lists the memberships this account holds, with the effective role — which
	// can be stronger than the membership when the global role outranks it.
	Organisations []OrgRoleRow
}

// OrgRoleRow is one membership as the account page shows it.
type OrgRoleRow struct {
	Name string
	Role string
	// Effective is the combined role. Shown next to Role because the two differ for an admin
	// who is a member as a viewer, and a screen that showed only the membership would be
	// telling that admin they have less authority than they do.
	Effective string
}

// AccountRow is one account in the admin table.
type AccountRow struct {
	Account model.Account
	// Note is the state sentence: disabled, SSO, must change password.
	Note string
}

// AdminView is the accounts screen.
type AdminView struct {
	CSRF     string
	Accounts []AccountRow
	Roles    []model.Role
	// Organisations is offered for the membership shortcut on this page.
	Organisations []model.Organisation
	// LastAdmin disables the controls that would remove the only administrator. The server
	// refuses it as well — a hidden button is not a control — and this is so the reason appears
	// before the click rather than after it.
	LastAdmin bool
	// SelfID lets the table mark "this is you" and hide the two actions that would lock the
	// current session out.
	SelfID   string
	MinChars int
	Notice   string
}

// OrgRow is one organisation with its members.
type OrgRow struct {
	Organisation model.Organisation
	Members      []model.Membership
}

// OrgAdminView is the organisations screen.
type OrgAdminView struct {
	CSRF          string
	Organisations []OrgRow
	Accounts      []model.Account
	Roles         []model.Role
	Notice        string
	// ClaimGoverned is the set of organisation names an --oidc-organisation-map maintains, keyed by
	// name because that is what the mapping is written in terms of.
	//
	// It is on the screen because of what it costs an administrator who does not know: inside one of
	// these, a membership added or changed here is reverted at that account's next sign-in. A button
	// that silently undoes itself is the failure this product is least willing to ship, so the page
	// says so before it is pressed rather than leaving somebody to fight the mapping.
	ClaimGoverned map[string]bool
}

// ForbiddenView explains a 403 in terms of roles.
type ForbiddenView struct {
	Need model.Role
	Have model.Role
	// NeedNote is the role's own description, so the page says what the missing level *is*
	// rather than only naming it.
	NeedNote string
}

// ---------------------------------------------------------------------------
// Render helpers.
//
// Thin, and they exist so a handler never writes a status code and a body separately: the two
// have to agree, and a 200 carrying a failure message is the kind of bug that only shows up in
// somebody's monitoring.
// ---------------------------------------------------------------------------

func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, v LoginView) {
	s.renderLoginStatus(w, r, http.StatusOK, v)
}

func (s *Server) renderLoginStatus(w http.ResponseWriter, r *http.Request, status int, v LoginView) {
	// No-store on every login response. A cached login page carrying a CSRF token or a username
	// is a page a shared browser hands to the next person.
	w.Header().Set("cache-control", "no-store")
	page := NextLoginPage
	s.renderStatus(w, r, status, page(s.nav(r, "Sign in", "login"), v))
}

func (s *Server) renderAccount(w http.ResponseWriter, r *http.Request, v AccountView) {
	s.renderAccountStatus(w, r, http.StatusOK, v)
}

func (s *Server) renderAccountStatus(w http.ResponseWriter, r *http.Request, status int, v AccountView) {
	w.Header().Set("cache-control", "no-store")
	page := NextAccountPage
	s.renderStatus(w, r, status, page(s.nav(r, "Account", "account"), v))
}

func (s *Server) renderAdmin(w http.ResponseWriter, r *http.Request, v AdminView) {
	w.Header().Set("cache-control", "no-store")
	page := NextAdminAccountsPage
	s.render(w, r, page(s.nav(r, "Accounts", "accounts"), v))
}

func (s *Server) renderOrgAdmin(w http.ResponseWriter, r *http.Request, v OrgAdminView) {
	w.Header().Set("cache-control", "no-store")
	page := NextAdminOrganisationsPage
	s.render(w, r, page(s.nav(r, "Organisations", "organisations"), v))
}

// renderForbidden explains what is missing. The status is already written by the guard.
//
// An HTMX request gets a sentence rather than a page. ForbiddenPage renders a whole document through
// Layout, and htmx would swap that entire `<html>` into whatever the fragment's target was — a
// complete page nested inside a table cell. The window for it is narrow (a role reduced while a form
// is open) and the failure is grotesque enough to be worth two lines.
func (s *Server) renderForbidden(w http.ResponseWriter, r *http.Request, need model.Role) {
	have := model.Role("")
	if p := PrincipalFrom(r.Context()); !p.Anonymous() {
		have = p.Account.Role
	}
	if r.Header.Get("HX-Request") == "true" {
		_, _ = w.Write([]byte("This needs the " + string(need) + " role. Reload the page."))
		return
	}
	page := NextForbiddenPage
	_ = page(s.nav(r, "Not permitted", ""), ForbiddenView{
		Need: need, Have: have, NeedNote: need.Describe(),
	}).Render(r.Context(), w)
}
