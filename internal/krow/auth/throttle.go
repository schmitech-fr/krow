package auth

import (
	"strings"
	"sync"
	"time"
)

// Throttle blunts credential stuffing and, just as importantly, protects the server from its own
// hash function.
//
// Two problems, one mechanism. The obvious one is guessing: without a limit, an attacker tries
// passwords as fast as the network allows. The less obvious one is that a deliberately expensive
// KDF turns unauthenticated login into an amplifier — 600 000 PBKDF2 iterations is a few hundred
// milliseconds of CPU that anyone can spend for the cost of one HTTP request, so a handful of
// concurrent attackers can saturate the process without guessing anything. That is the reason
// the throttle counts attempts *before* hashing and refuses early.
//
// In memory and not in SQLite, and this is the one place that choice needs defending. Persisting
// it would be state on the authentication path that survives a restart — and the product's rule
// forbids persisted state on the critical path of a *job*, not of a login, so the rule is not
// the reason. The reason is that a restart resetting the counter is an acceptable weakening (an
// attacker cannot cause the restart) while a write to SQLite on every failed login is a write
// amplifier an attacker *can* cause. With replicas pinned to 1 there is no second process whose
// counter would disagree.
type Throttle struct {
	// Max is how many failures a key may accumulate inside Window before it is refused.
	Max int
	// Window is both the counting window and the lockout: after Max failures, the key is
	// refused until Window has passed since the last one. A failed attempt during a lockout
	// extends it, so a script that keeps hammering keeps itself locked out.
	Window time.Duration

	// now is injectable so the tests do not sleep.
	now func() time.Time

	mu      sync.Mutex
	entries map[string]*entry
}

type entry struct {
	failures int
	last     time.Time
}

// NewThrottle returns a throttle with the defaults: five failures per fifteen minutes.
//
// Five rather than three because an operator mistyping a long passphrase twice and then getting
// it right is normal, and a limit that fires on ordinary human error gets disabled. Fifteen
// minutes rather than an hour for the same reason: the lockout has to be survivable by the
// person it was not aimed at.
func NewThrottle() *Throttle {
	return &Throttle{
		Max: 5, Window: 15 * time.Minute,
		now:     time.Now,
		entries: map[string]*entry{},
	}
}

// Allowed reports whether an attempt for key may proceed, and how long until it may if not.
//
// Called before any hashing happens. The key is chosen by the caller; see ThrottleKey for why
// it is both the username and the client address rather than either alone.
func (t *Throttle) Allowed(key string) (bool, time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.entries[key]
	if e == nil {
		return true, 0
	}
	now := t.clock()
	// Expired: the window has passed since the last failure, so the count is stale.
	if now.Sub(e.last) >= t.Window {
		delete(t.entries, key)
		return true, 0
	}
	if e.failures >= t.Max {
		return false, t.Window - now.Sub(e.last)
	}
	return true, 0
}

// Failed records a failed attempt.
func (t *Throttle) Failed(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock()
	e := t.entries[key]
	if e == nil || now.Sub(e.last) >= t.Window {
		t.entries[key] = &entry{failures: 1, last: now}
		return
	}
	e.failures++
	e.last = now
}

// Succeeded clears the counter for key.
//
// Only on success, so a correct password ends the lockout for that account immediately — the
// legitimate user is not punished for someone else's guessing, provided they know the password.
func (t *Throttle) Succeeded(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, key)
}

// Sweep drops expired entries.
//
// Called from the same place sessions are swept. Without it the map is an unbounded allocation
// driven by attacker-chosen usernames — small per entry, but the whole point of a throttle is to
// not hand over a resource for free.
func (t *Throttle) Sweep() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock()
	var dropped int
	for k, e := range t.entries {
		if now.Sub(e.last) >= t.Window {
			delete(t.entries, k)
			dropped++
		}
	}
	return dropped
}

func (t *Throttle) clock() time.Time {
	if t.now == nil {
		return time.Now()
	}
	return t.now()
}

// ThrottleKey combines the account being targeted and where the attempt came from.
//
// Both, and not either alone, because each on its own has a failure mode:
//
//   - username only: anyone can lock out a known account by failing five times, which is a
//     denial of service delivered through the security control.
//   - address only: an attacker behind a large NAT is throttled together with every innocent
//     user sharing that address, and an attacker with many addresses is not throttled at all.
//
// Keying on the pair means guessing one account from one place is limited, while neither a
// shared address nor a targeted username can lock anyone else out. It does not stop a
// distributed attack against one account — nothing at this layer does — which is what the
// iteration count and password policy are for.
func ThrottleKey(username, remoteAddr string) string {
	return strings.ToLower(username) + "\x00" + remoteAddr
}
