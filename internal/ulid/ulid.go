// Package ulid generates ULIDs: 48-bit millisecond timestamp + 80 bits of
// randomness, Crockford base32, 26 characters, lexicographically sortable.
//
// Forty lines rather than a dependency. The property that earns them is
// k-sortability: execution IDs sort by creation time, so an ID is a valid cursor
// tiebreaker and the archive's primary key clusters the way it is read.
package ulid

import (
	"crypto/rand"
	"crypto/sha256"
	"sync"
	"time"
)

// crockford is base32 without I, L, O and U, so an ID cannot be misread aloud or
// accidentally spell something.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// New returns a ULID for t. It panics only if the system CSPRNG fails, which is not
// a condition any caller can meaningfully handle.
//
// Two IDs made in the same millisecond by this process sort in the order they were made: the
// second is the first plus one, as the ULID spec's monotonic mode does. With 80 fresh random bits
// each, their order was a coin toss, and a list read by id — the Activity Stream, the archive's
// cursor — could show a launch after the delete that followed it.
func New(t time.Time) string {
	var b [16]byte
	ms := uint64(t.UTC().UnixMilli())
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)

	mu.Lock()
	defer mu.Unlock()
	if [6]byte(b[:6]) == [6]byte(last[:6]) && increment(&last) {
		return encode(last)
	}
	if _, err := rand.Read(b[6:]); err != nil {
		panic("ulid: crypto/rand failed: " + err.Error())
	}
	last = b
	return encode(b)
}

var (
	mu   sync.Mutex
	last [16]byte // the last ID New returned
)

// increment adds one to the random half of b. False when it is all ones, which 80 random bits
// reach with negligible probability: New then draws a fresh one, unordered but still unique.
func increment(b *[16]byte) bool {
	for i := 15; i >= 6; i-- {
		b[i]++
		if b[i] != 0 {
			return true
		}
	}
	return false
}

// Derive returns a ULID for t whose random half is a function of seed rather than of chance.
//
// It exists for observers rather than for creators. The archiving watcher is told about the same
// terminated pod more than once — an informer resync, a restart, a second replica — and every
// delivery has to produce the *same* row, because the archive upserts on the pod UID and the
// row's own id is what its parameters and its URL hang off. A fresh random id per delivery would
// make the identity of a run depend on which delivery arrived last.
//
// The timestamp half is unchanged, so the result is still k-sortable and still valid as a
// cursor: two runs of different pods order by when they happened, and the archive's primary key
// still clusters the way it is read. Only the 80 bits that were random become deterministic.
//
// Not a security property and not a hash anybody should rely on for uniqueness across seeds: it
// is 80 bits of SHA-256 over the seed, which makes an accidental collision between two distinct
// pods in the same millisecond negligible, and a deliberate one uninteresting — a caller who can
// choose pod UIDs can already write whatever they like.
func Derive(t time.Time, seed string) string {
	var b [16]byte
	ms := uint64(t.UTC().UnixMilli())
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	sum := sha256.Sum256([]byte(seed))
	copy(b[6:], sum[:10])
	return encode(b)
}

// encode renders the 128-bit value as 26 base32 characters, most significant first.
func encode(b [16]byte) string {
	out := make([]byte, 26)
	// 26 * 5 = 130 bits, so the first character carries only the top 2 bits.
	var acc uint16
	bits := 0
	pos := 25
	for i := 15; i >= 0; i-- {
		acc |= uint16(b[i]) << bits
		bits += 8
		for bits >= 5 {
			out[pos] = crockford[acc&0x1f]
			pos--
			acc >>= 5
			bits -= 5
		}
	}
	for pos >= 0 {
		out[pos] = crockford[acc&0x1f]
		pos--
		acc >>= 5
	}
	return string(out)
}
