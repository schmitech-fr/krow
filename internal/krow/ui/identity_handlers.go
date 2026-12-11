package ui

import (
	"net/http"
	"slices"
	"strings"

	"krow/internal/krow/auth"
	"krow/internal/krow/model"
)

// The identity handlers: signing in, one's own password, and the admin screens.
//
// Every one of them begins with requireIdentity. With `--auth` off — which is the default — there is
// no identity store, and these handlers have nothing to work with: the fix for a nil dereference is
// a refusal that says why, not a nil check sprinkled per call site.

// requireIdentity refuses when there is no identity store, and reports whether the caller may
// proceed.
//
// Guard cannot do this: it passes everything through when authentication is disabled, which is the
// correct behaviour for the product's own screens and the wrong one for these. And a URL can be
// typed even when no link is rendered, so hiding the link is not enough — that pairing (hide *and*
// refuse) is the same rule the rest of the product follows for role-gated controls.
func (s *Server) requireIdentity(w http.ResponseWriter, r *http.Request) bool {
	if s.Identity != nil {
		return true
	}
	http.Error(w, "This instance runs with authentication disabled, so there are no accounts to "+
		"manage. Start krow with --auth (and a bootstrap password) to enable them.",
		http.StatusNotFound)
	return false
}

// loginForm renders the sign-in page.
func (s *Server) loginForm(w http.ResponseWriter, r *http.Request) {
	if !s.requireIdentity(w, r) {
		return
	}
	// Already signed in: go where they were going rather than showing a form that would create
	// a second session for the same person.
	if p := PrincipalFrom(r.Context()); !p.Anonymous() {
		http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusSeeOther)
		return
	}
	reason := r.URL.Query().Get("reason")
	signOutURL := ""
	if reason == reasonSignedOutSSO {
		// The URL comes from discovery and never from the request, so a crafted query string can
		// only show the link this instance would have shown anyway. With no link to show it falls
		// back to the plain sentence, rather than telling somebody they are still signed in to a
		// provider this instance does not have.
		if signOutURL = s.providerSignOutURL(); signOutURL == "" {
			reason = "signedout"
		}
	}
	view := s.loginView(r, loginNotice(reason))
	view.ProviderSignOutURL = signOutURL
	s.renderLogin(w, r, view)
}

// reasonSignedOutSSO is the redirect reason for an account that signed in through the provider.
const reasonSignedOutSSO = "signedout-sso"

// providerSignOutURL is the provider's sign-out link, or "" when there is no provider or it publishes
// none.
func (s *Server) providerSignOutURL() string {
	if !s.ssoEnabled() {
		return ""
	}
	return s.SSO.SignOutURL()
}

// loginNotice turns a redirect reason into a sentence. A closed set: the value comes from a
// query string, so rendering it directly would be reflected content.
func loginNotice(reason string) string {
	switch reason {
	case "expired":
		return "That session has expired. Sign in again to carry on."
	case "signedout":
		return "Signed out."
	case reasonSignedOutSSO:
		return "Signed out of krow. You are still signed in at your provider, so signing in again may " +
			"not ask for a password."
	default:
		return ""
	}
}

// login verifies a password and starts a session.
//
// The order of operations is the security-relevant part and is not negotiable:
//  1. throttle *before* hashing, so an attacker cannot spend the server's CPU for free;
//  2. one error message for every failure, so the response never says whether an account exists;
//  3. DummyVerify when it does not exist, so the *timing* does not say it either.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if !s.requireIdentity(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, err)
		return
	}
	username := strings.TrimSpace(r.PostFormValue("username"))
	password := r.PostFormValue("password")
	next := safeNext(r.PostFormValue("next"))

	view := s.loginView(r, "")
	view.Username = username
	view.Next = next

	// Two limiters, and they answer different questions. See internal/krow/auth/gate.go.
	//
	// The throttle stops guessing at one account from one place. It cannot bound total CPU,
	// because an attacker picks the keys — so the gate does that, unkeyed, before any hashing
	// happens. Both are checked before the account is even looked up: the point is to spend
	// nothing on a request that is not going to be served.
	key := auth.ThrottleKey(username, s.throttleIP(r))
	if ok, wait := s.Throttle.Allowed(key); !ok {
		// The wait is stated. Hiding it would not slow an attacker down — they can measure it —
		// and it is the difference between a locked-out colleague filing a bug and waiting.
		view.Notice = "Too many failed attempts. Try again in " + shortDuration(wait) + "."
		s.Logger.Warn("login throttled", "username", username, "ip", s.reportedIP(r), "retryIn", wait.String())
		s.renderLoginStatus(w, r, http.StatusTooManyRequests, view)
		return
	}
	if !s.Gate.Enter() {
		// Refused without hashing, and deliberately not queued: waiting would hold a connection
		// and a goroutine for as long as an attacker keeps the gate full, trading bounded CPU for
		// unbounded memory.
		view.Notice = "The server is verifying too many sign-ins at once. Try again in a moment."
		s.Logger.Warn("sign-in refused: the password-verification gate is full",
			"username", username, "ip", s.reportedIP(r),
			"inUse", s.Gate.InUse(), "capacity", s.Gate.Capacity())
		w.Header().Set("retry-after", "2")
		s.renderLoginStatus(w, r, http.StatusServiceUnavailable, view)
		return
	}
	defer s.Gate.Leave()

	account, err := s.Identity.AccountByUsername(r.Context(), username)
	switch {
	case err != nil:
		// Burn the same CPU a real verification would, then fail identically.
		auth.DummyVerify(password)
		s.failLogin(w, r, view, key, "no such account", username)
		return
	case account.Disabled:
		auth.DummyVerify(password)
		// Reported as an ordinary failure to the client, and precisely in the log. A distinct
		// message would confirm the username to whoever is guessing.
		s.failLogin(w, r, view, key, "account disabled", username)
		return
	case account.Source != model.AccountLocal:
		auth.DummyVerify(password)
		s.failLogin(w, r, view, key, "not a local account", username)
		return
	case !auth.VerifyPassword(account.PasswordHash, password):
		s.failLogin(w, r, view, key, "wrong password", username)
		return
	}

	s.Throttle.Succeeded(key)

	// Cost upgrade, at the only moment the plaintext exists. Best-effort: a failure here must
	// not stop a correct password from signing in.
	if auth.NeedsRehash(account.PasswordHash) {
		if verifier, err := auth.HashPassword(password); err == nil {
			if err := s.Identity.SetPassword(r.Context(), account.UID, verifier); err != nil {
				s.Logger.Warn("could not upgrade a password hash", "account", account.Username, "err", err)
			} else {
				s.Logger.Info("upgraded a password hash to the current cost", "account", account.Username)
			}
		}
	}

	if err := s.signIn(w, r, account); err != nil {
		s.fail(w, r, err)
		return
	}
	if account.MustChangePassword {
		http.Redirect(w, r, "/account?change=required", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// failLogin renders the one message every failure produces, and logs the real reason.
//
// The split is the point: the operator reading logs needs to know whether someone is guessing at
// a real account, and the person at the form must not be told which half they got wrong.
func (s *Server) failLogin(w http.ResponseWriter, r *http.Request, view LoginView, key, reason, username string) {
	s.Throttle.Failed(key)
	s.Logger.Warn("failed sign-in", "username", username, "ip", s.reportedIP(r), "reason", reason)
	view.Notice = errInvalidLogin.Error()
	// Never echoed back into the password field — a rendered password is a password in a proxy
	// log, a browser cache and a screenshot.
	s.renderLoginStatus(w, r, http.StatusUnauthorized, view)
}

// logout ends the session, and for an account that came through the provider says that the provider's
// session is still alive.
//
// Offered rather than done. Ending a provider session ends it for every application hanging off that
// provider, which is more than anybody leaving krow asked for.
//
// The principal is nil for a stale cookie, which this route has to accept, and that reads as the plain
// sign-out: there is no account to say anything about.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if !s.requireIdentity(w, r) {
		return
	}
	p := PrincipalFrom(r.Context())
	federated := !p.Anonymous() && p.Account.Source == model.AccountOIDC
	s.signOut(w, r)
	if federated && s.providerSignOutURL() != "" {
		http.Redirect(w, r, "/login?reason="+reasonSignedOutSSO, http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/login?reason=signedout", http.StatusSeeOther)
}

// accountPage is one's own profile: role, organisations, and the password form.
func (s *Server) accountPage(w http.ResponseWriter, r *http.Request) {
	if !s.requireIdentity(w, r) {
		return
	}
	p := PrincipalFrom(r.Context())
	v := AccountView{
		Account:  p.Account,
		CSRF:     s.CSRFToken(r),
		Required: r.URL.Query().Get("change") == "required" || p.Account.MustChangePassword,
		MinChars: auth.MinPasswordLength,
		Notice:   accountNotice(r.URL.Query().Get("saved")),
	}
	if orgs, err := s.Identity.ListOrganisations(r.Context()); err == nil {
		for _, o := range orgs {
			if role, ok := p.OrgRoles[o.UID]; ok {
				v.Organisations = append(v.Organisations, OrgRoleRow{
					Name: firstNonEmpty(o.DisplayName, o.Name), Role: string(role),
					Effective: string(p.EffectiveIn(o.UID)),
				})
			}
		}
	}
	s.renderAccount(w, r, v)
}

func accountNotice(saved string) string {
	if saved == "password" {
		return "Password changed. Every other session for this account has been signed out."
	}
	return ""
}

// changeOwnPassword changes the signed-in account's own password.
//
// Requires the *current* password even though the request is already authenticated. A session is
// evidence that someone opened the browser, not that they are the account holder — without this,
// an unlocked laptop is a permanent account takeover.
func (s *Server) changeOwnPassword(w http.ResponseWriter, r *http.Request) {
	if !s.requireIdentity(w, r) {
		return
	}
	p := PrincipalFrom(r.Context())
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, err)
		return
	}
	current := r.PostFormValue("current")
	next := r.PostFormValue("password")
	confirm := r.PostFormValue("confirm")

	v := AccountView{Account: p.Account, CSRF: s.CSRFToken(r), MinChars: auth.MinPasswordLength,
		Required: p.Account.MustChangePassword}

	// Re-read with the verifier: the principal deliberately does not carry one.
	full, err := s.Identity.AccountByUsername(r.Context(), p.Account.Username)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	switch {
	case !auth.VerifyPassword(full.PasswordHash, current):
		// Throttled on the same key as sign-in, because this is a password oracle too: without
		// it, an attacker with a stolen session could brute-force the real password here.
		// The same pair as the login path: this is a password oracle too, so an attacker with a
		// stolen session could otherwise brute-force the real password here.
		key := auth.ThrottleKey(p.Account.Username, s.throttleIP(r))
		if !s.Gate.Enter() {
			v.Error = "The server is verifying too many passwords at once. Try again in a moment."
			s.renderAccountStatus(w, r, http.StatusServiceUnavailable, v)
			return
		}
		s.Gate.Leave()
		if ok, wait := s.Throttle.Allowed(key); !ok {
			v.Error = "Too many attempts. Try again in " + shortDuration(wait) + "."
			s.renderAccountStatus(w, r, http.StatusTooManyRequests, v)
			return
		}
		s.Throttle.Failed(key)
		v.Error = "The current password is not correct."
		s.renderAccountStatus(w, r, http.StatusUnauthorized, v)
		return
	case next != confirm:
		v.Error = "The two new passwords do not match."
		s.renderAccountStatus(w, r, http.StatusUnprocessableEntity, v)
		return
	}
	if err := auth.ValidatePassword(next); err != nil {
		v.Error = err.Error()
		s.renderAccountStatus(w, r, http.StatusUnprocessableEntity, v)
		return
	}
	if auth.VerifyPassword(full.PasswordHash, next) {
		v.Error = "That is the password you already have."
		s.renderAccountStatus(w, r, http.StatusUnprocessableEntity, v)
		return
	}

	verifier, err := auth.HashPassword(next)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.Identity.SetPassword(r.Context(), p.Account.UID, verifier); err != nil {
		s.fail(w, r, err)
		return
	}
	// Every session ends, including this one, and then a fresh one is issued. A password change
	// has to invalidate whatever else was holding the old one — that is most of the reason
	// someone changes a password in the first place.
	if _, err := s.Identity.DeleteSessionsOf(r.Context(), p.Account.UID); err != nil {
		s.Logger.Warn("could not end other sessions after a password change", "err", err)
	}
	fresh := p.Account
	fresh.MustChangePassword = false
	if err := s.signIn(w, r, fresh); err != nil {
		// The password did change; only the new session failed. Send them to the login form
		// rather than reporting a 500 that suggests the change was lost.
		s.Logger.Error("could not re-establish a session after a password change", "err", err)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.Logger.Info("password changed", "account", p.Account.Username)
	http.Redirect(w, r, "/account?saved=password", http.StatusSeeOther)
}

// ---------------------------------------------------------------------------
// Admin
// ---------------------------------------------------------------------------

// adminAccounts lists accounts and organisations for management.
func (s *Server) adminAccounts(w http.ResponseWriter, r *http.Request) {
	if !s.requireIdentity(w, r) {
		return
	}
	accounts, err := s.Identity.ListAccounts(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	orgs, err := s.Identity.ListOrganisations(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	admins, err := s.Identity.CountAdmins(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	p := PrincipalFrom(r.Context())
	v := AdminView{
		CSRF: s.CSRFToken(r), Roles: model.Roles(),
		Organisations: orgs, LastAdmin: admins <= 1,
		Notice:   r.URL.Query().Get("notice"),
		SelfID:   p.Account.UID,
		MinChars: auth.MinPasswordLength,
	}
	for _, a := range accounts {
		v.Accounts = append(v.Accounts, AccountRow{Account: a, Note: a.DescribeAccount()})
	}
	s.renderAdmin(w, r, v)
}

// createAccount adds a local account.
func (s *Server) createAccount(w http.ResponseWriter, r *http.Request) {
	if !s.requireIdentity(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, err)
		return
	}
	password := r.PostFormValue("password")
	if err := auth.ValidatePassword(password); err != nil {
		s.redirectTo(w, r, "/admin/accounts", "notice", err.Error())
		return
	}
	verifier, err := auth.HashPassword(password)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	role := model.Role(r.PostFormValue("role"))
	if !role.Valid() {
		// Refused rather than defaulted. Defaulting a bad role to viewer would hide a broken
		// form; defaulting it to anything higher would be a privilege bug.
		s.redirectTo(w, r, "/admin/accounts", "notice", "Pick a role for the new account.")
		return
	}
	a := model.Account{
		Username: strings.TrimSpace(r.PostFormValue("username")),
		Source:   model.AccountLocal, PasswordHash: verifier, Role: role,
		DisplayName: strings.TrimSpace(r.PostFormValue("displayName")),
		Email:       strings.TrimSpace(r.PostFormValue("email")),
		// Anyone whose password was chosen by someone else must change it. An admin who knows a
		// colleague's password can act as them, and the audit trail would name the wrong person.
		MustChangePassword: true,
	}
	created, err := s.Identity.CreateAccount(r.Context(), a)
	if err != nil {
		s.redirectTo(w, r, "/admin/accounts", "notice", err.Error())
		return
	}
	s.Logger.Info("account created", "account", created.Username, "role", created.Role,
		"by", actor(r))
	s.redirectTo(w, r, "/admin/accounts", "notice", "Created "+created.Username+
		". They will be asked to choose a new password when they first sign in.")
}

// updateAccount changes a role or the disabled flag.
func (s *Server) updateAccount(w http.ResponseWriter, r *http.Request) {
	if !s.requireIdentity(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, err)
		return
	}
	id := r.PathValue("id")
	account, err := s.Identity.AccountByID(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	p := PrincipalFrom(r.Context())

	role := model.Role(r.PostFormValue("role"))
	disabled := r.PostFormValue("disabled") == "on"

	// Two guards against locking the install out of its own administration. Both are checked
	// here rather than in the UI, because a hidden button is not a control.
	if account.Role == model.RoleAdmin && (role != model.RoleAdmin || disabled) {
		admins, err := s.Identity.CountAdmins(r.Context())
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if admins <= 1 {
			s.redirectTo(w, r, "/admin/accounts", "notice",
				"That is the last enabled admin. Promote another account first, or nobody "+
					"will be able to manage this install.")
			return
		}
	}
	if account.UID == p.Account.UID && disabled {
		s.redirectTo(w, r, "/admin/accounts", "notice",
			"You cannot disable the account you are signed in with.")
		return
	}

	previousRole, wasDisabled := account.Role, account.Disabled
	account.Role = role
	account.Disabled = disabled
	account.DisplayName = strings.TrimSpace(r.PostFormValue("displayName"))
	account.Email = strings.TrimSpace(r.PostFormValue("email"))
	if err := s.Identity.UpdateAccount(r.Context(), account); err != nil {
		s.redirectTo(w, r, "/admin/accounts", "notice", err.Error())
		return
	}

	// A change of authority must invalidate the sessions holding the old one. Otherwise a
	// demoted account keeps its old role until its cookie expires, which is the entire class of
	// bug server-side sessions exist to prevent.
	if previousRole != account.Role || (!wasDisabled && account.Disabled) {
		if n, err := s.Identity.DeleteSessionsOf(r.Context(), account.UID); err != nil {
			s.Logger.Error("could not end sessions after an authority change; the old role may "+
				"persist until the cookie expires", "account", account.Username, "err", err)
		} else if n > 0 {
			s.Logger.Info("ended sessions after an authority change",
				"account", account.Username, "sessions", n)
		}
	}
	s.Logger.Info("account updated", "account", account.Username, "role", account.Role,
		"disabled", account.Disabled, "by", p.Account.Username)
	s.redirectTo(w, r, "/admin/accounts", "notice", "Updated "+account.Username+".")
}

// resetPassword sets a new password for another account.
func (s *Server) resetPassword(w http.ResponseWriter, r *http.Request) {
	if !s.requireIdentity(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, err)
		return
	}
	id := r.PathValue("id")
	account, err := s.Identity.AccountByID(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	password := r.PostFormValue("password")
	if err := auth.ValidatePassword(password); err != nil {
		s.redirectTo(w, r, "/admin/accounts", "notice", err.Error())
		return
	}
	verifier, err := auth.HashPassword(password)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.Identity.SetPassword(r.Context(), id, verifier); err != nil {
		s.fail(w, r, err)
		return
	}
	// SetPassword clears must-change, so set it again: a password somebody else chose is a
	// password the account holder has to replace.
	account.MustChangePassword = true
	if err := s.Identity.UpdateAccount(r.Context(), account); err != nil {
		s.Logger.Error("could not flag a reset password for change", "account", account.Username, "err", err)
	}
	if _, err := s.Identity.DeleteSessionsOf(r.Context(), id); err != nil {
		s.Logger.Error("could not end sessions after a reset", "account", account.Username, "err", err)
	}
	s.Logger.Warn("password reset by an admin", "account", account.Username,
		"by", actor(r))
	s.redirectTo(w, r, "/admin/accounts", "notice",
		"Reset "+account.Username+". They are signed out everywhere and must choose a new password.")
}

// deleteAccount removes an account outright.
func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	if !s.requireIdentity(w, r) {
		return
	}
	id := r.PathValue("id")
	p := PrincipalFrom(r.Context())
	if id == p.Account.UID {
		s.redirectTo(w, r, "/admin/accounts", "notice",
			"You cannot delete the account you are signed in with.")
		return
	}
	account, err := s.Identity.AccountByID(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if account.Role == model.RoleAdmin {
		admins, err := s.Identity.CountAdmins(r.Context())
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if admins <= 1 {
			s.redirectTo(w, r, "/admin/accounts", "notice",
				"That is the last enabled admin and cannot be deleted.")
			return
		}
	}
	if !s.confirmByName(w, r, "POST /admin/accounts/{id}/delete", account.Username, "") {
		return
	}
	if err := s.Identity.DeleteAccount(r.Context(), id); err != nil {
		s.fail(w, r, err)
		return
	}
	s.Logger.Warn("account deleted", "account", account.Username, "by", p.Account.Username)
	s.redirectTo(w, r, "/admin/accounts", "notice", "Deleted "+account.Username+".")
}

// adminOrganisations manages organisations and their members.
func (s *Server) adminOrganisations(w http.ResponseWriter, r *http.Request) {
	if !s.requireIdentity(w, r) {
		return
	}
	orgs, err := s.Identity.ListOrganisations(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	accounts, err := s.Identity.ListAccounts(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	v := OrgAdminView{CSRF: s.CSRFToken(r), Roles: model.Roles(), Accounts: accounts,
		Notice: r.URL.Query().Get("notice"),
		// Read from the configuration and not from the rows, because that is where the truth is: an
		// organisation is claim-governed because the values name it, whether or not anybody has signed
		// in yet to have a membership created in it.
		ClaimGoverned: s.SSOMapping.GovernedOrganisations()}
	for _, o := range orgs {
		members, err := s.Identity.MembersOf(r.Context(), o.UID)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		v.Organisations = append(v.Organisations, OrgRow{Organisation: o, Members: members})
	}
	s.renderOrgAdmin(w, r, v)
}

func (s *Server) createOrganisation(w http.ResponseWriter, r *http.Request) {
	if !s.requireIdentity(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, err)
		return
	}
	o := model.Organisation{
		DisplayName: strings.TrimSpace(r.PostFormValue("displayName")),
		Description: strings.TrimSpace(r.PostFormValue("description")),
	}
	o.Name = strings.TrimSpace(r.PostFormValue("name"))
	created, err := s.Identity.CreateOrganisation(r.Context(), o)
	if err != nil {
		s.redirectTo(w, r, "/admin/organisations", "notice", err.Error())
		return
	}
	s.Logger.Info("organisation created", "organisation", created.Name,
		"by", actor(r))
	s.redirectTo(w, r, "/admin/organisations", "notice", "Created "+created.Name+".")
}

func (s *Server) deleteOrganisation(w http.ResponseWriter, r *http.Request) {
	if !s.requireIdentity(w, r) {
		return
	}
	id := r.PathValue("id")
	orgs, err := s.Identity.ListOrganisations(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	i := slices.IndexFunc(orgs, func(o model.Organisation) bool { return o.UID == id })
	if i < 0 {
		http.Error(w, "No such organisation.", http.StatusNotFound)
		return
	}
	if !s.confirmByName(w, r, "POST /admin/organisations/{id}/delete", orgs[i].Name, "") {
		return
	}
	if err := s.Identity.DeleteOrganisation(r.Context(), id); err != nil {
		s.fail(w, r, err)
		return
	}
	s.Logger.Warn("organisation deleted", "organisation", id,
		"by", actor(r))
	s.redirectTo(w, r, "/admin/organisations", "notice",
		"Deleted. Anything it owned is now owned by nobody and is visible by global role.")
}

func (s *Server) setMember(w http.ResponseWriter, r *http.Request) {
	if !s.requireIdentity(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, r, err)
		return
	}
	role := model.Role(r.PostFormValue("role"))
	if !role.Valid() {
		s.redirectTo(w, r, "/admin/organisations", "notice", "Pick a role.")
		return
	}
	m := model.Membership{
		AccountID:      r.PostFormValue("account"),
		OrganisationID: r.PathValue("id"),
		Role:           role,
	}
	if err := s.Identity.SetMembership(r.Context(), m); err != nil {
		s.redirectTo(w, r, "/admin/organisations", "notice", err.Error())
		return
	}
	// The role changed, so the sessions holding the old one must go — same reasoning as a global
	// role change.
	if _, err := s.Identity.DeleteSessionsOf(r.Context(), m.AccountID); err != nil {
		s.Logger.Error("could not end sessions after a membership change", "err", err)
	}
	s.redirectTo(w, r, "/admin/organisations", "notice", "Membership saved.")
}

func (s *Server) removeMember(w http.ResponseWriter, r *http.Request) {
	if !s.requireIdentity(w, r) {
		return
	}
	account := r.PathValue("account")
	if err := s.Identity.RemoveMembership(r.Context(), account, r.PathValue("id")); err != nil {
		s.fail(w, r, err)
		return
	}
	if _, err := s.Identity.DeleteSessionsOf(r.Context(), account); err != nil {
		s.Logger.Error("could not end sessions after removing a membership", "err", err)
	}
	s.redirectTo(w, r, "/admin/organisations", "notice", "Removed.")
}

// diagnostics serves the composition root's /debug/info body, behind the admin policy.
//
// Gated because it names the data directory, the catalog directory, the jobs namespace and the
// apiserver host. None of that is a credential, and all of it is a map of the deployment handed
// to whoever asks — which is why the audit called it a finding rather than a leak.
func (s *Server) diagnostics(w http.ResponseWriter, r *http.Request) {
	if s.Diagnostics == nil {
		http.NotFound(w, r)
		return
	}
	s.Diagnostics(w, r)
}

// organisationExists guards against a dangling owner.
//
// Checked against the list rather than by widening IdentityStore with a by-id lookup for one caller. A
// dangling organisation_id would be a definition nobody can see: not a leak, but a job that has quietly
// vanished from every screen, which is worse to diagnose.
//
// It exists because mayAssign cannot do this job: for an administrator it answers yes to any string, since
// an admin may assign every organisation — including one that is a typo.
func (s *Server) organisationExists(r *http.Request, id string) bool {
	if s.Identity == nil {
		return false
	}
	all, err := s.Identity.ListOrganisations(r.Context())
	if err != nil {
		// Refuse rather than assume. An owner that cannot be verified is an owner not worth writing.
		s.Logger.Warn("could not verify an organisation before assigning it", "err", err)
		return false
	}
	for _, o := range all {
		if o.UID == id {
			return true
		}
	}
	return false
}
