// Package oidc is single sign-on: the authorization-code flow against an OpenID Connect provider.
//
// It is not a razor question. Every organisation large enough to run this product has an identity
// provider and a policy that forbids local accounts, so SSO is an entry condition rather than a
// feature — READY_2_PROD §8. What is a design question is how much machinery it takes, and the
// answer here is: less than usual, deliberately.
//
// # No JWT verification, and why that is correct rather than lazy
//
// The obvious shape of an OIDC client is: fetch the JWKS, verify the ID token's signature, check the
// claims. That means implementing or importing JOSE, and JWT verification is the part of this
// protocol with the well-known footguns — `alg: none`, RS256/HS256 confusion, `kid` lookup, key
// rotation.
//
// None of it is needed for this flow, and that is the spec's own position. OpenID Connect Core
// §3.1.3.7, item 6:
//
//	If the ID Token is received via direct communication between the Client and the Token
//	Endpoint (which it is in this flow), the TLS server validation MAY be used to validate the
//	issuer in place of checking the token signature.
//
// The conditions attached to that sentence are exactly the ones this package holds to, so they are
// worth stating as invariants rather than as circumstances:
//
//   - **Authorization code flow only.** No implicit, no hybrid. The only token this package reads is
//     one it received in the body of its own HTTPS POST to the token endpoint.
//   - **Nothing is ever read from the front channel.** The redirect carries a code and a state and
//     nothing else; an `id_token` arriving in a query string or a fragment is not parsed, not looked
//     at, and could not be — Callback reads two parameters.
//   - **TLS is not optional.** The token endpoint must be https, checked at configuration time, and
//     the client uses the process's own trust store. Downgrade it and the argument above evaporates,
//     which is why the check is a startup failure rather than a warning.
//
// So the ID token here is a *payload*, decoded and never trusted for its signature — the trust is
// the TLS connection and the client secret. `iss`, `aud`, `exp` and `nonce` are still checked,
// because they defend against a different thing: a token minted for another client or another
// session, arriving over a connection that is perfectly authentic.
//
// # No state on the critical path, again
//
// The flow's state, nonce and PKCE verifier live in one short-lived HttpOnly cookie rather than in a
// table. There is nothing to clean up, nothing to replicate when there are two replicas, and no
// window in which a restart loses somebody's half-finished login. The cookie *is* the secret, which
// is the same trick the CSRF token uses.
package oidc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

// Config is what an operator supplies. Everything else is discovered.
type Config struct {
	// Issuer is the provider's issuer URL, e.g. https://login.example.com/realms/main. Discovery
	// appends /.well-known/openid-configuration to it.
	Issuer string
	// ClientID and ClientSecret identify krow to the provider. A confidential client: krow is a
	// server, so there is no reason to run this public, and a confidential client is what makes the
	// TLS-instead-of-signature argument above hold.
	ClientID     string
	ClientSecret string
	// RedirectURL is krow's own callback, absolute, e.g. https://krow.example.com/auth/sso/callback.
	//
	// Configured rather than derived from the request, and that is a security control rather than
	// tidiness: a redirect_uri built from the Host header is one an attacker can aim by sending a
	// forged header, and the provider would happily send the code wherever it was told.
	RedirectURL string

	// Scopes are requested in addition to `openid`. Defaults to profile and email, which is what the
	// username and display name come from.
	Scopes []string

	// UsernameClaim is which claim becomes the krow username. Defaults to preferred_username, then
	// email, then sub — in that order, because sub is stable and unreadable, and a screen full of
	// UUIDs is a screen nobody can audit.
	UsernameClaim string
	// GroupsClaim is which claim carries the group list, for role mapping. Defaults to "groups".
	GroupsClaim string
	// RoleMap maps a group name to a krow role. The strongest match wins — see MapRole.
	RoleMap map[string]string
	// DefaultRole is what an authenticated user gets when no group matched. Defaults to viewer:
	// authenticating says who somebody is, never what they may do.
	DefaultRole string

	// CAFile is a PEM bundle trusted *in addition to* the system roots, for a provider whose
	// certificate an internal CA signed. Empty means the system roots alone.
	//
	// Added to the roots rather than replacing them, so an issuer that moves to a public certificate
	// keeps working with the file still mounted. And there is no "skip verification" beside it, on
	// purpose: the package comment's whole argument is that the TLS connection authenticates the
	// token endpoint, and an unverified connection authenticates nothing.
	CAFile string

	// HTTPClient is injectable for tests. Nil means a client with a sane timeout, trusting CAFile
	// when one is set. Setting both is refused: the file would be silently ignored.
	HTTPClient *http.Client
	// Now is injectable for tests. Nil means time.Now.
	Now func() time.Time
}

// Provider is a configured, discovered OIDC provider.
type Provider struct {
	cfg      Config
	client   *http.Client
	now      func() time.Time
	endpoint endpoints
}

// endpoints is the subset of the discovery document krow uses.
type endpoints struct {
	Issuer        string `json:"issuer"`
	Authorization string `json:"authorization_endpoint"`
	Token         string `json:"token_endpoint"`
	// EndSession is optional, and it is what signing out of the provider means: krow's own sign-out
	// ends krow's session and nothing else, so without this the next "Sign in" passes straight back
	// through the provider's live session and asks for nothing.
	EndSession string `json:"end_session_endpoint"`
	// CodeChallengeMethods says whether PKCE is supported. krow sends S256 regardless: a provider
	// that ignores it is no worse off, and one that supports it gets the protection.
	CodeChallengeMethods []string `json:"code_challenge_methods_supported"`
}

// Discover fetches the provider's configuration and validates what krow depends on.
//
// At startup, and failing here fails the process. That is the right severity: an instance started
// with SSO configured and a provider that could not be reached would present a sign-in button that
// leads nowhere, and the operator would find out from a user.
func Discover(ctx context.Context, cfg Config) (*Provider, error) {
	// Named one by one rather than as a list of four. The list was what shipped first, and it cost an
	// afternoon: the client secret was the one that was empty, the message said all four were
	// required, and the operator who had set all four went looking at their provider instead of at
	// the one environment variable the binary was not reading.
	var missing []string
	for _, f := range []struct{ name, value string }{
		{"issuer (KROW_OIDC_ISSUER)", cfg.Issuer},
		{"client id (KROW_OIDC_CLIENT_ID)", cfg.ClientID},
		{"client secret (KROW_OIDC_CLIENT_SECRET, environment only)", cfg.ClientSecret},
		{"redirect URL (KROW_OIDC_REDIRECT_URL)", cfg.RedirectURL},
	} {
		if f.value == "" {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("oidc: single sign-on is configured but not complete — %s missing. "+
			"Set them, or leave the issuer empty to leave SSO off", strings.Join(missing, ", "))
	}
	// Checked before anything is fetched, so the error names the configuration rather than a TLS
	// failure three layers down.
	if err := requireHTTPS(cfg.Issuer, "issuer"); err != nil {
		return nil, err
	}

	p := &Provider{cfg: cfg, client: cfg.HTTPClient, now: cfg.Now}
	if p.client == nil {
		// One client for discovery and for the token exchange, so the CA that let discovery through
		// is the CA the exchange trusts — a provider is never trusted for one and not the other.
		client, err := httpClient(cfg.CAFile)
		if err != nil {
			return nil, err
		}
		p.client = client
	} else if cfg.CAFile != "" {
		return nil, errors.New("oidc: both a CA file and an HTTP client were given; the client's " +
			"own trust store would win and the CA file would be ignored")
	}
	if p.now == nil {
		p.now = time.Now
	}

	well := strings.TrimSuffix(cfg.Issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, well, nil)
	if err != nil {
		return nil, fmt.Errorf("oidc: build the discovery request: %w", err)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oidc: fetch %s: %w", well, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oidc: %s returned %s — check the issuer URL; it is the base, not the "+
			"discovery document itself", well, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("oidc: read %s: %w", well, err)
	}
	if err := json.Unmarshal(body, &p.endpoint); err != nil {
		return nil, fmt.Errorf("oidc: parse %s: %w", well, err)
	}

	// The issuer in the document must match the one configured. This is the check that makes every
	// later `iss` comparison mean something: without it, a misconfigured URL would silently anchor
	// the whole flow to whatever answered.
	if strings.TrimSuffix(p.endpoint.Issuer, "/") != strings.TrimSuffix(cfg.Issuer, "/") {
		return nil, fmt.Errorf("oidc: %s declares issuer %q but krow is configured for %q. They must "+
			"match exactly — a provider behind a proxy usually needs its own issuer setting corrected",
			well, p.endpoint.Issuer, cfg.Issuer)
	}
	if p.endpoint.Authorization == "" || p.endpoint.Token == "" {
		return nil, fmt.Errorf("oidc: %s declares no authorization or token endpoint", well)
	}
	// The whole trust argument in this package's doc comment rests on this line. An http:// token
	// endpoint would mean reading an unverified JWT off an unauthenticated connection.
	if err := requireHTTPS(p.endpoint.Token, "token endpoint"); err != nil {
		return nil, err
	}
	// Dropped rather than refused, unlike the token endpoint above. Nothing is read back from this
	// one, so it cannot weaken sign-in, and failing the process over an optional link would take SSO
	// away from an install it works for. It still has to pass, because it ends up as an href on
	// krow's login page: this is the check between a discovery document and a javascript: URL.
	if p.endpoint.EndSession != "" && requireHTTPS(p.endpoint.EndSession, "end session endpoint") != nil {
		p.endpoint.EndSession = ""
	}
	return p, nil
}

// httpClient is the client krow talks to the provider with.
//
// Bounded, because these calls are made while a person waits on a redirect and an identity provider
// that hangs must not hold a request open indefinitely.
func httpClient(caFile string) (*http.Client, error) {
	if caFile == "" {
		return &http.Client{Timeout: 15 * time.Second}, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("oidc: read the CA file %s (KROW_OIDC_CA_FILE): %w. Mount the Secret "+
			"holding the provider's CA there, or unset the variable to use the system roots", caFile, err)
	}
	// The system roots first, and a failure to load them is not fatal: a scratch image may have none,
	// and an empty pool plus the internal CA is then exactly the trust an internal issuer needs.
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		// Refused rather than ignored. A file holding no certificate — a key, a DER file, the wrong
		// Secret key — would otherwise leave the system roots alone, and the operator would be
		// debugging "unknown authority" against a file they believe is in use.
		return nil, fmt.Errorf("oidc: the CA file %s (KROW_OIDC_CA_FILE) contains no PEM certificate. "+
			"It must hold one or more -----BEGIN CERTIFICATE----- blocks", caFile)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return &http.Client{Timeout: 15 * time.Second, Transport: transport}, nil
}

// requireHTTPS refuses a plaintext endpoint, with one carve-out that is not a carve-out in practice.
//
// http://localhost and http://127.0.0.1 are permitted because a provider running on the loopback
// interface of the same machine is not reachable by a network attacker, and refusing it would make
// the flow untestable against a local Keycloak or a stub — which is how anybody would first try
// this. Every other plaintext URL is refused outright.
func requireHTTPS(raw, what string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("oidc: %s %q is not a URL: %w", what, raw, err)
	}
	if u.Scheme == "https" {
		return nil
	}
	host := u.Hostname()
	if u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1") {
		return nil
	}
	return fmt.Errorf("oidc: %s %q is not https. krow validates the ID token by the TLS connection it "+
		"arrived over rather than by its signature (OIDC Core 3.1.3.7), so plaintext here would mean "+
		"trusting an unverified token from an unauthenticated peer", what, raw)
}

// Issuer is the configured issuer, for the login screen's copy.
func (p *Provider) Issuer() string { return p.cfg.Issuer }

// SignOutURL is where a browser goes to end its session at the provider (OIDC RP-Initiated Logout),
// or "" when the provider publishes no such endpoint.
//
// client_id and nothing else. id_token_hint would need the ID token kept at rest for the length of a
// session, for a link, so it is not sent; a provider that insists on it (Okta does) answers this link
// with an error of its own, and the krow session is already gone by then either way.
// post_logout_redirect_uri has to be registered at the provider and an unregistered one is refused
// outright, so sending it would break the link on every install that has not done that.
func (p *Provider) SignOutURL() string {
	if p.endpoint.EndSession == "" {
		return ""
	}
	sep := "?"
	if strings.Contains(p.endpoint.EndSession, "?") {
		sep = "&"
	}
	return p.endpoint.EndSession + sep + url.Values{"client_id": {p.cfg.ClientID}}.Encode()
}

// Start is the values one login attempt needs to remember.
//
// Returned to the caller to put in a cookie rather than kept here: this package holds no per-request
// state, which is what lets two replicas serve the two halves of one login.
type Start struct {
	// URL is where to send the browser.
	URL string
	// State defends against a login CSRF: a code delivered to the callback that the user never asked
	// for. Compared against the copy in the cookie.
	State string
	// Nonce binds the ID token to this attempt, and is checked inside the token. State protects the
	// callback; nonce protects the token — a replayed token from another session carries the wrong
	// one.
	Nonce string
	// Verifier is the PKCE secret. Its S256 hash goes in the authorization request and the verifier
	// itself in the token request, so a stolen authorization code cannot be redeemed by anyone who
	// did not start the flow.
	Verifier string
}

// AuthCodeURL begins a login.
func (p *Provider) AuthCodeURL() (Start, error) {
	state, err := randomToken()
	if err != nil {
		return Start{}, err
	}
	nonce, err := randomToken()
	if err != nil {
		return Start{}, err
	}
	verifier, err := randomToken()
	if err != nil {
		return Start{}, err
	}

	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type": {"code"},
		"client_id":     {p.cfg.ClientID},
		"redirect_uri":  {p.cfg.RedirectURL},
		"scope":         {strings.Join(p.scopes(), " ")},
		"state":         {state},
		"nonce":         {nonce},
		// S256 and never "plain". A provider that does not support PKCE ignores both parameters, and
		// one that does gets the protection; offering `plain` would be offering a downgrade.
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	sep := "?"
	if strings.Contains(p.endpoint.Authorization, "?") {
		sep = "&"
	}
	return Start{
		URL:      p.endpoint.Authorization + sep + q.Encode(),
		State:    state,
		Nonce:    nonce,
		Verifier: verifier,
	}, nil
}

func (p *Provider) scopes() []string {
	// `openid` is what makes this OIDC rather than plain OAuth, and it is not optional.
	out := []string{"openid"}
	scopes := p.cfg.Scopes
	if len(scopes) == 0 {
		scopes = []string{"profile", "email"}
	}
	for _, s := range scopes {
		if s != "" && s != "openid" {
			out = append(out, s)
		}
	}
	return out
}

// Claims is what krow reads out of an ID token.
type Claims struct {
	Subject           string   `json:"sub"`
	Issuer            string   `json:"iss"`
	Audience          audience `json:"aud"`
	Expiry            int64    `json:"exp"`
	Nonce             string   `json:"nonce"`
	Email             string   `json:"email"`
	EmailVerified     *bool    `json:"email_verified"`
	Name              string   `json:"name"`
	PreferredUsername string   `json:"preferred_username"`

	// Raw holds every claim, so the configurable username and group claims can be read without this
	// struct having to know their names.
	Raw map[string]any `json:"-"`
}

// audience is `aud`, which the spec allows to be a string or an array of strings. A provider that
// returns one shape today may return the other tomorrow, and a decode failure at that moment would
// be an outage of sign-in.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*a = audience{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return fmt.Errorf("aud is neither a string nor a list of strings: %w", err)
	}
	*a = many
	return nil
}

func (a audience) has(want string) bool {
	return slices.Contains(a, want)
}

// Exchange redeems the authorization code and returns the verified claims.
//
// "Verified" here means: it came from the token endpoint over TLS, authenticated with the client
// secret, and its iss / aud / exp / nonce are what this attempt expects. The signature is not
// checked, and the package comment says at length why that is the spec's own position for this flow
// rather than a shortcut.
func (p *Provider) Exchange(ctx context.Context, code string, start Start) (Claims, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {p.cfg.RedirectURL},
		"client_id":     {p.cfg.ClientID},
		"code_verifier": {start.Verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint.Token,
		strings.NewReader(form.Encode()))
	if err != nil {
		return Claims{}, fmt.Errorf("oidc: build the token request: %w", err)
	}
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	req.Header.Set("accept", "application/json")
	// client_secret_basic, which every provider supports and which keeps the secret out of the body
	// — and therefore out of any proxy log that records form parameters.
	req.SetBasicAuth(url.QueryEscape(p.cfg.ClientID), url.QueryEscape(p.cfg.ClientSecret))

	resp, err := p.client.Do(req)
	if err != nil {
		return Claims{}, fmt.Errorf("oidc: exchange the code at %s: %w", p.endpoint.Token, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Claims{}, fmt.Errorf("oidc: read the token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		// The provider's error is quoted because it is usually the whole diagnosis
		// (invalid_client, redirect_uri_mismatch), and it contains no secret: the code is spent and
		// the secret was in a header.
		return Claims{}, fmt.Errorf("oidc: the token endpoint returned %s: %s",
			resp.Status, strings.TrimSpace(string(body)))
	}

	var token struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &token); err != nil {
		return Claims{}, fmt.Errorf("oidc: parse the token response: %w", err)
	}
	if token.IDToken == "" {
		return Claims{}, errors.New("oidc: the token response carried no id_token. Check that the " +
			"client is allowed the `openid` scope")
	}
	return p.claimsFrom(token.IDToken, start.Nonce)
}

// claimsFrom decodes the payload and checks what has to be checked.
func (p *Provider) claimsFrom(idToken, nonce string) (Claims, error) {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return Claims{}, errors.New("oidc: the id_token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Claims{}, fmt.Errorf("oidc: decode the id_token payload: %w", err)
	}

	var c Claims
	if err := json.Unmarshal(payload, &c); err != nil {
		return Claims{}, fmt.Errorf("oidc: parse the id_token payload: %w", err)
	}
	if err := json.Unmarshal(payload, &c.Raw); err != nil {
		return Claims{}, fmt.Errorf("oidc: parse the id_token claims: %w", err)
	}

	// These four are what the TLS connection cannot tell us. A token can arrive over a perfectly
	// authentic connection and still be the wrong token: minted for another client, expired, or
	// replayed from a different login attempt.
	switch {
	case strings.TrimSuffix(c.Issuer, "/") != strings.TrimSuffix(p.cfg.Issuer, "/"):
		return Claims{}, fmt.Errorf("oidc: the id_token was issued by %q, not by %q", c.Issuer, p.cfg.Issuer)
	case !c.Audience.has(p.cfg.ClientID):
		return Claims{}, fmt.Errorf("oidc: the id_token is for %v, not for this client", []string(c.Audience))
	case c.Expiry == 0 || p.now().After(time.Unix(c.Expiry, 0)):
		return Claims{}, errors.New("oidc: the id_token has expired. If this is persistent, check the " +
			"clock on the krow pod against the provider's")
	case nonce != "" && c.Nonce != nonce:
		// A token that belongs to somebody else's login. This is the check a replay fails.
		return Claims{}, errors.New("oidc: the id_token does not match this sign-in attempt")
	case c.Subject == "":
		return Claims{}, errors.New("oidc: the id_token carries no subject")
	}
	return c, nil
}

// Username picks the handle for a krow account.
//
// The claim is configurable because providers disagree: Keycloak and Entra populate
// preferred_username, some deployments only have email, and a few only have sub. The fallback order
// is readability first — a screen full of UUIDs is a screen nobody can audit — with sub last because
// it is the only claim guaranteed to exist.
//
// The result is sanitised to what model.Account accepts: an audit line and a URL both carry this, and
// a handle containing a slash or a space is one that will eventually break something.
func (c Claims) Username(claim string) string {
	handle, _ := c.UsernameFrom(claim)
	return handle
}

// UsernameFrom is Username, plus the name of the claim the handle came from — so the caller can hold
// that claim to the standard it needs. The one that matters is "email": a provider may let a user type
// any address, and an address nobody verified must not be able to claim a handle (audit SEC-18).
func (c Claims) UsernameFrom(claim string) (handle, from string) {
	type candidate struct{ value, from string }
	candidates := []candidate{}
	if claim != "" {
		if v, ok := c.Raw[claim].(string); ok {
			candidates = append(candidates, candidate{v, claim})
		}
	}
	candidates = append(candidates,
		candidate{c.PreferredUsername, "preferred_username"},
		candidate{c.Email, "email"},
		candidate{c.Subject, "sub"})
	for _, v := range candidates {
		if handle := sanitiseHandle(v.value); handle != "" {
			return handle, v.from
		}
	}
	return "", ""
}

// EmailUnverified reports a provider that said, explicitly, that the email claim is not verified.
// Absent is not the same: several providers (Entra among them) never send email_verified, and
// refusing every one of their users would make SSO unusable there rather than safer.
func (c Claims) EmailUnverified() bool {
	return c.EmailVerified != nil && !*c.EmailVerified
}

// sanitiseHandle keeps what model.usernamePattern accepts and drops the rest.
//
// Not a rejection, because the claim is not the user's to fix: an email of `a.b+tag@example.com`
// becomes `a.b-tag-example.com`, which is legible and stable. Stability is the property that
// matters — the same claim must produce the same handle on every login, or a person acquires a
// second account.
func sanitiseHandle(v string) string {
	v = strings.TrimSpace(strings.ToLower(v))
	if v == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-._")
	if len(out) > 64 {
		out = strings.Trim(out[:64], "-._")
	}
	// Must start alphanumeric, so a handle cannot be mistaken for a flag.
	for out != "" && !isAlphanumeric(rune(out[0])) {
		out = out[1:]
	}
	return out
}

func isAlphanumeric(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
}

// Groups reads the group list, tolerating the two shapes providers use.
func (c Claims) Groups(claim string) []string {
	if claim == "" {
		claim = "groups"
	}
	switch v := c.Raw[claim].(type) {
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		// Some providers emit a space- or comma-separated string. Split on both rather than picking
		// one: guessing wrong means every user lands on the default role and nobody knows why.
		return strings.FieldsFunc(v, func(r rune) bool { return r == ' ' || r == ',' })
	default:
		return nil
	}
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("oidc: generate a random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
