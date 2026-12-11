package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"time"

	"krow/internal/krow/auth"
	"krow/internal/krow/model"
	"krow/internal/krow/oidc"
	"krow/internal/krow/store"
	"krow/internal/krow/ui"
)

// Identity wiring, and the two decisions in it that are not obvious.
//
// **The bootstrap account.** An install with authentication enabled and no accounts is an install
// nobody can enter, so one is seeded. The password is not invented and not printed to a log where
// it would live for ever: it is taken from a flag, or — in demo mode only — set to the documented
// `admin`/`admin`. Either way the account is flagged must-change-password, so a known credential
// cannot sit in place unremarked.
//
// **The sweep.** Expired sessions are deleted on a timer. That is a timer in the product, which
// this codebase is otherwise hostile to — see docs/DESIGN.md. It is admissible here for a reason that
// does not generalise: it deletes nothing that anything reads. Session expiry is enforced in SQL
// on every lookup, so a row the sweep has not reached is *already* unusable; the sweep only
// reclaims space. If it never ran, no access decision would change.

// bootstrapAdmin is the well-known demo credential.
//
// Deliberately a constant rather than generated, because the point of demo mode is that the
// documentation can say what to type. It is only ever used when --demo is set.
const (
	demoAdminUser     = "admin"
	demoAdminPassword = "admin"
)

// wireIdentity prepares the identity half and returns what the UI needs.
//
// Returns a nil IdentityStore when authentication is off, which is the value ui.Server treats as
// "no authentication" — a supported mode for an install already behind an authenticating proxy.
func wireIdentity(ctx context.Context, cfg config, defs *store.Store, logger *slog.Logger) (ui.IdentityStore, error) {
	if !cfg.auth {
		// Said loudly and once. An unauthenticated krow is a remote code execution endpoint for
		// anything that can reach it, which the chart's own guards are about — but a flag can be
		// turned off without touching the chart, so the binary says it too.
		logger.Warn("authentication is DISABLED: anyone who can reach this UI can create a Job " +
			"that runs arbitrary code in the jobs namespace. Only correct behind an " +
			"authenticating proxy, a VPN or a mesh. Enable it with --auth.")
		return nil, nil
	}

	if err := seedBootstrapAccount(ctx, cfg, defs, logger); err != nil {
		return nil, err
	}
	// After seeding, never instead of it. On a fresh install the seed creates the account and this
	// is a no-op; on a locked-out install the seed does nothing and this is the way back in.
	if err := resetAdminPassword(ctx, cfg, defs, logger); err != nil {
		return nil, err
	}
	if err := seedDefaultOrganisation(ctx, defs, logger); err != nil {
		return nil, err
	}
	return defs, nil
}

// seedBootstrapAccount creates the first admin if there is none.
func seedBootstrapAccount(ctx context.Context, cfg config, defs *store.Store, logger *slog.Logger) error {
	n, err := defs.CountAccounts(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		// Existing install. Warn if it has no usable administrator, because that is a state the
		// product cannot fix from inside — every admin route needs an admin to reach it.
		admins, err := defs.CountAdmins(ctx)
		if err != nil {
			return err
		}
		if admins == 0 {
			logger.Error("this install has accounts but no enabled administrator. Nobody can " +
				"manage accounts or organisations. Re-run with --bootstrap-admin-password to " +
				"create one.")
		}
		return nil
	}

	username, password := cfg.bootstrapUser, cfg.bootstrapPassword
	switch {
	case cfg.demo && password == "":
		username, password = demoAdminUser, demoAdminPassword
		logger.Warn("demo mode: seeding the documented admin/admin account. It is flagged "+
			"must-change-password, and this is not a credential to expose to a network.",
			"username", username)
	case password == "":
		// Refused rather than guessed. Generating one and printing it would put a live password
		// in a log aggregator for ever; leaving the install with no account would make it
		// unusable and the reason invisible.
		return fmt.Errorf("authentication is enabled and there are no accounts yet. " +
			"Set --bootstrap-admin-password (or KROW_BOOTSTRAP_ADMIN_PASSWORD) to create the " +
			"first administrator. It will be required to change it on first sign-in")
	default:
		logger.Info("seeding the first administrator from --bootstrap-admin-password",
			"username", username)
	}

	verifier, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	a := model.Account{
		Username: username, Source: model.AccountLocal, PasswordHash: verifier,
		Role: model.RoleAdmin, DisplayName: "Administrator",
		// Always. A password supplied by a flag is a password in a shell history, a Helm values
		// file and a CI log.
		MustChangePassword: true,
	}
	if _, err := defs.CreateAccount(ctx, a); err != nil {
		return fmt.Errorf("seed the first administrator: %w", err)
	}
	logger.Warn("first administrator created; it must choose a new password on first sign-in",
		"username", username)
	return nil
}

// sweepSessions deletes expired sessions and stale throttle entries.
//
// See the note at the top of this file for why a timer is acceptable here and is not a precedent:
// nothing this deletes is read by an access decision. Hourly, because the only cost of a late
// sweep is a few rows.
func sweepSessions(ctx context.Context, defs *store.Store, throttle *auth.Throttle, logger *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n, err := defs.SweepSessions(ctx); err != nil {
				logger.Warn("could not sweep expired sessions", "err", err)
			} else if n > 0 {
				logger.Info("swept expired sessions", "rows", n)
			}
			throttle.Sweep()
		}
	}
}

// parseTrustedProxies turns the flag into networks.
//
// A bare address is accepted and treated as a /32 or /128, because "the ingress controller is
// 10.244.0.7" is how an operator thinks about it and demanding /32 would be pedantry with a
// misconfiguration as the failure mode. An unparseable entry fails startup rather than being
// skipped: silently trusting nobody when the operator meant to trust somebody produces a lockout
// aimed at the wrong person, which is exactly the failure this flag exists to prevent.
func parseTrustedProxies(raw string) ([]*net.IPNet, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var out []*net.IPNet
	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if _, network, err := net.ParseCIDR(entry); err == nil {
			out = append(out, network)
			continue
		}
		ip := net.ParseIP(entry)
		if ip == nil {
			return nil, fmt.Errorf("--trusted-proxy-cidrs: %q is neither an address nor a CIDR", entry)
		}
		bits := 32
		if ip.To4() == nil {
			bits = 128
		}
		out = append(out, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
	}
	return out, nil
}

// resetAdminPassword re-applies a password from configuration to an existing administrator.
//
// This is the documented recovery path for the one state the product cannot repair from inside: the
// only administrator's password is lost, and every admin route needs an admin to reach it.
// `schema/krow/0004_identity.sql` rejected reset tokens and email verification — "an operator who
// has lost the admin password has kubectl" — and this is that sentence made executable. Editing a
// Secret and restarting *is* kubectl; deleting rows out of SQLite by hand, which is what the absence
// of this left people doing, is not a procedure anyone should have to invent under pressure.
//
// **It is a separate key from the bootstrap password, and that separation is the whole design.**
// Making `KROW_BOOTSTRAP_ADMIN_PASSWORD` authoritative on every start would have been less code and
// a trap: the account is created must-change-password, so every pod restart — a node drain, a chart
// upgrade, an OOM kill — would revert whatever password the administrator had chosen and demand a
// new one. A recovery must be something an operator asks for, once, on purpose.
//
// Three consequences worth keeping:
//
//   - It sets must-change-password and ends every session of that account. The value came from a
//     Secret and a Helm release history, so it is a way back in and not a password.
//   - It is idempotent and loud. Left in place it re-applies on each start, which is why the log
//     line says to remove it — a permanent reset key is a permanent backdoor.
//   - It never *creates* an account. Seeding is seedBootstrapAccount's job and refuses to guess;
//     this only rewrites a verifier on an administrator that already exists, so a typo in the
//     username fails visibly instead of quietly minting a second admin.
func resetAdminPassword(ctx context.Context, cfg config, defs *store.Store, logger *slog.Logger) error {
	if cfg.resetAdminPassword == "" {
		return nil
	}
	username := cfg.bootstrapUser

	account, err := defs.AccountByUsername(ctx, username)
	if err != nil {
		// Named, and fatal. An operator who set this key is locked out and waiting; failing
		// silently would leave them re-reading logs for a line that never comes.
		return fmt.Errorf("password reset requested for %q, but that account could not be read "+
			"(check --bootstrap-admin matches the username you mean): %w", username, err)
	}
	if account.Role != model.RoleAdmin {
		return fmt.Errorf("password reset requested for %q, which is a %s and not an administrator. "+
			"Refusing: this path exists to restore administrative access, not to change anybody's "+
			"password from the outside", username, account.Role)
	}

	verifier, err := auth.HashPassword(cfg.resetAdminPassword)
	if err != nil {
		return err
	}
	if err := defs.SetPassword(ctx, account.UID, verifier); err != nil {
		return fmt.Errorf("reset the administrator's password: %w", err)
	}
	// SetPassword clears must-change — correct when a person chooses their own password, wrong
	// here: this value lives in a Secret and in Helm's release history, so it is a way back in and
	// must be replaced at the first sign-in.
	account.MustChangePassword = true
	account.Disabled = false // a disabled sole admin is the same lockout by another route
	if err := defs.UpdateAccount(ctx, account); err != nil {
		return fmt.Errorf("flag the administrator must-change-password: %w", err)
	}
	ended, err := defs.DeleteSessionsOf(ctx, account.UID)
	if err != nil {
		return fmt.Errorf("end the administrator's sessions: %w", err)
	}

	logger.Warn("ADMIN PASSWORD RESET from configuration. The account must choose a new password "+
		"at the next sign-in, and every existing session was ended. Remove the reset key now: left "+
		"in place it re-applies on every start, which is a permanent way in for anyone who can read "+
		"that Secret.",
		"username", username, "sessionsEnded", ended)
	return nil
}

// seedDefaultOrganisation makes sure there is somewhere for everything to belong, and that every
// administrator can see it.
//
// Migration 0007 creates this organisation and moves every previously-unowned row into it. This covers the
// two cases the migration cannot: a fresh database, where it ran against empty tables and there was
// nothing to move, and an install where somebody deleted the row afterwards.
//
// It matters because "" is no longer a scope any non-administrator is admitted to. Without an
// organisation to put things in, the credential form has nothing to offer in a field it marks required,
// and a newly-seeded administrator signs in to a product where nothing can be created.
//
// Idempotent, and quiet when there is nothing to do — a line on every start about a row that already
// existed is noise that trains people to skip the log.
func seedDefaultOrganisation(ctx context.Context, defs *store.Store, logger *slog.Logger) error {
	org, err := defs.EnsureDefaultOrganisation(ctx)
	if err != nil {
		return fmt.Errorf("ensure the default organisation exists: %w", err)
	}

	// Every administrator joins it. Not every account: an author who belongs to one organisation should
	// not silently gain sight of another, and that is the whole content of the segregation. An admin reads
	// unrestricted anyway, so this is about the *pickers* — the ownership field offers what you are a
	// member of, so an admin who is a member of nothing cannot assign anything anywhere.
	accounts, err := defs.ListAccounts(ctx)
	if err != nil {
		return fmt.Errorf("list accounts while seeding the default organisation: %w", err)
	}
	added := 0
	for _, a := range accounts {
		if a.Role != model.RoleAdmin {
			continue
		}
		memberships, err := defs.MembershipsOf(ctx, a.UID)
		if err != nil {
			return fmt.Errorf("read memberships of %s: %w", a.Username, err)
		}
		if _, already := memberships[org.UID]; already {
			continue
		}
		if err := defs.SetMembership(ctx, model.Membership{
			AccountID: a.UID, OrganisationID: org.UID, Role: model.RoleAdmin,
		}); err != nil {
			return fmt.Errorf("add %s to the default organisation: %w", a.Username, err)
		}
		added++
	}
	if added > 0 {
		logger.Info("added administrators to the default organisation so they can assign ownership",
			"organisation", org.Name, "accounts", added)
	}
	return nil
}

// wireSSO discovers the identity provider and builds the claim-to-role mapping.
//
// At startup and never lazily. Discovery is one HTTP call and it is the one that says whether the
// issuer URL is right, whether the client is registered, and whether the token endpoint is TLS — all
// of which are configuration mistakes an operator wants at boot, not at the moment somebody tries to
// sign in.
func wireSSO(ctx context.Context, cfg config, logger *slog.Logger) (*oidc.Provider, ui.SSOConfig, error) {
	provider, err := oidc.Discover(ctx, oidc.Config{
		Issuer:        cfg.oidcIssuer,
		ClientID:      cfg.oidcClientID,
		ClientSecret:  cfg.oidcClientSecret,
		RedirectURL:   cfg.oidcRedirectURL,
		Scopes:        splitList(cfg.oidcScopes),
		UsernameClaim: cfg.oidcUsernameClaim,
		CAFile:        cfg.oidcCAFile,
	})
	if err != nil {
		return nil, ui.SSOConfig{}, err
	}

	roleMap, err := parseRoleMap(cfg.oidcRoleMap)
	if err != nil {
		return nil, ui.SSOConfig{}, err
	}
	orgMap, err := parseOrganisationMap(cfg.oidcOrganisationMap)
	if err != nil {
		return nil, ui.SSOConfig{}, err
	}
	fallback := model.Role(strings.TrimSpace(cfg.oidcDefaultRole))
	if fallback == "" {
		fallback = model.RoleViewer
	}
	if !fallback.Valid() {
		return nil, ui.SSOConfig{}, fmt.Errorf(
			"--oidc-default-role %q is not a role: one of viewer, operator, author, admin",
			cfg.oidcDefaultRole)
	}
	if len(roleMap) == 0 {
		// Not an error — an install where everybody is a viewer is a legitimate starting point — but
		// worth saying once, because the alternative is an administrator wondering why nobody can
		// author anything.
		logger.Info("no --oidc-role-map, so every federated user gets the default role",
			"role", fallback)
	}
	mapping := ui.SSOConfig{
		UsernameClaim:   cfg.oidcUsernameClaim,
		GroupsClaim:     cfg.oidcGroupsClaim,
		RoleMap:         roleMap,
		DefaultRole:     fallback,
		OrganisationMap: orgMap,
		Only:            cfg.oidcOnly,
	}
	if len(orgMap) == 0 {
		// Same shape as the role-map line above, and for the same reason: an administrator assigning
		// memberships by hand should be able to tell that from an organisation map that silently failed
		// to match anything.
		logger.Info("no --oidc-organisation-map, so a federated user joins no organisation " +
			"automatically and an administrator assigns memberships by hand")
	} else {
		// Named rather than counted, because the list *is* the blast radius: these are the
		// organisations whose memberships the directory now owns, and inside which a membership an
		// administrator adds by hand is reverted at that person's next sign-in.
		logger.Info("single sign-on maintains organisation memberships from group claims; a "+
			"membership an administrator adds by hand inside one of these is reverted at that "+
			"account's next sign-in",
			"organisations", strings.Join(sortedKeys(mapping.GovernedOrganisations()), ","))
	}
	return provider, mapping, nil
}

// sortedKeys is for a log line, so the same configuration always reads the same way.
func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// splitList reads a comma-separated flag into trimmed, non-empty items.
func splitList(raw string) []string {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// parseRoleMap reads "admin=platform-sre,author=developers".
//
// Role first and group second, because a role may map from several groups and reading it the other
// way round would suggest a group has several roles. Refused rather than skipped on a malformed
// entry: a typo that silently dropped the admin mapping is an install where nobody can administer
// anything and nothing says why.
func parseRoleMap(raw string) (map[string]model.Role, error) {
	out := map[string]model.Role{}
	for _, pair := range splitList(raw) {
		role, group, ok := strings.Cut(pair, "=")
		role, group = strings.TrimSpace(role), strings.TrimSpace(group)
		if !ok || role == "" || group == "" {
			return nil, fmt.Errorf("--oidc-role-map entry %q is not role=group", pair)
		}
		r := model.Role(role)
		if !r.Valid() {
			return nil, fmt.Errorf("--oidc-role-map entry %q names %q, which is not a role: one of "+
				"viewer, operator, author, admin", pair, role)
		}
		out[group] = r
	}
	return out, nil
}

// parseOrganisationMap reads "platform-sre=infra:admin,developers=apps:author".
//
// Group first here and role first in --oidc-role-map, which looks inconsistent and is not. The role
// map is *one role from many groups*, so the role is the subject and reading it the other way round
// would suggest a group has several roles. This one is *one group granting one role in one
// organisation*: writing it "infra:admin=platform-sre" would put the two halves of a single grant on
// opposite sides of the equals sign.
//
// Every refusal here is a boot failure, deliberately, and every one names the entry. The alternative —
// skipping a malformed entry — is an install where the organisation that was supposed to be created
// just-in-time never is, nobody can see anything, and nothing says why. Same argument as parseRoleMap.
//
// **Organisation names are validated and never slugified.** A group called "Platform SRE" is not
// quietly turned into `platform-sre`: the values would then say one thing and the product show
// another, and an administrator comparing the two would have nothing to explain the organisation they
// did not expect. The refusal says what a valid name looks like instead.
func parseOrganisationMap(raw string) (map[string][]ui.OrgGrant, error) {
	out := map[string][]ui.OrgGrant{}
	for _, entry := range splitList(raw) {
		group, target, ok := strings.Cut(entry, "=")
		group, target = strings.TrimSpace(group), strings.TrimSpace(target)
		if !ok || group == "" || target == "" {
			return nil, fmt.Errorf("--oidc-organisation-map entry %q is not group=organisation:role, "+
				"e.g. platform-sre=infra:admin", entry)
		}
		org, role, ok := strings.Cut(target, ":")
		org, role = strings.TrimSpace(org), strings.TrimSpace(role)
		if !ok || org == "" || role == "" {
			return nil, fmt.Errorf("--oidc-organisation-map entry %q names no role: write it as "+
				"group=organisation:role, e.g. platform-sre=infra:admin", entry)
		}
		r := model.Role(role)
		if !r.Valid() {
			return nil, fmt.Errorf("--oidc-organisation-map entry %q names %q, which is not a role: "+
				"one of viewer, operator, author, admin", entry, role)
		}
		// Validated with the model's own rule rather than a second copy of it, so the name this accepts
		// is exactly the name CreateOrganisation will accept at the first sign-in that needs it.
		probe := model.Organisation{}
		probe.Name = org
		if probe.Validate() != nil {
			return nil, fmt.Errorf("--oidc-organisation-map entry %q names organisation %q, which is "+
				"not a valid organisation name: a lowercase DNS label of at most 40 characters — "+
				"letters, digits and '-'. Names are not slugified for you; write the organisation you "+
				"mean, e.g. %s=platform-sre:%s", entry, org, group, r)
		}
		// Lowercased key, because the match at sign-in is case-insensitive: directory group names are
		// not consistently cased across providers, and a grant that silently did not apply because of a
		// capital letter is a failure nobody thinks to look for.
		key := strings.ToLower(group)
		for _, already := range out[key] {
			if already.Organisation != org {
				continue
			}
			// Refused rather than resolved to the stronger of the two. Two groups granting into one
			// organisation is a real configuration and the stronger wins at sign-in; one group granting
			// two roles in one organisation is a typo, and picking a winner would hide it.
			return nil, fmt.Errorf("--oidc-organisation-map maps group %q into organisation %q twice, "+
				"as %s and as %s. A group grants one role in one organisation; remove one entry",
				group, org, already.Role, r)
		}
		out[key] = append(out[key], ui.OrgGrant{Organisation: org, Role: r, Group: group})
	}
	return out, nil
}
