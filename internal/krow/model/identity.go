package model

import (
	"slices"
	"strings"
	"time"
)

// Identity: who is using the product, and what they may do.
//
// This file is the reversal of a position the README used to hold — that authentication belongs
// in front of krow rather than inside it. The reason it changed is that "who may launch this
// job" and "who may read this credential" are questions about *product objects*, and a reverse
// proxy in front cannot answer them: it knows the request has a valid identity, not that the
// identity is allowed to touch definition X.
//
// Everything here obeys the same rule as the rest of this package: standard library only, no
// storage type, no transport type, no crypto. A password *verifier* is an opaque string as far
// as the model is concerned — the hashing lives in internal/krow/auth, because the moment this
// package imports golang.org/x/crypto or even crypto/pbkdf2 it stops being promotable to a CRD
// without a rewrite.

// Role is the closed set of things an account can be.
//
// Four levels, ordered, and the ordering is the whole design: authorisation asks "is this role
// at least X" rather than consulting a permission matrix. A matrix is more expressive and
// nobody can review one — the question "who can delete a credential?" has to be answerable by
// reading four lines, or it will be answered by giving everyone admin.
//
// Mirrored as a SQL CHECK in schema/krow/0004_identity.sql. Widening this set means rebuilding
// the table; see sqlitex.RebuildMarker.
type Role string

const (
	// RoleViewer may read: definitions, history, logs, the library's metadata. It may not
	// author, launch or change anything.
	RoleViewer Role = "viewer"
	// RoleOperator may additionally *launch* an existing definition and suspend or resume
	// one. It may not author a new one or change what an existing one runs.
	//
	// This level exists because it is the one AWX gets asked for most: the person on call
	// needs to re-run last night's failed job and must not be able to edit what it does.
	RoleOperator Role = "operator"
	// RoleAuthor may additionally create, edit and delete definitions, repositories and
	// credentials. This is the developer's role and it is the one that can cause a Secret to
	// be written.
	RoleAuthor Role = "author"
	// RoleAdmin may additionally manage accounts, organisations and memberships.
	//
	// Deliberately the only role that can grant a role. The same reasoning as krow's own
	// Kubernetes RBAC, which has no verbs on rbac.authorization.k8s.io at all: if a level
	// below admin could grant, every level below admin would effectively be admin.
	RoleAdmin Role = "admin"
)

// roleRank orders the levels. Not exported: the ordering is an implementation detail of
// AtLeast, and code that compares ranks directly is code that will one day compare them
// backwards.
var roleRank = map[Role]int{
	RoleViewer:   1,
	RoleOperator: 2,
	RoleAuthor:   3,
	RoleAdmin:    4,
}

// Roles lists every role weakest first, for a form's options.
func Roles() []Role { return []Role{RoleViewer, RoleOperator, RoleAuthor, RoleAdmin} }

// Valid reports whether r is one of the four. An unknown role must never be treated as a weak
// one: a typo in a seeded account would then silently grant nothing and look like a bug in
// authorisation rather than in the data.
func (r Role) Valid() bool { _, ok := roleRank[r]; return ok }

// AtLeast reports whether r is at least as strong as want.
//
// An invalid r is never at least anything, including RoleViewer. That is the fail-closed
// direction and it is the only safe one: the alternative is a corrupted or hand-edited role
// string granting read access it was never given.
func (r Role) AtLeast(want Role) bool {
	have, ok := roleRank[r]
	if !ok {
		return false
	}
	need, ok := roleRank[want]
	if !ok {
		// An unknown *requirement* is a programming error, and refusing is the only response
		// that cannot be exploited: a mistyped capability check must deny, never allow.
		return false
	}
	return have >= need
}

// Stronger returns whichever of the two roles grants more, ignoring invalid ones.
//
// This is how a global role and an organisation membership combine. Stronger rather than
// "membership wins": an admin added to an organisation as a viewer must not lose admin, because
// that surprise is worked around by making everybody admin.
func Stronger(a, b Role) Role {
	if roleRank[a] >= roleRank[b] {
		if a.Valid() {
			return a
		}
		return b
	}
	if b.Valid() {
		return b
	}
	return a
}

// Describe is the one-line explanation the account form shows next to each role.
func (r Role) Describe() string {
	switch r {
	case RoleViewer:
		return "Read definitions, history and logs. Cannot run or change anything."
	case RoleOperator:
		return "Everything a viewer can do, plus run an existing job and suspend or resume it."
	case RoleAuthor:
		return "Everything an operator can do, plus create and edit jobs, repositories and credentials."
	case RoleAdmin:
		return "Everything, plus managing accounts, organisations and who belongs to them."
	default:
		return string(r)
	}
}

// AccountSource is where an identity came from.
type AccountSource string

const (
	// AccountLocal is a username and password krow verifies itself.
	AccountLocal AccountSource = "local"
	// AccountOIDC is an identity asserted by an external provider. The account row exists so
	// roles and memberships can be attached to it; there is no local password.
	//
	// Created by the single sign-on flow (internal/krow/oidc) on a first sign-in. The value was
	// reserved before that flow existed because the source column mirrors this set as a SQL
	// CHECK, and widening a CHECK in SQLite means rebuilding the table (see 0003 and 0008).
	AccountOIDC AccountSource = "oidc"
)

// Account is one person who can sign in.
//
// It holds no secret material. PasswordHash is a *verifier* — an encoded algorithm, cost, salt
// and digest — which is not a secret in the sense SecretValues is: it cannot be replayed as a
// password. It is still never rendered, never logged and never returned by any handler, and
// the store's read path is the only thing that populates it.
type Account struct {
	ObjectMeta `json:"metadata"`

	Username    string        `json:"username"`
	DisplayName string        `json:"displayName,omitempty"`
	Email       string        `json:"email,omitempty"`
	Source      AccountSource `json:"source"`
	// Subject is the identity provider's `sub` for an OIDC account: what the account *is*, where the
	// username is only what it is called. Empty for a local account, and for an OIDC account created
	// before krow recorded it until that account next signs in. Never shown, and never matched
	// case-insensitively — a provider's subject is an opaque string.
	Subject string `json:"-"`

	// PasswordHash is empty for an OIDC account, and the login path refuses an empty verifier
	// rather than comparing against it. A SQL CHECK enforces the same thing, so no code path
	// can create a local account that cannot authenticate.
	PasswordHash string `json:"-"`

	// Role is the global role: what this account may do outside any organisation. It is also
	// how the first admin exists before an organisation does.
	Role Role `json:"role"`

	Disabled bool `json:"disabled,omitempty"`
	// MustChangePassword marks a seeded or reset credential. The demo's admin/admin is why it
	// exists: a well-known password must not be able to sit in place unremarked.
	MustChangePassword bool `json:"mustChangePassword,omitempty"`

	LastLoginAt *time.Time `json:"lastLoginAt,omitempty"`
}

// Organisation is the scope roles are inherited on.
//
// A new concept and not a reuse of Project, which already means "a registered git repository".
// Overloading that word would have made "the project's members" and "the project's clone URL"
// the same noun for two unrelated things.
type Organisation struct {
	ObjectMeta `json:"metadata"`

	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`
}

// Membership is one account's role inside one organisation.
type Membership struct {
	AccountID      string `json:"accountId"`
	OrganisationID string `json:"organisationId"`
	Role           Role   `json:"role"`
	// Denormalised for display, so a members table needs no second query per row. Never
	// written back.
	Username         string `json:"username,omitempty"`
	OrganisationName string `json:"organisationName,omitempty"`
}

// Principal is the resolved identity of a request: the account plus the roles it holds,
// already combined.
//
// Built once per request by the middleware and passed down, so no handler recomputes
// authorisation and no handler can forget to. The map is the whole authorisation state, which
// is what makes Can() a pure function of it.
type Principal struct {
	Account Account
	// OrgRoles is the effective role per organisation id, already combined with the global
	// role via Stronger. A missing entry means "only the global role applies".
	OrgRoles map[string]Role
}

// Anonymous reports whether there is no identity at all.
func (p *Principal) Anonymous() bool { return p == nil || p.Account.UID == "" }

// Can reports whether the principal holds at least want, globally.
//
// Use this for actions that are not about a specific object: reaching a screen, listing,
// creating something that does not belong to an organisation yet.
func (p *Principal) Can(want Role) bool {
	if p.Anonymous() || p.Account.Disabled {
		return false
	}
	return p.Account.Role.AtLeast(want)
}

// CanIn reports whether the principal holds at least want inside organisation org.
//
// An empty org means "an object owned by nobody", and the answer is then the global role. That
// is what keeps an upgrade from hiding every definition that existed before organisations did:
// they all have org == "".
func (p *Principal) CanIn(org string, want Role) bool {
	if p.Anonymous() || p.Account.Disabled {
		return false
	}
	if org == "" {
		return p.Account.Role.AtLeast(want)
	}
	return Stronger(p.Account.Role, p.OrgRoles[org]).AtLeast(want)
}

// EffectiveIn is the combined role inside one organisation, for display.
func (p *Principal) EffectiveIn(org string) Role {
	if p.Anonymous() {
		return ""
	}
	if org == "" {
		return p.Account.Role
	}
	return Stronger(p.Account.Role, p.OrgRoles[org])
}

// Validate checks everything about an account, including that it carries a verifier.
//
// For the *create* path. Use ValidateProfile when the caller is not writing the verifier — see there
// for the bug that distinction exists to fix.
//
// It cannot check the password, because it never sees one — only the verifier, and whether that is well
// formed is auth's business.
func (a *Account) Validate() error {
	v := &ValidationError{}
	switch {
	case a.Username == "":
		v.add("username", "required")
	case len(a.Username) > 64:
		v.add("username", "must be at most 64 characters")
	case !usernamePattern.MatchString(a.Username):
		v.add("username", "letters, digits, '.', '-' and '_' only, starting with a letter or digit")
	}
	switch a.Source {
	case AccountLocal:
		if a.PasswordHash == "" {
			// Stated as a field error rather than returned as a bare error, because the only
			// way to reach it is a programming mistake in the create path and the message has
			// to name what was forgotten.
			v.add("password", "a local account needs a password")
		}
	case AccountOIDC:
		if a.PasswordHash != "" {
			v.add("password", "an SSO account must not carry a local password")
		}
	case "":
		v.add("source", "required")
	default:
		v.add("source", "unknown account source %q", a.Source)
	}
	if !a.Role.Valid() {
		v.add("role", "unknown role %q: one of viewer, operator, author, admin", a.Role)
	}
	if a.Email != "" && !strings.Contains(a.Email, "@") {
		v.add("email", "must be an email address, or empty")
	}
	return v.orNil()
}

// Validate checks an organisation.
func (o *Organisation) Validate() error {
	v := &ValidationError{}
	switch {
	case o.Name == "":
		v.add("name", "required")
	case !dns1123.MatchString(o.Name):
		// A DNS label because the name is used in URLs and may become a label value on
		// emitted objects; anything looser would be a name that cannot travel.
		v.add("name", "must be a lowercase DNS label: letters, digits and '-'")
	case len(o.Name) > 40:
		v.add("name", "must be at most 40 characters")
	}
	return v.orNil()
}

// Validate checks a membership.
func (m *Membership) Validate() error {
	v := &ValidationError{}
	if m.AccountID == "" {
		v.add("account", "required")
	}
	if m.OrganisationID == "" {
		v.add("organisation", "required")
	}
	if !m.Role.Valid() {
		v.add("role", "unknown role %q", m.Role)
	}
	return v.orNil()
}

// DescribeAccount is the sentence the account list shows about state, so "disabled" and "SSO"
// are visible without a legend.
func (a *Account) DescribeAccount() string {
	var parts []string
	if a.Disabled {
		parts = append(parts, "disabled")
	}
	if a.Source == AccountOIDC {
		parts = append(parts, "single sign-on")
	}
	if a.MustChangePassword {
		parts = append(parts, "must change password")
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ")
}

// Scope is the set of organisations a read may return rows from.
//
// It exists to make an authorisation check impossible to forget, which is the same reasoning as
// ui.Guard's route table: `if !p.CanIn(...)` at the top of every query has one failure mode no
// amount of care removes — the query added later without it. Nothing fails, nothing greps, and the
// rows are simply visible. A Scope is a *parameter* of every scoped read, so omitting it does not
// compile.
//
// **The zero value admits nothing.** That is the half that matters: a caller who has not thought
// about scope gets an empty screen, which is a visible bug, rather than every organisation's rows,
// which is a silent one. `AllOrganisations()` is how a caller says "unrestricted" out loud — a
// global admin, or an install running with authentication disabled.
type Scope struct {
	// all short-circuits the filter. Named rather than inferred from an empty set, because "no
	// organisations" and "every organisation" must not be the same value.
	all bool
	// orgs is the admitted set, always including "" — see AdmitsUnowned.
	orgs map[string]bool
}

// AllOrganisations returns a Scope that filters nothing.
//
// Two legitimate callers and no others: a global admin, and an instance with authentication
// disabled, where there are no organisations to filter by and the whole product is one trust
// domain. Anything else must name what it may see.
func AllOrganisations() Scope { return Scope{all: true} }

// DefaultOrganisation is the name of the organisation every pre-existing row was migrated into.
//
// Named rather than derived, because two things have to agree on it: migration 0007, which creates it
// and assigns the unowned rows, and the startup seed, which makes sure it exists on a fresh install
// where no migration had anything to move.
const DefaultOrganisation = "default"

// ScopeOf returns a Scope admitting exactly the given organisations.
//
// **Unowned is no longer admitted**, and that reverses an earlier decision worth recording. It used to
// be, because organisations arrived after definitions did and every pre-existing row carried "" — so
// hiding those would have emptied the library of the first install to upgrade. Migration 0007 removed
// the reason: it assigns every unowned row to the default organisation, so "" no longer describes real
// data and admitting it would only widen the filter for nothing.
//
// The risk in hardening it is a row that escaped the migration disappearing from every screen with no
// error. Two things catch that rather than a constraint, which would have meant rebuilding three tables
// — see 0007 for why that was not worth it. An administrator's scope is unrestricted, so a stray row is
// never hidden from the one person who can fix it; and the library screens count unassigned entries out
// loud rather than leaving them to be noticed.
func ScopeOf(organisations ...string) Scope {
	s := Scope{orgs: make(map[string]bool, len(organisations))}
	for _, o := range organisations {
		if o != "" {
			s.orgs[o] = true
		}
	}
	return s
}

// Unrestricted reports whether this Scope filters nothing.
func (s Scope) Unrestricted() bool { return s.all }

// Admits reports whether a row owned by organisation may be returned.
func (s Scope) Admits(organisation string) bool {
	if s.all {
		return true
	}
	return s.orgs[organisation]
}

// IDs returns the admitted organisation ids, for building a SQL IN clause.
//
// Sorted, so a query's parameters are stable — which matters only for readable test failures and
// costs nothing. Empty for the zero value, which is what makes a zero-value read return no rows.
func (s Scope) IDs() []string {
	if s.all {
		return nil
	}
	out := make([]string, 0, len(s.orgs))
	for o := range s.orgs {
		out = append(out, o)
	}
	slices.Sort(out)
	return out
}

// ScopeFor derives the Scope a principal may read in.
//
// The one place the mapping from "who is this" to "what may they see" is written. An admin reads
// everything: the role's whole content is that it manages the instance, and an admin who could not
// see an organisation could not fix it. Anyone else reads their memberships plus unowned objects.
//
// An anonymous principal gets the zero Scope, which admits nothing — Guard refuses anonymous reads
// long before this, and the belt is here because "Guard already checked" is the sentence that
// precedes every second check nobody added.
func ScopeFor(p *Principal) Scope {
	if p.Anonymous() {
		return Scope{}
	}
	if p.Can(RoleAdmin) {
		return AllOrganisations()
	}
	orgs := make([]string, 0, len(p.OrgRoles))
	for id := range p.OrgRoles {
		orgs = append(orgs, id)
	}
	return ScopeOf(orgs...)
}

// MemberOf reports whether the principal belongs to an organisation.
//
// Membership and not permission: it answers "is this their organisation", which is the question the
// ownership picker asks. What they may *do* inside it is Can/CanIn's business.
func (p *Principal) MemberOf(organisation string) bool {
	if p.Anonymous() || organisation == "" {
		return false
	}
	_, ok := p.OrgRoles[organisation]
	return ok
}

// ValidateProfile checks everything Validate does except that a local account carries a verifier.
//
// For callers that update an account without writing its password, which is the admin account screen and
// the admin reset. It exists because of a bug that was live: those callers read an account with
// AccountByID, which deliberately does not return password_hash — only the login path reads that column —
// and then called Validate, which refused with "a local account needs a password". The effect was that no
// administrator could change anybody's role, display name, email or disabled flag, and the error named a
// password the admin had never touched.
//
// The rule this draws out is worth stating: **validate what you write.** UpdateAccount's statement does not
// mention password_hash, so insisting on it was checking a field the operation could not affect. The
// create path still uses Validate, because it does write one.
func (a *Account) ValidateProfile() error {
	probe := *a
	if probe.Source == AccountLocal && probe.PasswordHash == "" {
		// A stand-in solely so the verifier check passes. Not a real verifier and never stored: this
		// function's contract is that the caller is not writing one.
		probe.PasswordHash = "unchanged"
	}
	return probe.Validate()
}
