package keyscan

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"krow/internal/krow/model"
)

// A real sshd is the only thing worth testing this against.
//
// The mechanism under test is a handshake abandoned halfway, and the two properties that matter —
// the entry is keyed on the string that was asked for, and nothing authenticates — are properties of
// what crosses the wire. A stub returning canned lines would assert the shape of the stub.

// TestTheEntryIsKeyedOnTheHostThatWasAskedFor is the whole reason this feature exists.
//
// The host is dialled through the Dial hook, so the name asked for and the address connected to are
// deliberately different — which is exactly the situation the operator is in, and exactly where
// `ssh-keyscan` at a terminal produces the wrong key: it records what *it* connected to.
func TestTheEntryIsKeyedOnTheHostThatWasAskedFor(t *testing.T) {
	srv := startSSH(t)

	res, err := srv.scanner().Scan(t.Context(), []string{"edge-01"})
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(res) != 1 {
		t.Fatalf("got %d results, want 1", len(res))
	}
	if res[0].Err != "" {
		t.Fatalf("scanning the test server failed: %s", res[0].Err)
	}
	if len(res[0].Keys) == 0 {
		t.Fatal("no host key collected from a server that has one")
	}

	key := res[0].Keys[0]
	if !strings.HasPrefix(key.Line, "edge-01 ") {
		t.Errorf("the entry is keyed %q, want it keyed on edge-01 — the string ssh will look up",
			firstField(key.Line))
	}
	if got := ssh.FingerprintSHA256(srv.hostKey.PublicKey()); key.Fingerprint != got {
		t.Errorf("fingerprint = %q, want %q; an operator compares this against what the host's "+
			"owner published, so a wrong one is worse than none", key.Fingerprint, got)
	}

	// And the line has to be one the matcher then agrees covers that host, or the coverage check
	// would refuse every definition using a credential built by this scan.
	patterns := model.KnownHostsPatterns([]byte(key.Line + "\n"))
	missing, certain := model.HostsWithoutHostKey([]string{"edge-01"}, patterns)
	if !certain || len(missing) > 0 {
		t.Errorf("the scanned line does not cover the host it was scanned for "+
			"(missing=%v certain=%v)", missing, certain)
	}
	if err := model.KnownHostsProblem([]byte(key.Line + "\n")); err != nil {
		t.Errorf("the scanned line is not accepted as a known_hosts: %v", err)
	}
}

// TestAScanNeverAuthenticates is the security property, and it is asserted from the server's side
// because that is the only place it is observable. Two independent reasons hold it — the client is
// configured with no auth methods, and the host key callback aborts the handshake before auth — and
// this test would fail if either were removed while the other looked sufficient.
func TestAScanNeverAuthenticates(t *testing.T) {
	srv := startSSH(t)

	if _, err := srv.scanner().Scan(t.Context(), []string{"edge-01"}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if n := srv.authAttempts.Load(); n != 0 {
		t.Errorf("the server saw %d authentication attempts, want 0: a scan that authenticates is "+
			"a scan that can leak something", n)
	}
}

// TestOneDeadHostDoesNotLoseTheLiveOnes. A fleet has an unreachable member, and a scan that failed
// whole would send the operator back to pasting — which is the thing being replaced.
func TestOneDeadHostDoesNotLoseTheLiveOnes(t *testing.T) {
	srv := startSSH(t)
	s := srv.scanner()
	// Anything named "dead" refuses the connection; everything else reaches the test server.
	s.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.HasPrefix(addr, "dead") {
			return nil, &net.OpError{Op: "dial", Err: errRefused{}}
		}
		return net.Dial("tcp", srv.addr)
	}

	res, err := s.Scan(t.Context(), []string{"dead", "edge-01"})
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("got %d results, want 2 — one per host, in the order asked for", len(res))
	}
	if res[0].Err == "" {
		t.Error("the unreachable host reported no error")
	}
	if !strings.Contains(res[0].Err, "22") {
		t.Errorf("the error does not say which port was tried: %s", res[0].Err)
	}
	if len(res[1].Keys) == 0 {
		t.Error("the reachable host produced no key, so one dead host lost the live one")
	}
}

// TestTooManyHostsIsRefusedRatherThanTruncated: a silently shortened scan produces a known_hosts
// missing hosts nobody knows are missing, which is this feature's own failure mode.
func TestTooManyHostsIsRefusedRatherThanTruncated(t *testing.T) {
	hosts := make([]string, MaxHosts+1)
	for i := range hosts {
		hosts[i] = "h"
	}
	if _, err := (Scanner{}).Scan(context.Background(), hosts); err == nil {
		t.Fatal("accepted more hosts than the limit")
	}
}

// TestAnRSAOnlyHostIsScannedAndWrittenAsSshRsa is a regression test for a scan that reported a host
// as unreachable when it had answered perfectly well.
//
// Found by scanning a real sshd on a cluster: it published three host keys and the scan returned two.
// OpenSSH 8.8 onwards disables the `ssh-rsa` *signature algorithm* by default, so asking only for
// `ssh-rsa` gets an RSA host key from nothing modern — and on a host whose only key is RSA every
// algorithm then failed and the screen said "did not answer before the timeout".
//
// The second half is the part that would have been silently wrong: the entry has to say `ssh-rsa`,
// because that is the *key* type OpenSSH matches on, while the negotiated signature name is
// rsa-sha2-256. A line written under the signature name is looked up by nobody — the same invisible
// failure as keying an entry on the wrong hostname.
func TestAnRSAOnlyHostIsScannedAndWrittenAsSshRsa(t *testing.T) {
	srv := startSSHWithRSAOnly(t)

	res, err := srv.scanner().Scan(t.Context(), []string{"edge-01"})
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res[0].Err != "" {
		t.Fatalf("an RSA-only host reported as unreachable: %s", res[0].Err)
	}
	if len(res[0].Keys) != 1 {
		t.Fatalf("got %d keys, want exactly one: the same RSA key answers to several signature "+
			"algorithms and must not be recorded more than once", len(res[0].Keys))
	}
	key := res[0].Keys[0]
	if key.Algorithm != ssh.KeyAlgoRSA {
		t.Errorf("algorithm = %q, want %q — the key type, not the signature algorithm",
			key.Algorithm, ssh.KeyAlgoRSA)
	}
	if !strings.Contains(key.Line, " "+ssh.KeyAlgoRSA+" ") {
		t.Errorf("the entry does not carry ssh-rsa as its type, so ssh would never match it: %q", key.Line)
	}
	// And the line has to survive the matcher, which is what the coverage check runs on.
	if err := model.KnownHostsProblem([]byte(key.Line + "\n")); err != nil {
		t.Errorf("the scanned RSA line is not a valid known_hosts entry: %v", err)
	}
}

func TestParseTargetsTakesWhateverWasPasted(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"one per line", "10.42.7.11\n10.42.7.12\n", "10.42.7.11 10.42.7.12"},
		{"a comma list", "10.42.7.11, 10.42.7.12", "10.42.7.11 10.42.7.12"},
		{"an ssh-keyscan command line", "edge-01 edge-02", "edge-01 edge-02"},
		{"duplicates dropped", "edge-01\nedge-01", "edge-01"},
		{"CRLF from a textarea", "edge-01\r\nedge-02\r\n", "edge-01 edge-02"},
		// Pasted straight out of an inventory. The value is what ssh looks up, so it is the value
		// that gets scanned — pasting the whole line is the natural thing to do and produced an
		// unresolvable "edge-01" plus a junk "ansible_host=10.42.7.11" before this.
		{"an inventory line", "edge-01 ansible_host=10.42.7.11", "edge-01 10.42.7.11"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(ParseTargets(tc.in), " "); got != tc.want {
				t.Errorf("ParseTargets(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------

type testServer struct {
	addr         string
	hostKey      ssh.Signer
	authAttempts atomic.Int32
}

// scanner returns a Scanner whose every dial reaches this server, whatever host it was asked for.
func (s *testServer) scanner() Scanner {
	return Scanner{
		Timeout: 5 * time.Second,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return net.Dial("tcp", s.addr)
		},
	}
}

// startSSH runs an sshd that offers an ed25519 host key and counts authentication attempts.
func startSSH(t *testing.T) *testServer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate a host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("sign with the host key: %v", err)
	}
	return startSSHWith(t, signer)
}

// startSSHWithRSAOnly is the modern-appliance case: one RSA host key and nothing else.
//
// 2048 bits rather than 3072, purely because this runs on every `go test` and key generation is the
// slowest thing in the package. The size has no bearing on what is under test — which name the entry
// carries, and that one key is recorded once.
func startSSHWithRSAOnly(t *testing.T) *testServer {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate an RSA host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("sign with the RSA host key: %v", err)
	}
	return startSSHWith(t, signer)
}

func startSSHWith(t *testing.T, signer ssh.Signer) *testServer {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })

	srv := &testServer{addr: ln.Addr().String(), hostKey: signer}
	cfg := &ssh.ServerConfig{
		NoClientAuth: false,
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
			srv.authAttempts.Add(1)
			return nil, errRefused{}
		},
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			srv.authAttempts.Add(1)
			return nil, errRefused{}
		},
	}
	cfg.AddHostKey(signer)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return // the listener was closed by Cleanup
			}
			go func() {
				defer conn.Close()
				// The handshake is expected to fail: the client walks away as soon as it has the
				// host key. Everything under test has already crossed the wire by then.
				sc, chans, reqs, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					ch.Reject(ssh.Prohibited, "keyscan test server")
				}
				sc.Close()
			}()
		}
	}()
	return srv
}

// errRefused stands in for a connection refusal, and its text is what firstFailure keys on.
type errRefused struct{}

func (errRefused) Error() string { return "connection refused" }

func firstField(s string) string {
	if i := strings.IndexByte(s, ' '); i > 0 {
		return s[:i]
	}
	return s
}

// TestAnUnreachableHostCostsOneTimeoutAndNotFive.
//
// Every algorithm was tried against every host, so an unreachable one cost five full timeouts. A
// pasted subnet of 64 firewalled addresses held one request for about twenty-seven minutes, with the
// button disabled and no result — htmx and any proxy in front had given up long before. A host that
// refuses a connection will refuse the next four; only a *dial* failure says that, which is why the
// break is on the error's origin rather than on its kind.
func TestAnUnreachableHostCostsOneTimeoutAndNotFive(t *testing.T) {
	var dials atomic.Int32
	s := Scanner{
		Timeout: time.Second,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials.Add(1)
			return nil, &net.OpError{Op: "dial", Err: errRefused{}}
		},
	}

	res, err := s.Scan(t.Context(), []string{"dead-1", "dead-2"})
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(res) != 2 || res[0].Err == "" {
		t.Fatalf("results = %+v, want one failure per host", res)
	}
	if n := dials.Load(); n != 2 {
		t.Errorf("dialled %d times for two unreachable hosts, want 2 — one per host, not one per "+
			"algorithm", n)
	}
}

// TestAScanIsBoundedAsAWholeAndSaysWhichHostsItMissed.
//
// Per-connection timeouts bound nothing in aggregate. Hosts past the deadline are reported rather
// than dropped: a scan that silently returned fewer results than it was asked for would produce a
// known_hosts missing entries nobody knows are missing, which is this feature's own failure mode.
func TestAScanIsBoundedAsAWholeAndSaysWhichHostsItMissed(t *testing.T) {
	s := Scanner{
		Timeout: time.Second,
		Budget:  50 * time.Millisecond,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			time.Sleep(30 * time.Millisecond)
			return nil, &net.OpError{Op: "dial", Err: errRefused{}}
		},
	}

	hosts := []string{"h1", "h2", "h3", "h4", "h5"}
	res, err := s.Scan(t.Context(), hosts)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(res) != len(hosts) {
		t.Fatalf("got %d results for %d hosts — a host that was not reached still needs a row",
			len(res), len(hosts))
	}
	var timedOut int
	for _, r := range res {
		if strings.Contains(r.Err, "ran out of time") {
			timedOut++
		}
	}
	if timedOut == 0 {
		t.Error("nothing reported running out of time, so the budget did not apply")
	}
	for _, r := range res {
		if r.Err == "" {
			t.Errorf("%s reported neither a key nor a reason", r.Host)
		}
	}
}
