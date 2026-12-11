package auth

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// Tests for the package with no tests, which was also the package where a bug is worst.
//
// Everything here is the authentication boundary: a mistake in VerifyPassword is an authentication
// bypass, a mistake in the throttle is unlimited guessing, and a mistake in SameToken is a CSRF check
// that passes on any input. All three fail *silently* — the product carries on working, more permissive
// than anyone intended — which is why this file exists rather than a coverage number.
//
// The tests are deliberately about the properties rather than the algorithm. Whether the verifier is
// pbkdf2 with 600 000 iterations is a decision recorded in password.go; what must not change is that a
// wrong password is refused, a tampered verifier is refused, and the comparison is not a string equality
// somebody can time.

func TestAPasswordVerifiesAndAWrongOneDoesNot(t *testing.T) {
	const plain = "correct horse battery staple"
	encoded, err := HashPassword(plain)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if encoded == plain || strings.Contains(encoded, plain) {
		t.Fatal("the encoded verifier contains the password")
	}
	if !VerifyPassword(encoded, plain) {
		t.Error("the correct password was refused")
	}
	for _, wrong := range []string{
		"correct horse battery stapl",
		"correct horse battery staple ",
		"Correct horse battery staple",
		"",
	} {
		if VerifyPassword(encoded, wrong) {
			t.Errorf("%q was accepted", wrong)
		}
	}
}

// TestTheSamePasswordHashesDifferentlyEveryTime: the salt. Two accounts with the same password must not
// have the same verifier, or the database tells an attacker which accounts to attack once.
func TestTheSamePasswordHashesDifferentlyEveryTime(t *testing.T) {
	a, err := HashPassword("same")
	if err != nil {
		t.Fatal(err)
	}
	b, err := HashPassword("same")
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Error("two hashes of one password are identical; the salt is not random")
	}
	// And both still verify, which is what proves the salt travels with the digest rather than being
	// held somewhere else.
	if !VerifyPassword(a, "same") || !VerifyPassword(b, "same") {
		t.Error("a salted verifier did not verify")
	}
}

// TestAMalformedVerifierIsRefusedRatherThanTrusted.
//
// The dangerous failure is not an error — it is a parse that gives up and returns true. Every input here
// is something a corrupted or hand-edited row could contain, and every one must refuse.
func TestAMalformedVerifierIsRefusedRatherThanTrusted(t *testing.T) {
	for name, encoded := range map[string]string{
		"empty":            "",
		"not the format":   "hunter2",
		"missing fields":   "pbkdf2-sha256$600000",
		"iterations zero":  "pbkdf2-sha256$0$c2FsdA$ZGlnZXN0",
		"iterations text":  "pbkdf2-sha256$many$c2FsdA$ZGlnZXN0",
		"salt not base64":  "pbkdf2-sha256$600000$!!!!$ZGlnZXN0",
		"empty digest":     "pbkdf2-sha256$600000$c2FsdA$",
		"unknown algo":     "md5$600000$c2FsdA$ZGlnZXN0",
		"only separators":  "$$$",
		"truncated digest": "pbkdf2-sha256$600000$c2FsdA$AA",
	} {
		if VerifyPassword(encoded, "anything") {
			t.Errorf("%s: a malformed verifier accepted a password", name)
		}
		// And with an empty password too, which is what an unauthenticated form submits.
		if VerifyPassword(encoded, "") {
			t.Errorf("%s: a malformed verifier accepted an empty password", name)
		}
	}
}

// TestNeedsRehashSeesAWeakerVerifier. The cost floor moves upward over time; an account hashed at an
// older cost must be re-hashed at the next successful sign-in rather than left as it was.
func TestNeedsRehashSeesAWeakerVerifier(t *testing.T) {
	current, err := HashPassword("x")
	if err != nil {
		t.Fatal(err)
	}
	if NeedsRehash(current) {
		t.Error("a verifier just written at the current cost wants rehashing")
	}
	// A verifier at a plainly lower cost. Built by hand rather than by lowering a constant, so the
	// test does not depend on being able to reach into the package's configuration.
	if !NeedsRehash("pbkdf2-sha256$1000$c2FsdA$ZGlnZXN0") {
		t.Error("a verifier at 1000 iterations does not want rehashing")
	}
	// A verifier that cannot be parsed is not "fine": it must be replaced.
	if !NeedsRehash("garbage") {
		t.Error("an unparseable verifier does not want rehashing, so it would be kept for ever")
	}
}

// TestDummyVerifyCostsSomething is the timing oracle for account existence.
//
// Signing in as a username that does not exist must take about as long as signing in as one that does,
// or the response time enumerates accounts. DummyVerify is what the sign-in path calls in that case, so
// it has to actually do the work rather than return immediately.
func TestDummyVerifyCostsSomething(t *testing.T) {
	start := time.Now()
	DummyVerify("anything")
	elapsed := time.Since(start)

	// A deliberately loose floor: the point is that it is not a no-op, not that it hits a particular
	// duration on a particular machine. A real derivation at the configured cost is milliseconds; a
	// return statement is nanoseconds.
	if elapsed < time.Millisecond {
		t.Errorf("DummyVerify took %v, which is too fast to be deriving anything — an unknown "+
			"username would answer measurably sooner than a known one", elapsed)
	}
}

// TestTokensAreUnguessableAndComparedWithoutLeakingLength.
//
// SameToken guards CSRF and session lookup, and it is compared against a value an attacker submits and
// can vary — the textbook shape of a timing oracle. The property asserted here is behavioural: equal
// tokens match, and every kind of near-miss does not.
func TestTokensAreUnguessableAndComparedWithoutLeakingLength(t *testing.T) {
	a, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("two fresh tokens are identical")
	}
	if len(a) < 32 {
		t.Errorf("a token is %d characters, which is short enough to be worth guessing", len(a))
	}
	if !SameToken(a, a) {
		t.Error("a token did not match itself")
	}
	for name, other := range map[string]string{
		"different token": b,
		"empty":           "",
		"prefix":          a[:len(a)-1],
		"one more char":   a + "0",
		"case flipped":    strings.ToUpper(a),
	} {
		if SameToken(a, other) {
			t.Errorf("%s matched", name)
		}
	}
	// Two empty tokens must not match either: an absent session token compared against an absent
	// submitted one is exactly the case a CSRF check must refuse rather than wave through.
	if SameToken("", "") {
		t.Error("two empty tokens matched, which would pass a CSRF check on a request carrying none")
	}
}

// TestHashTokenIsStableAndDoesNotReturnTheToken. Sessions are stored as a hash, so the database cannot
// be replayed as a set of cookies.
func TestHashTokenIsStableAndDoesNotReturnTheToken(t *testing.T) {
	tok, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	h := HashToken(tok)
	if h == tok {
		t.Fatal("HashToken returned the token")
	}
	if strings.Contains(h, tok) {
		t.Fatal("the hash contains the token")
	}
	if HashToken(tok) != h {
		t.Error("HashToken is not stable, so a stored session could never be found again")
	}
	if HashToken(tok+"x") == h {
		t.Error("two different tokens hash the same")
	}
}

// TestTheThrottleStopsGuessingAndIsKeyedOnThePair.
//
// Keyed on username *and* address: keyed on the username alone, one attacker locks everybody out of
// their own accounts; keyed on the address alone, a NAT gateway locks out an office.
func TestTheThrottleStopsGuessingAndIsKeyedOnThePair(t *testing.T) {
	th := NewThrottle()
	key := ThrottleKey("admin", "10.0.0.1:5000")
	other := ThrottleKey("admin", "10.0.0.2:5000")

	if ok, _ := th.Allowed(key); !ok {
		t.Fatal("a fresh key was not allowed")
	}
	// Enough failures to trip it. The exact threshold is a decision in throttle.go; what matters here
	// is that it *does* trip and that the caller is told how long to wait.
	var tripped bool
	for range 50 {
		th.Failed(key)
		if ok, wait := th.Allowed(key); !ok {
			tripped = true
			if wait <= 0 {
				t.Error("blocked with no retry-after; the screen has nothing to tell the user")
			}
			break
		}
	}
	if !tripped {
		t.Fatal("fifty failures did not trip the throttle")
	}

	// Another address for the same username is unaffected, and that is the half that keeps this from
	// being a denial-of-service tool against a known username.
	if ok, _ := th.Allowed(other); !ok {
		t.Error("failures from one address blocked another; one attacker could lock out every user")
	}
}

// TestASuccessClearsTheThrottle: somebody who mistyped twice and then got it right must not stay
// throttled, or a correct password produces a refusal.
func TestASuccessClearsTheThrottle(t *testing.T) {
	th := NewThrottle()
	key := ThrottleKey("user", "10.0.0.1:5000")
	th.Failed(key)
	th.Failed(key)
	th.Succeeded(key)
	if ok, _ := th.Allowed(key); !ok {
		t.Error("a successful sign-in left the throttle engaged")
	}
}

// TestTheGateBoundsConcurrencyAndRefusesRatherThanQueues.
//
// The gate is unkeyed on purpose: a keyed throttle cannot bound total hashing CPU, because the attacker
// chooses the keys. And it refuses rather than queues — queueing would trade bounded CPU for unbounded
// memory, which is the same denial of service wearing a different hat.
func TestTheGateBoundsConcurrencyAndRefusesRatherThanQueues(t *testing.T) {
	g := NewGate(2)
	if g.Capacity() != 2 {
		t.Fatalf("capacity = %d", g.Capacity())
	}
	// Two calls, both made before either is judged. `!g.Enter() || !g.Enter()` relies on || not
	// short-circuiting past the second slot, which is true and is not something to depend on.
	first, second := g.Enter(), g.Enter()
	if !first || !second {
		t.Fatal("could not fill a gate of two")
	}
	if g.Enter() {
		t.Error("a full gate admitted a third caller; the CPU bound is the whole point")
	}
	if g.InUse() != 2 {
		t.Errorf("in use = %d, want 2", g.InUse())
	}
	g.Leave()
	if !g.Enter() {
		t.Error("a slot freed by Leave was not reusable")
	}

	// Concurrent use must never exceed the capacity. Run more callers than slots and record the peak.
	g2 := NewGate(3)
	var mu sync.Mutex
	inside, peak := 0, 0
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if !g2.Enter() {
				return
			}
			mu.Lock()
			inside++
			if inside > peak {
				peak = inside
			}
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			inside--
			mu.Unlock()
			g2.Leave()
		})
	}
	wg.Wait()
	if peak > 3 {
		t.Errorf("peak concurrency was %d with a capacity of 3", peak)
	}
	if peak == 0 {
		t.Error("nothing ever entered the gate, so the bound above proves nothing")
	}
}

// TestValidatePasswordRefusesWhatItSays: the rule the account form reports has to be the rule enforced,
// or somebody is told a password is acceptable and then refused.
func TestValidatePasswordRefusesWhatItSays(t *testing.T) {
	if err := ValidatePassword(""); err == nil {
		t.Error("an empty password was accepted")
	}
	if err := ValidatePassword("short"); err == nil {
		t.Error("a five-character password was accepted")
	}
	long := strings.Repeat("a", 12)
	if err := ValidatePassword(long); err != nil {
		t.Errorf("a twelve-character password was refused: %v", err)
	}
	// A very long one must not be refused for being long: length is the thing that defeats guessing,
	// so a cap would be an upper bound on strength. pbkdf2 has no input limit to work around.
	if err := ValidatePassword(strings.Repeat("x", 400)); err != nil {
		t.Errorf("a 400-character password was refused: %v — length is what makes a password strong", err)
	}
}
