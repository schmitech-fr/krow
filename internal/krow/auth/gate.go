package auth

// Gate bounds how much password hashing can happen at once.
//
// The throttle is not enough on its own, and SEC-9 is why. A throttle keyed on anything — a
// username, an address, a pair — can only limit attempts *per key*, and an attacker chooses the
// keys: a million usernames is a million counters, none of which reaches its limit. Meanwhile every
// attempt costs 600 000 PBKDF2 iterations of server CPU, on a deployment pinned to one replica.
//
// So there are two limiters and they answer different questions:
//
//	Throttle  "has this account been guessed at too often from there?"   — stops guessing
//	Gate      "how many passwords are being hashed right now?"           — bounds total CPU
//
// The second cannot be keyed, because being unkeyed is the whole point. It is a counting semaphore
// and nothing more: acquire before hashing, release after, refuse immediately when full. Refusing
// costs nothing, which is what makes it a defence rather than a queue — a queue would hold the
// attacker's connections open and convert a CPU problem into a memory one.
type Gate struct {
	slots chan struct{}
}

// DefaultVerifyConcurrency is how many passwords may be hashed simultaneously.
//
// Four rather than one, and rather than GOMAXPROCS. One would serialise a team arriving at 09:00
// behind each other's logins; GOMAXPROCS would let an attacker consume every core and leave nothing
// for the archiving watcher or the UI. Four is enough that concurrent human logins never queue
// noticeably, and few enough that the process keeps most of its CPU for the work it exists to do.
//
// The chart's default limit is 500m CPU, so four concurrent 600k-iteration hashes are already
// throttled by the cgroup before they are throttled by this — which is fine: this bounds the
// *goroutines* and the cgroup bounds the silicon. What matters is that neither is unbounded.
const DefaultVerifyConcurrency = 4

// NewGate returns a gate with n slots. n <= 0 uses DefaultVerifyConcurrency.
func NewGate(n int) *Gate {
	if n <= 0 {
		n = DefaultVerifyConcurrency
	}
	return &Gate{slots: make(chan struct{}, n)}
}

// Enter takes a slot without waiting, and reports whether it got one.
//
// Non-blocking on purpose. Waiting for a slot would make the caller hold a connection and a
// goroutine for as long as an attacker keeps the gate full — trading bounded CPU for unbounded
// memory, which is not a trade. A caller that cannot enter answers 503 immediately and the client
// may retry.
func (g *Gate) Enter() bool {
	select {
	case g.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

// Leave returns a slot. Always paired with a successful Enter, and always deferred at the call
// site: a slot leaked once is a slot leaked for the life of the process.
func (g *Gate) Leave() {
	select {
	case <-g.slots:
	default:
		// Unreachable if Enter/Leave are paired. Silent rather than a panic, because taking the
		// process down over an accounting slip in a rate limiter would be a worse outcome than
		// running with one slot fewer.
	}
}

// InUse reports how many slots are held, for /debug/info.
func (g *Gate) InUse() int { return len(g.slots) }

// Capacity is the number of slots.
func (g *Gate) Capacity() int { return cap(g.slots) }
