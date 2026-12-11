package ui

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"krow/internal/krow/model"
	"krow/internal/krow/oidc"
	"krow/internal/krow/store"
)

// Single sign-on, the two handlers and the account it produces.
//
// The provider half is internal/krow/oidc, which holds no per-request state and knows nothing about
// krow. This is the half that does: it puts one attempt's secrets in a cookie, turns verified claims
// into an account row, and hands the result to the same signIn the password form uses — so an SSO
// session and a local session are the same session, with the same idle timeout, the same CSRF token
// and the same server-side revocation.
//
// Local accounts are *not* disabled when SSO is configured, and that is deliberate. The bootstrap
// administrator is the way back in when the provider is unreachable, misconfigured, or has just
// rotated a client secret — and an operator locked out of the tool that runs their jobs by an outage
// in a different system is the failure mode this avoids. `--oidc-only` exists for installs whose
// policy forbids local passwords and who have accepted that trade.

// ssoStateCookie carries state, nonce and the PKCE verifier across the redirect.
//
// A cookie rather than a table, which is the same choice the CSRF token makes and for the same
// reason: it is the only piece of state a login needs, it lives for two minutes, and keeping it in a
// row would mean something to clean up, something to replicate across replicas, and a window in
// which a restart loses somebody's half-finished sign-in.
//
// The cookie is the secret. It is HttpOnly so a script cannot read it, SameSite=Lax so it survives
// the provider's top-level redirect back (Strict would not — the request arrives from another site),
// and short-lived so a stale one cannot be replayed.
const ssoStateCookie = "krow_sso"

// ssoStateSecureCookie is the __Host- form, used when the connection is secure. Same reasoning as
// the session cookie: the prefix is the strongest scoping a cookie can have, and it is unavailable
// over plain HTTP.
const ssoStateSecureCookie = "__Host-krow_sso"

// ssoStateTTL bounds how long a login attempt may take. Two minutes is generous for a redirect and
// a form, and short enough that a captured cookie is worthless by the time it is used.
const ssoStateTTL = 2 * time.Minute

// ssoState is what the cookie holds.
type ssoState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	// Next is where to land afterwards, already run through safeNext by the caller — so a crafted
	// `?next=https://elsewhere` cannot turn the sign-in flow into an open redirect.
	Next string `json:"r,omitempty"`
}

// SSOConfig is the identity-mapping half of single sign-on. The protocol half is oidc.Config.
type SSOConfig struct {
	// UsernameClaim, GroupsClaim, RoleMap and DefaultRole decide who the person is and what they may
	// do. Authentication answers the first; only this answers the second.
	UsernameClaim string
	GroupsClaim   string
	RoleMap       map[string]model.Role
	DefaultRole   model.Role
	// OrganisationMap maps a group claim to the organisations and roles it confers, keyed by the
	// *lowercased* group name — matching is case-insensitive for the same reason MapRole's is.
	//
	// A slice per group, because a group may legitimately grant into two organisations. Keying one
	// grant per group would have made the second expressible only by inventing a second directory
	// group, which is a limitation in krow being paid for in somebody else's IdP.
	//
	// Parsed and validated at startup — see parseOrganisationMap in cmd/krow — so a values typo is a
	// boot failure rather than a mystery at one person's first sign-in.
	OrganisationMap map[string][]OrgGrant
	// Only removes the local password form. Off by default: the bootstrap administrator is the way
	// back in when the provider is unreachable, and an operator locked out of their job runner by an
	// outage somewhere else is a worse failure than a password box nobody uses.
	Only bool
}

// OrgGrant is one organisation-and-role that a group claim confers.
type OrgGrant struct {
	// Organisation is the DNS-label *name*, never an id. The values file is written by a person and a
	// ULID is not something a person can write — and an id in a values file would break the moment
	// the organisation was deleted and recreated, which is a name that still resolves.
	Organisation string
	// Role is the role inside that organisation. Combined with the global role by model.Stronger at
	// read time, exactly like a membership an administrator set.
	Role model.Role
	// Group is the claim value as the operator wrote it, kept only so an organisation this creates can
	// say which claim produced it. The lookup key is lowercased, so this is the one place the original
	// casing survives.
	Group string
}

// GovernedOrganisations is the set of organisation names the map can grant into.
//
// It is the discriminator the reconciliation in applyOrganisationMap turns on, so it lives beside the
// map rather than being rebuilt at each call site: two different answers to "which organisations does
// the mapping own" would mean adding into one set and removing from another.
func (c SSOConfig) GovernedOrganisations() map[string]bool {
	if len(c.OrganisationMap) == 0 {
		return nil
	}
	out := map[string]bool{}
	for _, grants := range c.OrganisationMap {
		for _, g := range grants {
			out[g.Organisation] = true
		}
	}
	return out
}

// ssoEnabled reports whether a provider is wired.
func (s *Server) ssoEnabled() bool { return s.SSO != nil }

// startSSO redirects to the provider.
//
// A POST, like every other state-changing route here — and this one changes state in the browser (it
// sets a cookie) and makes krow issue an outbound request. A GET would be fired by a link
// prefetcher, which would mint a login attempt nobody asked for and overwrite the cookie of one
// somebody was in the middle of.
func (s *Server) startSSO(w http.ResponseWriter, r *http.Request) {
	if !s.ssoEnabled() {
		http.NotFound(w, r)
		return
	}
	start, err := s.SSO.AuthCodeURL()
	if err != nil {
		s.Logger.Error("could not begin an SSO sign-in", "err", err)
		s.renderLoginError(w, r, "Single sign-on could not be started. An administrator should check "+
			"krow's logs; the local sign-in below still works.")
		return
	}
	blob, err := json.Marshal(ssoState{
		State: start.State, Nonce: start.Nonce, Verifier: start.Verifier,
		Next: safeNext(r.FormValue("next")),
	})
	if err != nil {
		s.Logger.Error("could not encode the SSO state", "err", err)
		s.renderLoginError(w, r, "Single sign-on could not be started.")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     s.ssoCookieName(),
		Value:    base64.RawURLEncoding.EncodeToString(blob),
		Path:     "/",
		HttpOnly: true,
		Secure:   s.Auth.Secure,
		// Lax and not Strict: the callback arrives as a top-level navigation from the provider's
		// site, and Strict would withhold the cookie on exactly that request — which presents as
		// "sign-in always fails" with nothing in any log to explain it.
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(ssoStateTTL.Seconds()),
	})
	http.Redirect(w, r, start.URL, http.StatusSeeOther)
}

// completeSSO handles the provider's redirect back.
//
// A GET, unavoidably: it is where the provider sends the browser. That is why everything this reads
// is either compared against the cookie (the state) or spent exactly once at the token endpoint (the
// code) — there is no parameter here that is trusted on its own.
func (s *Server) completeSSO(w http.ResponseWriter, r *http.Request) {
	if !s.ssoEnabled() {
		http.NotFound(w, r)
		return
	}
	// The cookie is cleared whatever happens next. A login attempt is single-use, and leaving a
	// spent one in place is leaving a replayable verifier in a browser.
	state, ok := s.takeSSOState(w, r)
	if !ok {
		s.renderLoginError(w, r, "That sign-in took too long or was started somewhere else. Try again.")
		return
	}

	if problem := r.URL.Query().Get("error"); problem != "" {
		// The provider refused. Its own description is the useful part and is safe to show: it
		// describes krow's registration, not the user.
		detail := r.URL.Query().Get("error_description")
		s.Logger.Info("the identity provider refused a sign-in", "error", problem, "detail", detail)
		s.renderLoginError(w, r, "The identity provider refused the sign-in: "+
			firstNonEmpty(detail, problem))
		return
	}
	// Constant-time, because this is the value that decides whether the code belongs to this
	// browser — the login-CSRF check.
	if !sameToken(state.State, r.URL.Query().Get("state")) {
		s.Logger.Warn("an SSO callback arrived with a state that does not match the cookie")
		s.renderLoginError(w, r, "That sign-in could not be verified. Try again.")
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		s.renderLoginError(w, r, "The identity provider returned no authorization code.")
		return
	}

	claims, err := s.SSO.Exchange(r.Context(), code, oidc.Start{
		State: state.State, Nonce: state.Nonce, Verifier: state.Verifier,
	})
	if err != nil {
		s.Logger.Error("could not complete an SSO sign-in", "err", err)
		s.renderLoginError(w, r, "The sign-in could not be completed. An administrator should check "+
			"krow's logs.")
		return
	}

	account, err := s.accountFor(r, claims)
	if err != nil {
		s.Logger.Error("could not provision an SSO account", "subject", claims.Subject, "err", err)
		s.renderLoginError(w, r, err.Error())
		return
	}
	if err := s.signIn(w, r, account); err != nil {
		s.Logger.Error("could not create a session for an SSO sign-in", "user", account.Username, "err", err)
		s.renderLoginError(w, r, "Signed in, but the session could not be created. Try again.")
		return
	}
	s.Logger.Info("signed in through single sign-on",
		"user", account.Username, "role", account.Role, "subject", claims.Subject)
	http.Redirect(w, r, firstNonEmpty(state.Next, "/"), http.StatusSeeOther)
}

// accountFor turns verified claims into the account the session is for, and puts that account in the
// organisations its groups grant.
//
// Two steps, in that order, because a membership needs an account id to hang on.
func (s *Server) accountFor(r *http.Request, claims oidc.Claims) (model.Account, error) {
	username, from := claims.UsernameFrom(s.SSOMapping.UsernameClaim)
	if username == "" {
		return model.Account{}, errors.New("your identity provider returned no usable username. " +
			"An administrator can point krow at a different claim with --oidc-username-claim")
	}
	if from == "email" && claims.EmailUnverified() {
		// The handle would come from an address the provider itself says nobody verified — which is
		// exactly the claim a person can set to somebody else's. Refused rather than falling through to
		// `sub`: a handle that silently differs from what the same person got last time is a second
		// account, and the fix belongs at the provider.
		return model.Account{}, errors.New("your identity provider says your email address is not " +
			"verified, and krow would name your account after it. Verify the address with your " +
			"provider, or ask an administrator to point --oidc-username-claim at another claim")
	}
	groups := claims.Groups(s.SSOMapping.GroupsClaim)
	account, err := s.upsertSSOAccount(r, claims, username,
		MapRole(groups, s.SSOMapping.RoleMap, s.SSOMapping.DefaultRole))
	if err != nil {
		return model.Account{}, err
	}
	if err := s.applyOrganisationMap(r.Context(), account, groups); err != nil {
		return model.Account{}, err
	}
	return account, nil
}

// upsertSSOAccount is the account half of accountFor.
//
// Just-in-time provisioning: the first sign-in creates the row, later ones update the profile. The
// row exists so roles and memberships have something to hang on and so the archive can attribute a
// launch to somebody — it holds no password, and a SQL CHECK enforces that.
//
// **The account is the subject, not the handle** (audit SEC-18). The handle is a sanitised, mutable
// claim — `a.b+x` and `A.B x` both become `a.b-x`, and a user may be able to change it at the
// provider — so finding the account by it let two people the provider keeps apart share one krow
// account and its memberships. `sub` is the one claim OIDC guarantees stable and unique per issuer, so
// it is looked up first, and a handle already held by a *different* subject is refused.
//
// An account created before krow stored subjects has none; the first subject to sign in with its handle
// binds it, once — the rule every sign-in followed until then, spent a last time and then closed.
//
// **The role is recomputed on every sign-in**, and that is the point of mapping it from a claim
// rather than storing it once: removing somebody from the admins group in the IdP has to take their
// admin away here at their next sign-in, or the mapping is decoration. The cost is that an
// administrator cannot promote an SSO user from krow's own screens — the IdP is the source of truth,
// which is what an organisation with an IdP asked for.
func (s *Server) upsertSSOAccount(r *http.Request, claims oidc.Claims, username string, role model.Role) (model.Account, error) {
	ctx := r.Context()
	// By subject first. A read failure is not "no such account" here: falling through would try the
	// handle, and an outage must not change which account a person lands in.
	existing, err := s.Identity.AccountBySubject(ctx, claims.Subject)
	switch {
	case err == nil:
		// The handle the provider sends today may differ from the one the account was created with —
		// a renamed user. The account keeps its name: it is what the archive and the Activity Stream
		// attribute to, and a rename is an administrator's decision rather than a side effect of
		// signing in.
		return s.refreshSSOAccount(ctx, existing, claims, role)
	case !errors.Is(err, store.ErrNoAccount):
		return model.Account{}, err
	}

	// AccountByUsername reports "no such account" and a read failure as the same error — the login
	// path relies on that too, deliberately, so a response can never say whether an account exists.
	// Here the consequence is that a transient read failure looks like a first sign-in and falls
	// through to CreateAccount. That is safe rather than merely tolerable: the username column is
	// UNIQUE, so the create fails loudly instead of producing a second account for one person.
	existing, err = s.Identity.AccountByUsername(ctx, username)
	if err == nil {
		if existing.Source != model.AccountOIDC {
			// A local account already holds that handle. Refused rather than adopted: taking it over
			// would let anyone who can obtain that claim from the provider inherit whatever the local
			// account could do — including the bootstrap administrator.
			return model.Account{}, errors.New("a local account already uses that username. " +
				"An administrator must rename or remove it before you can sign in with SSO")
		}
		if existing.Subject != "" {
			// Somebody else, as far as the provider is concerned, already signs in under this handle.
			// Logged with both subjects so an administrator can tell a collision from a re-created
			// IdP user; the page names neither.
			s.Logger.Warn("refused a single sign-on: the username belongs to another subject",
				"user", username, "subject", claims.Subject, "account_subject", existing.Subject)
			return model.Account{}, errors.New("another identity already uses that username in krow. " +
				"An administrator must resolve the collision — at the provider, or by pointing " +
				"--oidc-username-claim at a claim that tells the two apart")
		}
		if err := s.Identity.BindSubject(ctx, existing.UID, claims.Subject); err != nil {
			return model.Account{}, err
		}
		existing.Subject = claims.Subject
		s.Logger.Info("bound a single sign-on subject to an existing account",
			"user", existing.Username, "subject", claims.Subject)
		return s.refreshSSOAccount(ctx, existing, claims, role)
	}

	account := model.Account{
		Username:    username,
		DisplayName: firstNonEmpty(claims.Name, username),
		Email:       claims.Email,
		Source:      model.AccountOIDC,
		Subject:     claims.Subject,
		Role:        role,
	}
	created, err := s.Identity.CreateAccount(ctx, account)
	if err != nil {
		return model.Account{}, err
	}
	s.Logger.Info("created an account from single sign-on",
		"user", created.Username, "role", created.Role)
	return created, nil
}

// refreshSSOAccount writes what the provider says about an account it has already been matched to.
func (s *Server) refreshSSOAccount(ctx context.Context, existing model.Account, claims oidc.Claims, role model.Role) (model.Account, error) {
	if existing.Disabled {
		// Disabled in krow beats permitted by the provider. It is the local off switch, and an
		// off switch that a re-login undoes is not one.
		return model.Account{}, errors.New("that account is disabled")
	}
	existing.Role = role
	existing.DisplayName = firstNonEmpty(claims.Name, existing.DisplayName)
	existing.Email = claims.Email
	if err := s.Identity.UpdateAccount(ctx, existing); err != nil {
		return model.Account{}, err
	}
	return existing, nil
}

// applyOrganisationMap makes the account's memberships equal what its group claims justify.
//
// The same reasoning as the global role one step above, one scope down: an organisation membership is
// authorisation, and authorisation read from a claim has to be *recomputed* rather than stored, or
// removing somebody from a directory group changes nothing here and the mapping is decoration. So
// this adds, updates **and removes**, every sign-in.
//
// It passes the product's razor. Nothing here is on the critical path of a running job: a Job already
// in the cluster keeps running whatever this writes, and if the whole SQLite file were deleted the
// next sign-in would rebuild every row of it from the IdP and the values. The organisation rows and
// the membership rows are a projection of two sources of truth that both live outside krow.
//
// # Which memberships this may remove, and how it tells them apart
//
// A membership an administrator set by hand must survive. There is no provenance column and
// deliberately none — that would be persisted state whose only purpose is to remember a decision the
// values already express — so the discriminator is the values themselves: **the map owns exactly the
// organisations it names.** Inside one of those, membership is claim-derived and is reconciled;
// outside, the map has no opinion and nothing is touched.
//
// The consequence to be honest about, and it is on the organisations screen rather than only here: an
// administrator who hand-adds somebody to a *mapped* organisation will see that grant disappear at
// that person's next sign-in. That is the same trade the global role already makes, and it is the
// right way round — an operator who declared `apps` claim-governed asked for the directory to decide
// who is in `apps`. Hand-managed organisations are the ones left out of the map.
func (s *Server) applyOrganisationMap(ctx context.Context, account model.Account, groups []string) error {
	if len(s.SSOMapping.OrganisationMap) == 0 {
		return nil
	}
	// Never for a local account. upsertSSOAccount already refuses to adopt one, so this is the belt —
	// but it is the belt on the thing that would matter most: the bootstrap administrator silently
	// losing a membership because a claim did not mention it.
	if account.Source != model.AccountOIDC {
		return nil
	}

	// want is the set of memberships the claims justify right now, by organisation id.
	//
	// Strongest role wins where two groups grant into one organisation, for MapRole's reason: the
	// alternative depends on the order the provider serialised a set in, which is not an order.
	want := map[string]model.Role{}
	for _, g := range groups {
		for _, grant := range s.SSOMapping.OrganisationMap[strings.ToLower(strings.TrimSpace(g))] {
			org, err := s.ensureOrganisation(ctx, grant)
			if err != nil {
				return err
			}
			want[org.UID] = model.Stronger(want[org.UID], grant.Role)
		}
	}

	// governed is every organisation the map names, resolved to an id — the set this is allowed to
	// remove from. A name the map mentions but that does not exist yet contributes nothing, which is
	// correct: no membership can exist in an organisation that does not.
	governed := map[string]bool{}
	for id := range want {
		governed[id] = true
	}
	for name := range s.SSOMapping.GovernedOrganisations() {
		org, err := s.Identity.OrganisationByName(ctx, name)
		if err != nil {
			// Absent, or unreadable. Both are treated as "not governed", which is the fail-safe
			// direction for a *removal*: not knowing whether the map owns an organisation must leave a
			// membership alone rather than delete one an administrator granted.
			continue
		}
		governed[org.UID] = true
	}

	have, err := s.Identity.MembershipsOf(ctx, account.UID)
	if err != nil {
		// Refuse the sign-in rather than continue. Continuing would apply the additions and skip the
		// removals, which leaves exactly the stale membership this whole function exists to remove —
		// and the session would then be *granted* on it. resolveSession narrows on the same failure;
		// this is the same fail-closed direction at the point where the data is written.
		return fmt.Errorf("your organisation memberships could not be read, so single sign-on could "+
			"not apply them. Try again; if it persists an administrator should check krow's logs: %w", err)
	}

	for id, role := range want {
		if have[id] == role {
			continue
		}
		if err := s.Identity.SetMembership(ctx, model.Membership{
			AccountID: account.UID, OrganisationID: id, Role: role,
		}); err != nil {
			return fmt.Errorf("your single sign-on groups grant a role krow could not record. An "+
				"administrator should check --oidc-organisation-map and krow's logs: %w", err)
		}
		s.Logger.Info("single sign-on set an organisation membership from a group claim",
			"user", account.Username, "organisation", id, "role", role)
	}
	for id := range have {
		if _, justified := want[id]; justified || !governed[id] {
			continue
		}
		if err := s.Identity.RemoveMembership(ctx, account.UID, id); err != nil {
			return fmt.Errorf("your single sign-on groups no longer grant a membership krow could not "+
				"remove. An administrator should check krow's logs: %w", err)
		}
		s.Logger.Info("single sign-on removed an organisation membership no group claim justifies",
			"user", account.Username, "organisation", id)
	}
	return nil
}

// ensureOrganisation resolves a granted organisation by name, creating it if it is absent.
//
// Create-if-missing, mirroring store.EnsureDefaultOrganisation — including the part that matters,
// which is distinguishing "no such row" from "could not read". Treating a read failure as absent
// would attempt a create, hit the unique index on the name and refuse the sign-in with a message
// about a duplicate rather than about the database.
//
// The name is **not** derived from the group and is never slugified: it is the name the operator wrote
// in the values, refused at startup if it is not a DNS label. A slug would mean the values say
// "Platform SRE" and the product shows `platform-sre`, and an administrator comparing the two has
// nothing to explain the organisation they did not expect.
func (s *Server) ensureOrganisation(ctx context.Context, grant OrgGrant) (model.Organisation, error) {
	org, err := s.Identity.OrganisationByName(ctx, grant.Organisation)
	if err == nil {
		return org, nil
	}
	if !errors.Is(err, store.ErrNoAccount) {
		return model.Organisation{}, fmt.Errorf("organisation %q, which your single sign-on group "+
			"grants a role in, could not be read. An administrator should check krow's logs: %w",
			grant.Organisation, err)
	}
	created, err := s.Identity.CreateOrganisation(ctx, model.Organisation{
		ObjectMeta:  model.ObjectMeta{Name: grant.Organisation},
		DisplayName: grant.Group,
		// The description is the whole reason an administrator looking at the organisations screen is
		// not left wondering where this row came from. It names the claim, which is where the fix is.
		Description: "Created from the single sign-on group " + grant.Group +
			". Membership in it is recomputed from that group at every sign-in.",
	})
	if err != nil {
		return model.Organisation{}, fmt.Errorf("organisation %q, which your single sign-on group "+
			"grants a role in, does not exist and could not be created. An administrator should "+
			"check --oidc-organisation-map and krow's logs: %w", grant.Organisation, err)
	}
	s.Logger.Info("created an organisation from a single sign-on group claim",
		"organisation", created.Name, "group", grant.Group)
	return created, nil
}

// renderLoginError puts a sentence on the sign-in page.
//
// The sign-in page and not a bare 500, because the person is mid-task and the useful thing to tell
// them is what to try next — which for every failure here is either "try again" or "an administrator
// should look at the logs". The detail that would identify *which* provider misconfiguration it was
// is in the log, deliberately: it is a fact about krow's registration, and the login page is the one
// screen an unauthenticated stranger can read.
func (s *Server) renderLoginError(w http.ResponseWriter, r *http.Request, notice string) {
	s.renderLoginStatus(w, r, http.StatusUnauthorized, s.loginView(r, notice))
}

// loginView is the sign-in page's model, assembled in one place so the SSO fields cannot be filled
// in on one path and forgotten on another — the failure the notification pickers had before
// formOptions existed.
func (s *Server) loginView(r *http.Request, notice string) LoginView {
	v := LoginView{
		Next:    safeNext(r.FormValue("next")),
		Notice:  notice,
		SSONote: s.Auth.SSONote,
	}
	if s.ssoEnabled() {
		v.SSOEnabled = true
		v.SSOLabel = firstNonEmpty(s.SSOLabel, "Sign in with single sign-on")
		v.SSOOnly = s.SSOMapping.Only
	}
	return v
}

// MapRole turns a group list into a krow role.
//
// The *strongest* match wins rather than the first. A person in both `developers` and `platform-sre`
// gets the higher of the two mappings, which is the reading everybody expects — and the alternative,
// first-match, would make the result depend on the order the provider happened to serialise a set
// in, which is not an order at all.
//
// Group names are matched case-insensitively. Directory group names are not consistently cased
// across providers, and a role that silently did not apply because of a capital letter is the kind
// of failure nobody thinks to look for.
func MapRole(groups []string, mapping map[string]model.Role, fallback model.Role) model.Role {
	if !fallback.Valid() {
		// Viewer and never admin. Authentication says who somebody is; it must never be what decides
		// that an unmapped person may create jobs.
		fallback = model.RoleViewer
	}
	lower := make(map[string]model.Role, len(mapping))
	for group, role := range mapping {
		lower[strings.ToLower(strings.TrimSpace(group))] = role
	}
	best := fallback
	for _, g := range groups {
		if role, ok := lower[strings.ToLower(strings.TrimSpace(g))]; ok && role.Valid() {
			best = model.Stronger(best, role)
		}
	}
	return best
}

// takeSSOState reads the attempt cookie and clears it, whatever it contained.
func (s *Server) takeSSOState(w http.ResponseWriter, r *http.Request) (ssoState, bool) {
	http.SetCookie(w, &http.Cookie{
		Name: s.ssoCookieName(), Value: "", Path: "/", HttpOnly: true,
		Secure: s.Auth.Secure, SameSite: http.SameSiteLaxMode, MaxAge: -1,
	})
	c, err := r.Cookie(s.ssoCookieName())
	if err != nil || c.Value == "" {
		return ssoState{}, false
	}
	blob, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return ssoState{}, false
	}
	var st ssoState
	if err := json.Unmarshal(blob, &st); err != nil || st.State == "" || st.Verifier == "" {
		return ssoState{}, false
	}
	return st, true
}

func (s *Server) ssoCookieName() string {
	if s.Auth.Secure {
		return ssoStateSecureCookie
	}
	return ssoStateCookie
}
