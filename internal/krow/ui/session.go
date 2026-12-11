package ui

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"krow/internal/krow/auth"
	"krow/internal/krow/model"
	"krow/internal/krow/store"
)

// The session plumbing: the cookie, the identity it resolves to, and sign-in and sign-out.

// IdentityStore is what the UI needs from the identity half of the store.
//
// An interface rather than *store.Store so the guard's tests can supply a fixed set of accounts
// without a database — and so it is visible at a glance that the UI reaches for exactly these
// methods and no others. Note what is absent: nothing here can read a password verifier except
// AccountByUsername, which is the login path.
type IdentityStore interface {
	AccountByUsername(ctx context.Context, username string) (model.Account, error)
	AccountByID(ctx context.Context, id string) (model.Account, error)
	// AccountBySubject and BindSubject are single sign-on's: an OIDC account is its provider's `sub`.
	AccountBySubject(ctx context.Context, subject string) (model.Account, error)
	BindSubject(ctx context.Context, id, subject string) error
	ListAccounts(ctx context.Context) ([]model.Account, error)
	CountAdmins(ctx context.Context) (int, error)
	CreateAccount(ctx context.Context, a model.Account) (model.Account, error)
	UpdateAccount(ctx context.Context, a model.Account) error
	SetPassword(ctx context.Context, id, verifier string) error
	TouchLogin(ctx context.Context, id string) error
	DeleteAccount(ctx context.Context, id string) error

	ListOrganisations(ctx context.Context) ([]model.Organisation, error)
	// OrganisationByName resolves one by its DNS-label name. The single sign-on organisation map is
	// written by a person in Helm values, so it names organisations rather than carrying the ULIDs krow
	// minted — which means the UI needs a by-name lookup to turn a granted name into an id.
	OrganisationByName(ctx context.Context, name string) (model.Organisation, error)
	CreateOrganisation(ctx context.Context, o model.Organisation) (model.Organisation, error)
	DeleteOrganisation(ctx context.Context, id string) error
	SetMembership(ctx context.Context, m model.Membership) error
	RemoveMembership(ctx context.Context, accountID, orgID string) error
	MembershipsOf(ctx context.Context, accountID string) (map[string]model.Role, error)
	MembersOf(ctx context.Context, orgID string) ([]model.Membership, error)

	CreateSession(ctx context.Context, tokenHash, accountID, csrf string, expires time.Time, userAgent, ip string) error
	// TrimSessions bounds how many live sessions one account holds. See store.MaxSessionsPerAccount:
	// signing in deliberately does *not* end other sessions — a phone must not sign out a laptop — so
	// something has to stop the count growing without limit.
	TrimSessions(ctx context.Context, accountID, keep string) (int64, error)
	SessionByHash(ctx context.Context, tokenHash string) (store.Session, error)
	TouchSession(ctx context.Context, tokenHash string, expires time.Time) error
	DeleteSession(ctx context.Context, tokenHash string) error
	DeleteSessionsOf(ctx context.Context, accountID string) (int64, error)
}

const (
	// sessionCookie is prefixed `__Host-` when the connection is secure, which is the strongest
	// scoping a cookie can have: the browser refuses to accept it unless it is Secure, has no
	// Domain attribute and has Path=/. That makes it impossible for a sibling subdomain — or
	// anything that manages to get a certificate for one — to set or overwrite the session.
	//
	// Without TLS the prefix cannot be used at all, so the name is the plain one. That is the
	// honest consequence of allowing plain HTTP for local use, and it is logged at startup.
	sessionCookie       = "krow_session"
	sessionCookieSecure = "__Host-krow_session"

	// csrfField is the hidden input every form carries. Read from the body, or from the
	// X-CSRF-Token header for HTMX requests.
	csrfField = "csrf_token"

	// defaultSessionIdle is how long a session survives without a request. Slid forward on
	// activity, so this is an idle timeout and not a session length.
	defaultSessionIdle = 12 * time.Hour
	// defaultSessionMax is how long a session lives at most, however active, counted from the
	// sign-in. Without it a session slid for ever, and a role is recomputed only at sign-in: an
	// administrator removed at the identity provider stayed one in krow for as long as they kept
	// using it (audit SEC-41). A week asks a person to sign in again once a week.
	defaultSessionMax = 7 * 24 * time.Hour
	// touchInterval is how stale last_seen_at may get before the slide is written. Without it
	// every request writes a row, which on SQLite means every request takes the write lock —
	// turning a read-heavy dashboard into a serialised one.
	touchInterval = 5 * time.Minute
)

// AuthConfig is the identity half of the server's configuration.
type AuthConfig struct {
	// Secure marks the cookie Secure and switches to the __Host- prefix. Set from the request
	// scheme at startup rather than guessed per request, because a cookie that is sometimes
	// Secure is a cookie that gets replaced by a non-Secure one.
	Secure bool
	// SessionIdle overrides defaultSessionIdle. Zero means the default.
	SessionIdle time.Duration
	// SessionMax overrides defaultSessionMax. Zero means the default.
	SessionMax time.Duration
	// SSONote is shown on the login form when an external provider is configured, so a user who
	// should not be typing a local password is told where to go instead. Empty hides the block.
	SSONote string
	// TrustedProxies are the networks whose `X-Forwarded-For` may be believed for rate limiting.
	//
	// Empty — the default — means believe nobody, and the throttle keys on the peer address. Set
	// it to the ingress controller's pod network when krow is behind one, or every user shares a
	// bucket and guessing one account locks out its real holder.
	TrustedProxies []*net.IPNet
}

// sessionInfo is the part of a live session the guard needs, or the zero value.
type sessionInfo struct {
	TokenHash string
	CSRFToken string
	ExpiresAt time.Time
}

func sameToken(a, b string) bool { return auth.SameToken(a, b) }

// resolveSession turns a request's cookie into a principal.
//
// Never returns an error. A bad, expired or forged cookie resolves to "anonymous" and the guard
// then redirects to the login form; there is nothing useful to tell the client about *why* its
// cookie failed, and saying so distinguishes "expired" from "never existed" for an attacker.
func (s *Server) resolveSession(r *http.Request) (*model.Principal, sessionInfo) {
	c, err := r.Cookie(s.cookieName())
	if err != nil || c.Value == "" {
		return nil, sessionInfo{}
	}
	hash := auth.HashToken(c.Value)
	sess, err := s.Identity.SessionByHash(r.Context(), hash)
	if err != nil {
		return nil, sessionInfo{}
	}
	// The absolute bound, checked here and not only through expires_at: a session created before
	// the bound existed has an expires_at that knows nothing of it.
	end := sess.CreatedAt.Add(s.sessionMax())
	if !s.Now().Before(end) {
		return nil, sessionInfo{}
	}
	account, err := s.Identity.AccountByID(r.Context(), sess.AccountID)
	if err != nil || account.Disabled {
		// A disabled account with a live cookie must not pass. This is the case that server-side
		// sessions exist for: a self-contained token would still verify here.
		return nil, sessionInfo{}
	}
	orgRoles, err := s.Identity.MembershipsOf(r.Context(), account.UID)
	if err != nil {
		// Read failure on the *authorisation* data. Fail closed: continue with no organisation
		// roles rather than with unknown ones, so a database hiccup narrows access instead of
		// widening it.
		s.Logger.Error("could not read memberships; continuing with global role only",
			"account", account.Username, "err", err)
		orgRoles = map[string]model.Role{}
	}

	// Slide the idle window, but not on every request — see touchInterval.
	idle := s.sessionIdle()
	if time.Since(sess.LastSeenAt) > touchInterval {
		if err := s.Identity.TouchSession(r.Context(), hash, minTime(s.Now().Add(idle), end)); err != nil {
			// Not fatal: the session is still valid, it just expires earlier than it might
			// have. Logged because a persistent failure here means the archive volume is
			// read-only.
			s.Logger.Warn("could not extend a session", "err", err)
		}
	}

	return &model.Principal{Account: account, OrgRoles: orgRoles},
		sessionInfo{TokenHash: hash, CSRFToken: sess.CSRFToken, ExpiresAt: sess.ExpiresAt}
}

func (s *Server) cookieName() string {
	if s.Auth.Secure {
		return sessionCookieSecure
	}
	return sessionCookie
}

func (s *Server) sessionIdle() time.Duration {
	if s.Auth.SessionIdle > 0 {
		return s.Auth.SessionIdle
	}
	return defaultSessionIdle
}

func (s *Server) sessionMax() time.Duration {
	if s.Auth.SessionMax > 0 {
		return s.Auth.SessionMax
	}
	return defaultSessionMax
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// CSRFToken returns the token for the current request's session, for a form to embed.
//
// Read from the context the guard filled, not resolved again: resolveSession is three queries and
// the guard already ran them for this request. The fallback resolve remains for the one caller
// shape that has no guard in front — a handler invoked directly in a test.
func (s *Server) CSRFToken(r *http.Request) string {
	if s.Identity == nil {
		return ""
	}
	if sess, ok := sessionInfoFrom(r.Context()); ok {
		return sess.CSRFToken
	}
	_, sess := s.resolveSession(r)
	return sess.CSRFToken
}

// redirectToLogin sends an anonymous request to the form, remembering where it was going.
//
// The `next` parameter is validated on the way back out (see safeNext): a redirect target read
// from a query string is an open-redirect unless it is checked, and "it is only used after
// login" is exactly when it is most useful to an attacker.
func (s *Server) redirectToLogin(w http.ResponseWriter, r *http.Request) {
	// A script is not a browser: a redirect to an HTML login form is a 200 it would parse as data. The
	// API answers with the status that says what is missing.
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeJSON(w, http.StatusUnauthorized, apiError{Error: "sign in first: this API uses the session of the screens"})
		return
	}
	// An HTMX request must not be answered with a redirect to a full page: htmx would swap the
	// login form into whatever fragment target the request had. This tells the browser to do a
	// full navigation instead.
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Redirect", "/login")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	to := "/login"
	if r.Method == http.MethodGet && r.URL.Path != "/" {
		to += "?next=" + url.QueryEscape(r.URL.RequestURI())
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// safeNext validates a post-login redirect target.
//
// Only a path on this host, and it must not itself be the login page. Everything else — a
// scheme, a host, a protocol-relative `//evil.example` — is discarded in favour of "/". An
// open redirect on a login page is the standard way a phishing link is made to look genuine.
func safeNext(raw string) string {
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return "/"
	}
	// Backslashes are treated as slashes by some browsers. Control characters are worse: a browser
	// strips tab and newline from a URL before reading it, so `/\t/evil.example` arrives as
	// `//evil.example`, another host (audit SEC-39). CR and LF are also header-splitting attempts.
	// None of them belongs in a path krow generated, so every byte below 0x20, and DEL, is refused.
	if strings.ContainsFunc(raw, func(c rune) bool { return c == '\\' || c < 0x20 || c == 0x7f }) {
		return "/"
	}
	// What remains must parse as a path, with no scheme and no host: the last word goes to the
	// parser rather than to the prefix checks above.
	if u, err := url.Parse(raw); err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}
	if strings.HasPrefix(raw, "/login") {
		return "/"
	}
	return raw
}

// signIn creates a session and sets the cookie.
func (s *Server) signIn(w http.ResponseWriter, r *http.Request, account model.Account) error {
	token, err := auth.NewToken()
	if err != nil {
		return err
	}
	csrf, err := auth.NewToken()
	if err != nil {
		return err
	}
	expires := s.Now().Add(min(s.sessionIdle(), s.sessionMax()))
	if err := s.Identity.CreateSession(r.Context(), auth.HashToken(token), account.UID, csrf,
		expires, r.UserAgent(), s.reportedIP(r)); err != nil {
		return err
	}
	// The count is bounded after the new session exists, so the one just created is always among those
	// kept. Not fatal for the same reason TouchLogin is not: refusing a sign-in because old rows could not
	// be tidied would turn a full disk into "nobody can sign in".
	if n, err := s.Identity.TrimSessions(r.Context(), account.UID, auth.HashToken(token)); err != nil {
		s.Logger.Warn("could not bound the account's sessions", "account", account.Username, "err", err)
	} else if n > 0 {
		s.Logger.Info("dropped the oldest sessions of an account past the cap",
			"account", account.Username, "dropped", n)
	}
	if err := s.Identity.TouchLogin(r.Context(), account.UID); err != nil {
		// Not fatal. Failing a login because a bookkeeping column could not be written would
		// turn a full disk into "nobody can sign in".
		s.Logger.Warn("could not record a login timestamp", "err", err)
	}

	http.SetCookie(w, &http.Cookie{
		Name:  s.cookieName(),
		Value: token,
		Path:  "/",
		// No Expires and no MaxAge: a session cookie, gone when the browser closes. The
		// server-side row is what actually bounds the lifetime, so a persistent cookie would
		// only make a stolen one useful for longer.
		HttpOnly: true,
		Secure:   s.Auth.Secure,
		// Lax and not Strict: Strict would break every link into krow from a chat client or an
		// email, which is how people actually reach a job's page. The CSRF token and the origin
		// check are what defend writes, so the cookie's SameSite is defence in depth rather
		// than the boundary.
		SameSite: http.SameSiteLaxMode,
	})
	s.Logger.Info("signed in", "account", account.Username, "role", account.Role, "ip", s.reportedIP(r))
	return nil
}

// signOut clears the cookie and deletes the row.
func (s *Server) signOut(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(s.cookieName()); err == nil && c.Value != "" {
		if err := s.Identity.DeleteSession(r.Context(), auth.HashToken(c.Value)); err != nil {
			s.Logger.Warn("could not delete a session row on sign-out", "err", err)
		}
	}
	// MaxAge -1 deletes. Every other attribute must match the one that was set, or some
	// browsers keep the original cookie alongside the deletion.
	http.SetCookie(w, &http.Cookie{
		Name: s.cookieName(), Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.Auth.Secure, SameSite: http.SameSiteLaxMode,
	})
}

// clientIP is best-effort and is recorded, never trusted.
//
// X-Forwarded-For is attacker-controlled unless a proxy is known to rewrite it, so this reads
// it for the audit line and nothing else. Nothing in the product authorises on an address —
// which is also why the throttle keys on username *and* address rather than address alone.
// Two addresses, and the distinction is the fix for audit finding SEC-9.
//
// The previous version of this file had one function, `clientIP`, whose comment said the value was
// read "for the audit line and nothing else" — and two files away it keyed the login throttle. One
// attacker-chosen `X-Forwarded-For` per request therefore defeated the lockout entirely, and with it
// the only bound on unauthenticated PBKDF2.
//
// So there are now two functions with names that cannot be confused, and the security-relevant one
// takes no header at all unless the operator has said which proxies may set it:
//
//	throttleIP  the value a rate limiter may key on. RemoteAddr, unless the peer is a configured
//	            trusted proxy, in which case the last hop it reports.
//	reportedIP  what to write in an audit line. May be attacker-supplied and is labelled as such.

// throttleIP is the address a rate limiter may key on.
//
// RemoteAddr by default, because that is the only value the process observed rather than was told.
// `X-Forwarded-For` is honoured *only* when the immediate peer is inside AuthConfig.TrustedProxies —
// there is no way to distinguish a real proxy from a client claiming to be one, so the operator has
// to say.
//
// Why trusted proxies are worth supporting rather than always using RemoteAddr: behind an Ingress
// every request arrives from the controller's address, so keying on RemoteAddr would put every user
// of the install in one bucket. An attacker guessing one account would then lock out the real holder
// of that account — a denial of service delivered through the security control, which is precisely
// the failure ThrottleKey's comment warns about.
func (s *Server) throttleIP(r *http.Request) string {
	peer := peerIP(r)
	if len(s.Auth.TrustedProxies) == 0 {
		return peer
	}
	ip := net.ParseIP(peer)
	if ip == nil || !s.trusted(ip) {
		// The peer is not a proxy we accept forwarding from, so whatever it claims is ignored.
		return peer
	}
	// Trusted peer: take the *last* entry it appended, not the first. The first is client-supplied
	// and travels through untrusted hops; the last is what the trusted proxy itself observed.
	fwd := r.Header.Get("X-Forwarded-For")
	if fwd == "" {
		return peer
	}
	parts := strings.Split(fwd, ",")
	last := strings.TrimSpace(parts[len(parts)-1])
	if net.ParseIP(last) == nil {
		return peer
	}
	return last
}

func (s *Server) trusted(ip net.IP) bool {
	for _, cidr := range s.Auth.TrustedProxies {
		if cidr != nil && cidr.Contains(ip) {
			return true
		}
	}
	return false
}

// reportedIP is for the audit line only, and may be attacker-supplied.
//
// It returns the peer address, and appends what the peer claimed when that differs — so a log line
// records both without either being mistaken for the other. Never used for a decision; the name and
// this comment are the whole defence, so do not reuse it for one.
func (s *Server) reportedIP(r *http.Request) string {
	peer := peerIP(r)
	fwd := strings.TrimSpace(r.Header.Get("X-Forwarded-For"))
	if fwd == "" || fwd == peer {
		return peer
	}
	// Bounded: the header is attacker-controlled and an unbounded one would be an unbounded log
	// line, which is a log-flooding vector rather than a record.
	if len(fwd) > 120 {
		fwd = fwd[:120] + "…"
	}
	return peer + " (claims " + fwd + ")"
}

// peerIP is the address the connection actually came from.
func peerIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// errInvalidLogin is the single message both a wrong username and a wrong password produce.
//
// One message, deliberately. Distinguishing them tells an attacker which usernames exist, which
// turns a password-guessing problem into a two-step one — and auth.DummyVerify makes sure the
// timing does not give away what the wording refuses to.
var errInvalidLogin = errors.New("that username and password do not match an account")
