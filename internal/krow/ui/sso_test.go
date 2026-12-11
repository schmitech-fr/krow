package ui

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/oidc"
	"krow/internal/krow/store"
)

// TestTheStrongestGroupWins.
//
// First-match would make the result depend on the order the provider happened to serialise a set in,
// which is not an order at all — the same person could get admin on Monday and viewer on Tuesday
// with no change anywhere. The strongest match is also the reading everybody expects: being added to
// a group grants, it never takes away.
func TestTheStrongestGroupWins(t *testing.T) {
	mapping := map[string]model.Role{
		"platform-sre": model.RoleAdmin,
		"developers":   model.RoleAuthor,
		"support":      model.RoleOperator,
	}
	cases := []struct {
		name   string
		groups []string
		want   model.Role
	}{
		{name: "no groups at all", groups: nil, want: model.RoleViewer},
		{name: "one mapped group", groups: []string{"developers"}, want: model.RoleAuthor},
		{name: "the strongest of several", want: model.RoleAdmin,
			groups: []string{"support", "platform-sre", "developers"}},
		{name: "order does not matter", want: model.RoleAdmin,
			groups: []string{"platform-sre", "support"}},
		{name: "unmapped groups fall back", groups: []string{"everyone", "vpn-users"},
			want: model.RoleViewer},
		// Directory group names are not consistently cased across providers, and a role that
		// silently did not apply because of a capital letter is a failure nobody thinks to look for.
		{name: "case does not matter", groups: []string{"Platform-SRE"}, want: model.RoleAdmin},
		{name: "whitespace does not matter", groups: []string{"  developers "}, want: model.RoleAuthor},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := MapRole(tc.groups, mapping, model.RoleViewer); got != tc.want {
				t.Errorf("role = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAnInvalidDefaultRoleFallsToViewerAndNeverToAdmin.
//
// Authenticating says who somebody is; it must never be what decides they may create jobs. A
// misconfigured default that failed open would hand every person in the directory the ability to run
// code in the cluster — which is the single worst outcome this product has.
func TestAnInvalidDefaultRoleFallsToViewerAndNeverToAdmin(t *testing.T) {
	for _, bad := range []model.Role{"", "superuser", "root"} {
		if got := MapRole(nil, nil, bad); got != model.RoleViewer {
			t.Errorf("a default role of %q produced %q, want viewer", bad, got)
		}
	}
}

// TestAnExplicitDefaultIsHonoured: the fallback is a real setting, not only a safety net. An install
// where everybody in the directory may author is a legitimate one.
func TestAnExplicitDefaultIsHonoured(t *testing.T) {
	if got := MapRole([]string{"nothing-mapped"}, nil, model.RoleAuthor); got != model.RoleAuthor {
		t.Errorf("role = %q, want the configured default", got)
	}
}

// ---------------------------------------------------------------------------
// The organisation map: just-in-time organisations and reconciled memberships.
// ---------------------------------------------------------------------------

// TestAFirstSignInCreatesTheOrganisationAndTheMembership.
//
// The whole feature in one test. Neither the account, the organisation nor the membership exists
// before this; an operator who declared the mapping in Helm values has done all the setup there is.
func TestAFirstSignInCreatesTheOrganisationAndTheMembership(t *testing.T) {
	id := newSSOIdentity()
	s := ssoServer(id, "platform-sre=infra:admin")

	account, err := s.accountFor(httptest.NewRequest("GET", "/", nil),
		ssoClaims("ada", "Platform-SRE"))
	if err != nil {
		t.Fatalf("accountFor: %v", err)
	}
	if account.Source != model.AccountOIDC {
		t.Fatalf("account source = %q, want oidc", account.Source)
	}
	org, err := id.OrganisationByName(context.Background(), "infra")
	if err != nil {
		t.Fatalf("the organisation the group grants was not created: %v", err)
	}
	// The description has to say where the row came from: an administrator finding an organisation
	// they did not create needs the reason on the screen, not in a log from three weeks ago. It names
	// the group as the *values* spell it and not as the claim arrived — the claim was "Platform-SRE"
	// here — because the values are what the administrator will search when they go looking.
	if !strings.Contains(org.Description, "platform-sre") {
		t.Errorf("the created organisation does not name the group that produced it: %q", org.Description)
	}
	if got := id.memberships[account.UID][org.UID]; got != model.RoleAdmin {
		t.Errorf("membership in %s = %q, want admin", org.Name, got)
	}
}

// TestASecondSignInChangesNothing.
//
// Idempotence matters here for a reason beyond tidiness: the pass runs on *every* sign-in, so anything
// it rewrites unnecessarily is a write per login — and a membership write ends nothing and touches the
// database on the one code path that must stay fast and quiet.
func TestASecondSignInChangesNothing(t *testing.T) {
	id := newSSOIdentity()
	s := ssoServer(id, "platform-sre=infra:admin")
	r, claims := httptest.NewRequest("GET", "/", nil), ssoClaims("ada", "platform-sre")

	if _, err := s.accountFor(r, claims); err != nil {
		t.Fatalf("first sign-in: %v", err)
	}
	creates, sets := id.orgCreates, id.setCalls
	if _, err := s.accountFor(r, claims); err != nil {
		t.Fatalf("second sign-in: %v", err)
	}
	if id.orgCreates != creates {
		t.Errorf("the second sign-in created %d more organisations", id.orgCreates-creates)
	}
	if id.setCalls != sets {
		t.Errorf("the second sign-in rewrote the membership %d times", id.setCalls-sets)
	}
	if id.removeCalls != 0 {
		t.Errorf("the second sign-in removed %d memberships", id.removeCalls)
	}
}

// TestAGroupThatMapsToNothingJoinsNothing.
//
// An unmapped group must not fall back to *some* organisation. The role map has a default because
// every authenticated person needs one role; a membership has no such need, and inventing one would
// put a stranger from the directory inside somebody's scope.
func TestAGroupThatMapsToNothingJoinsNothing(t *testing.T) {
	id := newSSOIdentity()
	s := ssoServer(id, "platform-sre=infra:admin")

	account, err := s.accountFor(httptest.NewRequest("GET", "/", nil),
		ssoClaims("ada", "everyone", "vpn-users"))
	if err != nil {
		t.Fatalf("accountFor: %v", err)
	}
	if len(id.memberships[account.UID]) != 0 {
		t.Errorf("an unmapped group produced memberships: %v", id.memberships[account.UID])
	}
	if id.orgCreates != 0 {
		t.Errorf("an unmapped group created %d organisations", id.orgCreates)
	}
}

// TestALocalAccountIsNeverTouchedByTheOrganisationMap.
//
// The username collision is refused before any membership is considered — adopting a local account
// would let anyone who can obtain that claim inherit what it could do, including the bootstrap
// administrator. This pins the consequence that matters for *this* feature: the local account's own
// memberships, which an administrator set by hand, are not reconciled against somebody else's claims.
func TestALocalAccountIsNeverTouchedByTheOrganisationMap(t *testing.T) {
	id := newSSOIdentity()
	local := model.Account{Username: "ada", Source: model.AccountLocal, Role: model.RoleAdmin}
	local.UID = "acct-local-ada"
	id.accounts[local.Username] = local
	id.memberships[local.UID] = map[string]model.Role{"org-infra": model.RoleAdmin}
	id.organisations["infra"] = model.Organisation{
		ObjectMeta: model.ObjectMeta{Name: "infra", UID: "org-infra"},
	}
	s := ssoServer(id, "platform-sre=infra:viewer")

	if _, err := s.accountFor(httptest.NewRequest("GET", "/", nil),
		ssoClaims("ada", "platform-sre")); err == nil {
		t.Fatal("SSO adopted a local account")
	}
	if got := id.memberships[local.UID]["org-infra"]; got != model.RoleAdmin {
		t.Errorf("the local account's membership became %q; it must be untouched", got)
	}
	if id.setCalls != 0 || id.removeCalls != 0 {
		t.Errorf("the local account's memberships were written: %d sets, %d removes",
			id.setCalls, id.removeCalls)
	}
}

// TestAMembershipTheClaimsNoLongerJustifyIsRemoved.
//
// The half that makes the mapping authorisation rather than decoration. Being taken out of a directory
// group has to take the membership away at the next sign-in — a membership that outlived its claim is
// stored authorisation, which is what recomputing exists to avoid.
func TestAMembershipTheClaimsNoLongerJustifyIsRemoved(t *testing.T) {
	id := newSSOIdentity()
	s := ssoServer(id, "platform-sre=infra:admin,developers=apps:author")
	r := httptest.NewRequest("GET", "/", nil)

	account, err := s.accountFor(r, ssoClaims("ada", "platform-sre", "developers"))
	if err != nil {
		t.Fatalf("first sign-in: %v", err)
	}
	if got := len(id.memberships[account.UID]); got != 2 {
		t.Fatalf("first sign-in produced %d memberships, want 2: %v", got, id.memberships[account.UID])
	}
	// Taken out of platform-sre in the directory. Nothing changed in krow.
	if _, err := s.accountFor(r, ssoClaims("ada", "developers")); err != nil {
		t.Fatalf("second sign-in: %v", err)
	}
	apps := id.organisations["apps"].UID
	want := map[string]model.Role{apps: model.RoleAuthor}
	if got := id.memberships[account.UID]; len(got) != 1 || got[apps] != want[apps] {
		t.Errorf("memberships = %v, want only apps as author", got)
	}
}

// TestAHandMadeMembershipOutsideTheMapSurvives.
//
// This is the discriminator the removal pass turns on, and the reason there is no provenance column:
// **the map owns exactly the organisations it names.** A membership in an organisation the values do
// not mention was granted by an administrator on the organisations screen, and a sign-in must not
// delete it — otherwise configuring the mapping would quietly hand every membership in the install to
// the directory.
func TestAHandMadeMembershipOutsideTheMapSurvives(t *testing.T) {
	id := newSSOIdentity()
	s := ssoServer(id, "developers=apps:author")
	r := httptest.NewRequest("GET", "/", nil)

	account, err := s.accountFor(r, ssoClaims("ada", "developers"))
	if err != nil {
		t.Fatalf("first sign-in: %v", err)
	}
	// An administrator adds them to an organisation the mapping says nothing about.
	id.organisations["research"] = model.Organisation{
		ObjectMeta: model.ObjectMeta{Name: "research", UID: "org-research"},
	}
	id.memberships[account.UID]["org-research"] = model.RoleViewer

	if _, err := s.accountFor(r, ssoClaims("ada", "developers")); err != nil {
		t.Fatalf("second sign-in: %v", err)
	}
	if got := id.memberships[account.UID]["org-research"]; got != model.RoleViewer {
		t.Errorf("the hand-made membership in an unmapped organisation became %q, want viewer", got)
	}
	// And the same account's mapped membership is still there, so this is not testing an inert pass.
	if got := id.memberships[account.UID][id.organisations["apps"].UID]; got != model.RoleAuthor {
		t.Errorf("the mapped membership became %q, want author", got)
	}
}

// TestTheStrongestGrantWinsWhenTwoGroupsShareAnOrganisation.
//
// MapRole's reasoning one scope down: first-match would make the outcome depend on the order the
// provider happened to serialise a set in, so the same person could be an admin on Monday and a viewer
// on Tuesday with nothing changed anywhere.
func TestTheStrongestGrantWinsWhenTwoGroupsShareAnOrganisation(t *testing.T) {
	for _, order := range [][]string{{"platform-sre", "developers"}, {"developers", "platform-sre"}} {
		id := newSSOIdentity()
		s := ssoServer(id, "platform-sre=infra:admin,developers=infra:viewer")
		account, err := s.accountFor(httptest.NewRequest("GET", "/", nil), ssoClaims("ada", order...))
		if err != nil {
			t.Fatalf("accountFor(%v): %v", order, err)
		}
		if got := id.memberships[account.UID][id.organisations["infra"].UID]; got != model.RoleAdmin {
			t.Errorf("groups %v produced %q in infra, want admin", order, got)
		}
	}
}

// TestUnreadableMembershipsRefuseTheSignIn.
//
// Fail closed at the point the data is written. Continuing would apply the additions and skip the
// removals, leaving exactly the membership no claim justifies — and then granting a session on it.
func TestUnreadableMembershipsRefuseTheSignIn(t *testing.T) {
	id := newSSOIdentity()
	id.membershipErr = errors.New("disk I/O error")
	s := ssoServer(id, "developers=apps:author")

	_, err := s.accountFor(httptest.NewRequest("GET", "/", nil), ssoClaims("ada", "developers"))
	if err == nil {
		t.Fatal("a membership read failure let the sign-in through")
	}
	// The message reaches the login page, so it has to tell the person what to do next.
	if !strings.Contains(err.Error(), "Try again") {
		t.Errorf("the refusal does not say what to do next: %s", err)
	}
}

// TestGovernedOrganisationsIsWhatTheScreenWarnsAbout: the organisations screen marks a card from this
// set, so it has to be the names on the right-hand side of the mapping and nothing else.
func TestGovernedOrganisationsIsWhatTheScreenWarnsAbout(t *testing.T) {
	if got := (SSOConfig{}).GovernedOrganisations(); len(got) != 0 {
		t.Errorf("an unconfigured mapping governs %v", got)
	}
	c := SSOConfig{OrganisationMap: map[string][]OrgGrant{
		"platform-sre": {{Organisation: "infra", Role: model.RoleAdmin}},
		"developers": {{Organisation: "apps", Role: model.RoleAuthor},
			{Organisation: "infra", Role: model.RoleViewer}},
	}}
	got := make([]string, 0, 2)
	for name := range c.GovernedOrganisations() {
		got = append(got, name)
	}
	slices.Sort(got)
	if strings.Join(got, ",") != "apps,infra" {
		t.Errorf("governed = %v, want apps and infra once each", got)
	}
}

// ---------------------------------------------------------------------------
// Helpers: an identity store in a map, so the provisioning path is tested without a database.
// ---------------------------------------------------------------------------

func ssoServer(id *ssoIdentity, organisationMap string) *Server {
	return &Server{
		Logger:   slog.New(slog.DiscardHandler),
		Identity: id,
		SSOMapping: SSOConfig{
			GroupsClaim:     "groups",
			DefaultRole:     model.RoleViewer,
			OrganisationMap: parseTestOrganisationMap(organisationMap),
		},
	}
}

// parseTestOrganisationMap is deliberately *not* cmd/krow's parser: internal/krow/ui cannot import
// package main, and a test that shared the parser would not notice the two disagreeing. It applies no
// validation, because validation is startup's job and is tested there.
func parseTestOrganisationMap(raw string) map[string][]OrgGrant {
	out := map[string][]OrgGrant{}
	for entry := range strings.SplitSeq(raw, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		group, target, _ := strings.Cut(entry, "=")
		org, role, _ := strings.Cut(target, ":")
		out[strings.ToLower(group)] = append(out[strings.ToLower(group)],
			OrgGrant{Organisation: org, Role: model.Role(role), Group: group})
	}
	return out
}

func ssoClaims(username string, groups ...string) oidc.Claims {
	raw := make([]any, 0, len(groups))
	for _, g := range groups {
		raw = append(raw, g)
	}
	return oidc.Claims{
		Subject:           "sub-" + username,
		PreferredUsername: username,
		Raw:               map[string]any{"groups": raw},
	}
}

// ssoIdentity embeds the interface so the methods this path never calls do not have to be written out;
// one that is called by accident is a nil-pointer panic naming itself rather than a silent zero value.
type ssoIdentity struct {
	IdentityStore
	accounts      map[string]model.Account
	organisations map[string]model.Organisation
	memberships   map[string]map[string]model.Role
	membershipErr error

	orgCreates  int
	setCalls    int
	removeCalls int
}

func newSSOIdentity() *ssoIdentity {
	return &ssoIdentity{
		accounts:      map[string]model.Account{},
		organisations: map[string]model.Organisation{},
		memberships:   map[string]map[string]model.Role{},
	}
}

func (f *ssoIdentity) AccountByUsername(_ context.Context, username string) (model.Account, error) {
	a, ok := f.accounts[username]
	if !ok {
		return model.Account{}, store.ErrNoAccount
	}
	return a, nil
}

func (f *ssoIdentity) AccountBySubject(_ context.Context, subject string) (model.Account, error) {
	for _, a := range f.accounts {
		if subject != "" && a.Subject == subject {
			return a, nil
		}
	}
	return model.Account{}, store.ErrNoAccount
}

func (f *ssoIdentity) BindSubject(_ context.Context, id, subject string) error {
	for name, a := range f.accounts {
		if a.UID == id {
			a.Subject = subject
			f.accounts[name] = a
		}
	}
	return nil
}

func (f *ssoIdentity) CreateAccount(_ context.Context, a model.Account) (model.Account, error) {
	a.UID = "acct-" + a.Username
	f.accounts[a.Username] = a
	f.memberships[a.UID] = map[string]model.Role{}
	return a, nil
}

func (f *ssoIdentity) UpdateAccount(_ context.Context, a model.Account) error {
	f.accounts[a.Username] = a
	return nil
}

func (f *ssoIdentity) OrganisationByName(_ context.Context, name string) (model.Organisation, error) {
	o, ok := f.organisations[name]
	if !ok {
		return model.Organisation{}, store.ErrNoAccount
	}
	return o, nil
}

func (f *ssoIdentity) CreateOrganisation(_ context.Context, o model.Organisation) (model.Organisation, error) {
	o.UID = "org-" + o.Name
	f.organisations[o.Name] = o
	f.orgCreates++
	return o, nil
}

func (f *ssoIdentity) MembershipsOf(_ context.Context, accountID string) (map[string]model.Role, error) {
	if f.membershipErr != nil {
		return nil, f.membershipErr
	}
	// A copy, because the caller comparing "have" against "want" must not observe its own writes.
	out := map[string]model.Role{}
	maps.Copy(out, f.memberships[accountID])
	return out, nil
}

func (f *ssoIdentity) SetMembership(_ context.Context, m model.Membership) error {
	if f.memberships[m.AccountID] == nil {
		f.memberships[m.AccountID] = map[string]model.Role{}
	}
	f.memberships[m.AccountID][m.OrganisationID] = m.Role
	f.setCalls++
	return nil
}

func (f *ssoIdentity) RemoveMembership(_ context.Context, accountID, orgID string) error {
	delete(f.memberships[accountID], orgID)
	f.removeCalls++
	return nil
}
