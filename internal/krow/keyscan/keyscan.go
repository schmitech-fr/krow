// Package keyscan fetches SSH host keys, the way ssh-keyscan does.
//
// Why this exists at all. An Ansible job that reaches hosts over SSH needs a known_hosts, because
// the runtime sets ANSIBLE_HOST_KEY_CHECKING=True and checking against an absent file fails against
// every host — from inside a pod, with nothing on any screen pointing at the cause, because krow
// never reads back a secret it wrote. Until now the only way to produce that file was to run
// ssh-keyscan somewhere with network access to the fleet and paste the output, and the paste was
// where it went wrong: keyed on the inventory alias instead of the address, CRLF from a textarea, or
// the wrong file entirely.
//
// What this does *not* change is the trust model, and that is worth being blunt about. Scanning a
// host trusts whatever answered the lookup, exactly as `ssh-keyscan` at a terminal does. It is
// trust-on-first-use with two properties that make it defensible: it happens **once**, at
// registration, rather than on every connection — a job pod is fresh each run with no persistent
// known_hosts, so `StrictHostKeyChecking=accept-new` there would be first contact every time and
// would verify nothing — and the fingerprints are **shown to a person before anything is stored**.
// The scan is a typing aid for a decision an operator makes; it is not a verification.
//
// Out-of-band comparison stays the only real verification, which is why Fingerprint is in the SHA256
// spelling `ssh-keygen -l` prints: it is meant to be read against what the host's owner published.
//
// # golang.org/x/crypto, and the advisory that comes with it
//
// This package is why the module has a direct dependency on golang.org/x/crypto. The alternative was
// hand-rolling the version exchange, KEXINIT and curve25519 exchange needed to reach a host key —
// several hundred lines of protocol whose failure mode is a *wrong fingerprint*, which is a security
// feature that looks like it works. "Doing it ourselves would be worse" is the reason, and it is the
// one the Definition of Done asks for.
//
// govulncheck reports GO-2026-5932 against the module from here on: golang.org/x/crypto/openpgp is
// unmaintained. krow does not import it, the finding is at module level rather than in a package this
// code calls, and the advisory has no fixed version — so it cannot be resolved by a bump and will keep
// appearing. Recorded here so the next person to run govulncheck does not go looking.
package keyscan

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"krow/internal/krow/port"
)

// Port is fixed at 22 and is deliberately not configurable from a request.
//
// This is the answer to a concern the removed forge resolver also had to state: that a value from a
// form must not decide where krow's own network access goes. It cannot be removed here, because the
// host to scan *is* the input; what it can be is bounded. With the port fixed, a crafted submission
// can learn only whether something answers SSH on an address it names and what host key it offers,
// which is public data on any host that has one. It cannot be turned into a port prober, and it
// cannot reach an HTTP metadata endpoint.
//
// A non-standard SSH port is therefore not scannable, and that is a known gap rather than an
// oversight: taking the port from the form is the change that would make this a general-purpose
// probe, so it waits for the per-host allowlist that also narrows krow's egress.
const Port = "22"

// MaxHosts bounds one scan. A request naming more is refused rather than truncated — a silently
// shortened scan produces a known_hosts that is missing hosts nobody knows are missing, which is the
// exact failure this feature exists to end.
const MaxHosts = 64

// DefaultBudget bounds a whole scan when the caller sets none.
//
// Chosen against the reader rather than against the fleet: this runs inside a request somebody is
// watching, and a control that has not answered in half a minute has already failed as far as they
// are concerned. Sixty-four reachable hosts finish far inside it; sixty-four firewalled ones no
// longer take twenty-seven minutes to say so.
const DefaultBudget = 30 * time.Second

// Scanner dials hosts and collects their keys. It implements port.HostKeyScanner.
type Scanner struct {
	// Timeout bounds one connection. Short on purpose: this runs inside an HTTP request, and a host
	// that is not answering is far more likely to be firewalled than slow.
	Timeout time.Duration
	// Budget bounds the whole scan, because Timeout does not: it is per connection, and the number
	// of connections is (hosts × algorithms). Zero means DefaultBudget.
	Budget time.Duration
	// Dial is the hook the tests replace. Nil means net.Dialer.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// algorithms is which host key types to ask for, in the order they are tried.
//
// One connection per algorithm, because a server offers the single type the handshake negotiated and
// there is no way to ask for all of them at once. Every one that answers is collected rather than
// stopping at the first: a host may rotate to a different type, and an entry for a type the host later
// stops offering costs nothing while a missing one fails the connection.
//
// **rsa-sha2-256 and rsa-sha2-512 are here because `ssh-rsa` alone does not get an RSA host key from a
// modern server.** Found by scanning a real sshd, which published three host keys and returned two:
// OpenSSH 8.8 onwards disables the `ssh-rsa` *signature algorithm* by default — the key is still RSA,
// but the negotiated signature is rsa-sha2-*, and asking only for `ssh-rsa` is refused. On a host whose
// only host key is RSA that produced the worst possible outcome: every algorithm failed, so the screen
// reported "did not answer before the timeout" over a host that had answered perfectly well and simply
// disagreed about one name.
//
// `ssh-rsa` stays, last, for the old hosts that offer nothing else — which are exactly the hosts
// somebody is automating with Ansible.
var algorithms = []string{
	ssh.KeyAlgoED25519,
	ssh.KeyAlgoECDSA256,
	ssh.KeyAlgoRSASHA256,
	ssh.KeyAlgoRSASHA512,
	ssh.KeyAlgoRSA,
}

// hostKeyType is the name a known_hosts entry has to carry for this key.
//
// The signature algorithm and the key type are different things, and only the second belongs in the
// file: an RSA host key negotiated as rsa-sha2-256 is still `ssh-rsa` on disk, and OpenSSH matches the
// entry on that. Writing the signature name would produce a line no client ever looks up — the same
// class of failure as keying an entry on the wrong hostname, and just as invisible.
//
// Written as a mapping rather than trusting key.Type() because which of the two that returns depends on
// how the key arrived, and this has to be the one that is right either way.
func hostKeyType(key ssh.PublicKey) string {
	switch key.Type() {
	case ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512:
		return ssh.KeyAlgoRSA
	default:
		return key.Type()
	}
}

// errCaptured aborts the handshake the instant the host key is in hand.
//
// This is the mechanism, not an error condition: returning non-nil from HostKeyCallback stops the
// connection *before* authentication is attempted, which is what makes a scan unable to leak
// anything. No credential is configured on the client either, so there are two independent reasons
// nothing can be sent.
var errCaptured = errors.New("host key captured")

// Scan collects the host keys of each host, one result per host in the order given.
//
// Sequential rather than concurrent. A scan is a handful of hosts at registration time, the
// connections are short, and a fan-out here would be a burst of SSH connections from krow's pod
// aimed at addresses that came out of a form — cheap to do and hard to justify.
func (s Scanner) Scan(ctx context.Context, hosts []string) ([]port.HostKeys, error) {
	if len(hosts) == 0 {
		return nil, errors.New("no hosts to scan")
	}
	if len(hosts) > MaxHosts {
		return nil, fmt.Errorf("%d hosts in one scan, over the limit of %d: scan them in batches, "+
			"and note that a host list this long is usually generated, which is a case for keeping "+
			"the inventory in a repository", len(hosts), MaxHosts)
	}
	// One deadline over the whole scan, not just per connection.
	//
	// Per-connection timeouts bound nothing in aggregate: 64 hosts × 5 algorithms × 5s is about
	// twenty-seven minutes, and the server sets no write timeout, so the request simply sat there
	// with the button disabled while htmx and any proxy in front gave up long before. The
	// break-on-dial-failure below removes most of that, and this is the floor under the rest — a
	// host that accepts a connection and then says nothing costs a full timeout however many of
	// them there are.
	//
	// Hosts past the deadline are *reported*, not dropped. A scan that silently returned fewer
	// results than it was asked for would produce a known_hosts missing entries nobody knows are
	// missing, which is this feature's own failure mode.
	budget := s.Budget
	if budget <= 0 {
		budget = DefaultBudget
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	out := make([]port.HostKeys, 0, len(hosts))
	for i, h := range hosts {
		if ctx.Err() != nil {
			for _, remaining := range hosts[i:] {
				out = append(out, port.HostKeys{Host: remaining, Err: fmt.Sprintf(
					"the scan ran out of time after %s before reaching this host. Scan fewer hosts "+
						"at once, or check that the unreachable ones above are the cause.", budget)})
			}
			return out, nil
		}
		out = append(out, s.scanOne(ctx, h))
	}
	return out, nil
}

func (s Scanner) scanOne(ctx context.Context, host string) port.HostKeys {
	res := port.HostKeys{Host: host}
	var failures []string
	// Deduplicated by fingerprint, because three of the algorithms above ask for the same *key*: an
	// RSA host key answers to rsa-sha2-512, rsa-sha2-256 and sometimes ssh-rsa, and without this the
	// credential would carry the identical line three times. Harmless to ssh and a mess to read, which
	// on a screen that says "check these fingerprints" is its own kind of failure.
	seen := map[string]bool{}
	for _, alg := range algorithms {
		key, err := s.hostKey(ctx, host, alg)
		if err != nil {
			failures = append(failures, err.Error())
			// A host that would not accept a connection will not accept the next four either.
			//
			// Without this, every unreachable host cost five full timeouts — 25s at the configured
			// 5s — so a pasted subnet of 64 firewalled addresses held one request for about
			// twenty-seven minutes, with the button disabled and no result. Only a *dial* failure
			// says this; a handshake that fails after connecting means the host is there and
			// disagrees about the algorithm, which is exactly when the remaining four are worth
			// trying.
			if isDialFailure(err) {
				break
			}
			continue
		}
		fingerprint := ssh.FingerprintSHA256(key)
		if seen[fingerprint] {
			continue
		}
		seen[fingerprint] = true
		res.Keys = append(res.Keys, port.HostKey{
			Algorithm: hostKeyType(key),
			// Keyed on the host as asked for, which is the whole reason this is worth building:
			// ssh looks up the string it connects to, and a scan that produced an entry under any
			// other spelling would reproduce by hand the mistake it is meant to prevent.
			//
			// Assembled rather than taken from MarshalAuthorizedKey, which writes key.Type() — the
			// negotiated *signature* name, so an RSA key reached through rsa-sha2-256 would be written
			// as `rsa-sha2-256` and looked up by nobody. Only the base64 comes from there.
			Line:        host + " " + hostKeyType(key) + " " + base64.StdEncoding.EncodeToString(key.Marshal()),
			Fingerprint: fingerprint,
		})
	}
	if len(res.Keys) == 0 {
		// Every algorithm failed, which in practice means the host did not answer at all rather than
		// that it speaks none of them. The first failure is the informative one — the rest are the
		// same refusal repeated.
		res.Err = firstFailure(failures, host)
	}
	return res
}

// dialError marks a failure that happened before any SSH bytes crossed the wire.
//
// Wrapped rather than inspected with errors.As on net.Error, because the distinction that matters is
// *where* it failed and not what kind of error it is: a handshake can also time out, and treating
// that as an unreachable host would skip the four algorithms worth trying against a host that is
// plainly there.
type dialError struct{ err error }

func (e dialError) Error() string { return e.err.Error() }
func (e dialError) Unwrap() error { return e.err }

func isDialFailure(err error) bool {
	var d dialError
	return errors.As(err, &d)
}

// hostKey completes just enough of one SSH handshake to see the host key.
func (s Scanner) hostKey(ctx context.Context, host, algorithm string) (ssh.PublicKey, error) {
	addr := net.JoinHostPort(host, Port)

	dial := s.Dial
	if dial == nil {
		d := &net.Dialer{Timeout: s.Timeout}
		dial = d.DialContext
	}
	conn, err := dial(ctx, "tcp", addr)
	if err != nil {
		return nil, dialError{err}
	}
	defer conn.Close()
	if s.Timeout > 0 {
		// A deadline on the socket as well as on the dial: a host that accepts the connection and
		// then says nothing would otherwise hold an HTTP request open until the client gives up.
		_ = conn.SetDeadline(time.Now().Add(s.Timeout))
	}

	var captured ssh.PublicKey
	cfg := &ssh.ClientConfig{
		// A user name is required by the protocol and is never used: the handshake is abandoned
		// before authentication. Recognisable on purpose — an operator reading their own sshd log
		// should be able to tell this apart from an intrusion attempt.
		User: "krow-keyscan",
		// No auth methods at all. Belt and braces with errCaptured below.
		Auth:              nil,
		HostKeyAlgorithms: []string{algorithm},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			captured = key
			return errCaptured
		},
		Timeout: s.Timeout,
	}
	//nolint:dogsled // the three connection values are deliberately discarded: see below.
	c, _, _, err := ssh.NewClientConn(conn, addr, cfg)
	if c != nil {
		// Unreachable while the callback returns an error, and closed anyway: a scan that left a
		// connection open would be a scan that authenticated.
		_ = c.Close()
	}
	if captured != nil {
		// The expected path. err is errCaptured wrapped in the handshake's own message and is not
		// a failure.
		return captured, nil
	}
	if err == nil {
		return nil, errors.New("the handshake completed without offering a host key")
	}
	return nil, err
}

// firstFailure turns a connection error into a sentence naming the fix.
//
// The raw errors are the ones people paste into a search engine and get nowhere with: "connection
// refused" against port 22 says nothing about *which* 22, and a DNS failure looks identical to a
// firewall drop once it is three wrappers deep.
func firstFailure(failures []string, host string) string {
	if len(failures) == 0 {
		return fmt.Sprintf("%s offered no host key", host)
	}
	first := failures[0]
	switch {
	case strings.Contains(first, "no such host"):
		return fmt.Sprintf("%s does not resolve from inside the cluster. krow uses the cluster's "+
			"DNS, so a name that works on your laptop may not resolve here — use the address, "+
			"which is also what the inventory should carry.", host)
	case strings.Contains(first, "connection refused"):
		return fmt.Sprintf("nothing is listening on %s:%s. The host is reachable and is not "+
			"running sshd there.", host, Port)
	case strings.Contains(first, "i/o timeout") || strings.Contains(first, "deadline exceeded"):
		return fmt.Sprintf("%s:%s did not answer before the timeout — a firewall or a "+
			"NetworkPolicy dropping the connection looks exactly like this, and so does a host "+
			"that is switched off.", host, Port)
	}
	return fmt.Sprintf("%s: %s", host, first)
}

// ParseTargets reads the hosts out of what somebody typed or pasted into one box.
//
// Commas, spaces and newlines all separate, because all three are what people produce: a comma list
// copied from an inventory line, a space-separated list from an ssh-keyscan command, or one host per
// line from a spreadsheet. Duplicates are dropped so the resulting known_hosts does not carry an
// entry twice.
func ParseTargets(s string) []string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r' || r == '\t' || r == ' ' || r == ';'
	})
	var out []string
	seen := map[string]bool{}
	for _, f := range fields {
		// An `ansible_host=10.0.0.1` token pasted straight out of an inventory: take the value,
		// since that is the string ssh will look up.
		if _, v, ok := strings.Cut(f, "ansible_host="); ok {
			f = v
		}
		f = strings.TrimSpace(f)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}
