package ui

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"krow/internal/krow/auth"
)

// Audit finding SEC-9: the login throttle keyed on `X-Forwarded-For`, so one attacker-chosen header
// per request defeated the lockout — unlimited password guessing, and unlimited unauthenticated
// PBKDF2 against a single-replica deployment.
//
// The fix is two functions whose names cannot be confused, plus a second limiter that cannot be
// keyed at all. These tests pin both, and the first one fails against the old code.

// TestTheThrottleKeyIgnoresAnUntrustedForwardedHeader is the regression test.
//
// With no trusted proxies configured, the throttle key must depend on the peer address only. If a
// client can change it, the lockout is decoration.
func TestTheThrottleKeyIgnoresAnUntrustedForwardedHeader(t *testing.T) {
	s := &Server{}

	first := httptest.NewRequest(http.MethodPost, "/login", nil)
	first.RemoteAddr = "203.0.113.9:44321"
	first.Header.Set("X-Forwarded-For", "10.0.0.1")

	second := httptest.NewRequest(http.MethodPost, "/login", nil)
	second.RemoteAddr = "203.0.113.9:44322"
	second.Header.Set("X-Forwarded-For", "10.0.0.2")

	if got := s.throttleIP(first); got != "203.0.113.9" {
		t.Errorf("throttleIP = %q, want the peer address. A value the client supplies cannot key a "+
			"rate limiter: one header per request would defeat the lockout entirely.", got)
	}
	if s.throttleIP(first) != s.throttleIP(second) {
		t.Error("two requests from the same peer produced different throttle keys because the " +
			"forwarded header differed. That is the SEC-9 bypass: the counter never reaches its " +
			"limit and unauthenticated PBKDF2 becomes unbounded.")
	}
	// A header with no peer port must still not win.
	third := httptest.NewRequest(http.MethodPost, "/login", nil)
	third.RemoteAddr = "203.0.113.9"
	third.Header.Set("X-Forwarded-For", "evil")
	if got := s.throttleIP(third); got != "203.0.113.9" {
		t.Errorf("throttleIP = %q for a peer with no port, want the address as given", got)
	}
}

// TestAForwardedHeaderIsBelievedOnlyFromATrustedPeer.
//
// Trusted proxies are supported rather than always ignoring the header, and the reason is not
// convenience: behind an Ingress every request arrives from the controller, so keying on the peer
// would put every user in one bucket — and an attacker guessing one account would lock out its real
// holder. That is a denial of service delivered through the security control.
func TestAForwardedHeaderIsBelievedOnlyFromATrustedPeer(t *testing.T) {
	_, ingress, err := net.ParseCIDR("10.244.0.0/16")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	s := &Server{Auth: AuthConfig{TrustedProxies: []*net.IPNet{ingress}}}

	// From the trusted network: the header is believed.
	trusted := httptest.NewRequest(http.MethodPost, "/login", nil)
	trusted.RemoteAddr = "10.244.0.7:5000"
	trusted.Header.Set("X-Forwarded-For", "198.51.100.5")
	if got := s.throttleIP(trusted); got != "198.51.100.5" {
		t.Errorf("throttleIP from a trusted proxy = %q, want the forwarded client", got)
	}

	// From anywhere else: ignored, even though the header is identical.
	untrusted := httptest.NewRequest(http.MethodPost, "/login", nil)
	untrusted.RemoteAddr = "203.0.113.9:5000"
	untrusted.Header.Set("X-Forwarded-For", "198.51.100.5")
	if got := s.throttleIP(untrusted); got != "203.0.113.9" {
		t.Errorf("throttleIP from an untrusted peer = %q, want its own address — otherwise the "+
			"trusted-proxy feature is itself the bypass", got)
	}

	// A chain from a trusted proxy: the *last* hop is the one the proxy observed. The earlier
	// entries travelled through untrusted hops and are client-supplied.
	chained := httptest.NewRequest(http.MethodPost, "/login", nil)
	chained.RemoteAddr = "10.244.0.7:5000"
	chained.Header.Set("X-Forwarded-For", "1.2.3.4, 198.51.100.5")
	if got := s.throttleIP(chained); got != "198.51.100.5" {
		t.Errorf("throttleIP for a chain = %q, want the last hop (%q). Taking the first would let a "+
			"client prepend anything it liked.", got, "198.51.100.5")
	}

	// Garbage from a trusted proxy falls back to the peer rather than becoming a key of its own.
	junk := httptest.NewRequest(http.MethodPost, "/login", nil)
	junk.RemoteAddr = "10.244.0.7:5000"
	junk.Header.Set("X-Forwarded-For", "not-an-address")
	if got := s.throttleIP(junk); got != "10.244.0.7" {
		t.Errorf("throttleIP for an unparseable forwarded value = %q, want the peer", got)
	}
}

// TestTheAuditLineRecordsBothAddressesWithoutConfusingThem.
//
// The audit line is allowed to carry what the client claimed — that is useful — as long as it is
// labelled and bounded. The bound matters: an unbounded attacker-controlled header in a log line is
// a log-flooding vector rather than a record.
func TestTheAuditLineRecordsBothAddressesWithoutConfusingThem(t *testing.T) {
	s := &Server{}
	r := httptest.NewRequest(http.MethodPost, "/login", nil)
	r.RemoteAddr = "203.0.113.9:44321"
	r.Header.Set("X-Forwarded-For", "10.0.0.1")

	got := s.reportedIP(r)
	if got == "10.0.0.1" {
		t.Error("reportedIP returned only the claimed address; the observed peer must be there too")
	}
	for _, want := range []string{"203.0.113.9", "claims", "10.0.0.1"} {
		if !contains([]string{got}, want) && !containsSub(got, want) {
			t.Errorf("reportedIP = %q, want it to contain %q", got, want)
		}
	}

	long := httptest.NewRequest(http.MethodPost, "/login", nil)
	long.RemoteAddr = "203.0.113.9:1"
	long.Header.Set("X-Forwarded-For", stringOfLength(4000))
	if n := len(s.reportedIP(long)); n > 200 {
		t.Errorf("reportedIP is %d characters for a 4000-character header; an unbounded "+
			"attacker-controlled value in a log line is a flooding vector", n)
	}
}

// TestTheGateBoundsHashingAndNeverQueues is the second limiter.
//
// A keyed throttle cannot bound total CPU, because the attacker picks the keys: a million usernames
// is a million counters, none of which reaches its limit, and each attempt still costs 600 000
// PBKDF2 iterations. The gate is unkeyed for exactly that reason.
func TestTheGateBoundsHashingAndNeverQueues(t *testing.T) {
	g := auth.NewGate(2)
	first, second := g.Enter(), g.Enter()
	if !first || !second {
		t.Fatal("could not take the two available slots")
	}
	if g.Enter() {
		t.Error("a third caller took a slot from a gate of two; the bound is not a bound")
	}
	if g.InUse() != 2 || g.Capacity() != 2 {
		t.Errorf("InUse/Capacity = %d/%d, want 2/2", g.InUse(), g.Capacity())
	}
	// Refusal must be immediate. A gate that waited would hold a connection and a goroutine for as
	// long as an attacker kept it full, trading bounded CPU for unbounded memory.
	//
	// Timed rather than checked with a `default` branch: select/default takes the default whenever
	// the goroutine has simply not been scheduled yet, so the first version of this test reported a
	// block that had not happened. A real deadline is the only way to tell "refused" from "not yet".
	done := make(chan bool, 1)
	go func() { done <- g.Enter() }()
	select {
	case got := <-done:
		if got {
			t.Error("Enter succeeded on a full gate")
		}
	case <-time.After(2 * time.Second):
		t.Error("Enter blocked on a full gate; it must refuse rather than queue")
	}

	g.Leave()
	if !g.Enter() {
		t.Error("a slot was not returned by Leave")
	}
	// An unmatched Leave must not panic or manufacture capacity: taking the process down over an
	// accounting slip in a rate limiter would be worse than running with one slot fewer.
	fresh := auth.NewGate(1)
	fresh.Leave()
	if fresh.InUse() != 0 {
		t.Errorf("InUse = %d after an unmatched Leave, want 0", fresh.InUse())
	}
	if !fresh.Enter() {
		t.Error("an unmatched Leave destroyed the gate's capacity")
	}

	// Zero and negative sizes fall back to the default rather than producing a gate that refuses
	// everything — which would be an outage dressed as a security control.
	for _, n := range []int{0, -1} {
		if got := auth.NewGate(n).Capacity(); got != auth.DefaultVerifyConcurrency {
			t.Errorf("NewGate(%d).Capacity() = %d, want the default %d",
				n, got, auth.DefaultVerifyConcurrency)
		}
	}
}

func containsSub(haystack, needle string) bool {
	return len(needle) == 0 || (len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0)
}

func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}

func stringOfLength(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = 'x'
	}
	return string(b)
}
