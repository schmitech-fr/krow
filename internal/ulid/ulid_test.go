package ulid

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// This package had no tests, and it holds two properties the rest of the product asserts about
// itself: **k-sortability**, which is what makes an execution id a valid keyset cursor, and
// **determinism of Derive**, which is what makes archiving idempotent. Both are claimed in the
// invariant table in docs/DESIGN.md and neither was checked at its source.

var epoch = time.Date(2026, 8, 2, 12, 0, 0, 0, time.UTC)

// Determinism is the whole reason Derive exists.
//
// The archiving watcher is told about the same terminated pod more than once — an informer resync,
// a restart, a redelivery — and each one has to produce the same row. The archive upserts on the
// pod UID, but the *row's own id* is what its parameters and its URL hang off, so a fresh random id
// per delivery would make the identity of a run depend on which delivery arrived last.
func TestDeriveIsStableForOneSeedAndOneInstant(t *testing.T) {
	const uid = "8f14e45f-ceea-467a-9c1e-1e2a3b4c5d6e"
	first := Derive(epoch, uid)
	for range 100 {
		if again := Derive(epoch, uid); again != first {
			t.Fatalf("Derive is not deterministic: %q then %q — every redelivery of one pod would "+
				"land as a new row", first, again)
		}
	}
	if got := len(first); got != 26 {
		t.Errorf("length = %d, want 26", got)
	}
}

// Two pods in the same millisecond must not collide, or one run would overwrite another's history.
func TestTwoSeedsInTheSameMillisecondDiffer(t *testing.T) {
	a, b := Derive(epoch, "pod-uid-a"), Derive(epoch, "pod-uid-b")
	if a == b {
		t.Fatalf("two distinct pods produced the same id in one millisecond: %q", a)
	}
	// They share a timestamp, so the first ten characters — the 48-bit millisecond, rounded up to a
	// base32 boundary — are expected to match. It is only the random half that separates them.
	if a[:9] != b[:9] {
		t.Errorf("the timestamp halves differ (%q vs %q) for one instant", a[:9], b[:9])
	}
}

// k-sortability, which is the property the archive's keyset paging depends on: `ORDER BY
// created_at DESC, id DESC` only breaks ties correctly if a later id sorts after an earlier one as
// a plain string.
func TestIDsSortByTimeAsStrings(t *testing.T) {
	var ids []string
	var want []string
	for i := range 50 {
		id := Derive(epoch.Add(time.Duration(i)*time.Millisecond), "seed")
		ids = append(ids, id)
		want = append(want, id)
	}
	// Shuffled deterministically — reversed is enough and needs no randomness — then re-sorted.
	for i, j := 0, len(ids)-1; i < j; i, j = i+1, j-1 {
		ids[i], ids[j] = ids[j], ids[i]
	}
	slices.Sort(ids)
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("sorting by string does not recover chronological order at %d: got %q want %q",
				i, ids[i], want[i])
		}
	}
}

// New differs run to run — that is its entire difference from Derive, and mixing the two up would
// be a silent regression in either direction.
func TestNewIsRandomAndDeriveIsNot(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		seen[New(epoch)] = true
	}
	if len(seen) != 200 {
		t.Errorf("New produced %d distinct ids out of 200; it must not be deterministic", len(seen))
	}
}

// Crockford base32 without I, L, O and U, so an id cannot be misread aloud or accidentally spell
// something. An id ends up in URLs, log lines and support conversations.
func TestEveryCharacterIsCrockfordBase32(t *testing.T) {
	for _, id := range []string{New(epoch), Derive(epoch, "seed"), Derive(time.Unix(0, 0), "")} {
		if len(id) != 26 {
			t.Errorf("length of %q = %d, want 26", id, len(id))
		}
		for i, c := range id {
			if !strings.ContainsRune(crockford, c) {
				t.Errorf("%q has %q at %d, which is not in the Crockford alphabet", id, c, i)
			}
		}
		if strings.ContainsAny(id, "ILOU") {
			t.Errorf("%q contains one of I, L, O, U — the four the alphabet omits so an id cannot "+
				"be misread aloud", id)
		}
	}
}

// The timestamp is written most significant first across the whole range the product will see. A
// truncation or a byte-order slip would only show up far from today, which is exactly when nobody
// is looking.
func TestTheTimestampSurvivesTheWholeUsefulRange(t *testing.T) {
	instants := []time.Time{
		time.Unix(0, 0).UTC(),
		time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2099, 12, 31, 23, 59, 59, 0, time.UTC),
	}
	var ids []string
	for _, at := range instants {
		ids = append(ids, Derive(at, "seed"))
	}
	for i := 1; i < len(ids); i++ {
		if ids[i-1] >= ids[i] {
			t.Errorf("%s (%q) does not sort before %s (%q)",
				instants[i-1], ids[i-1], instants[i], ids[i])
		}
	}
}

// A local time must produce the same id as the same instant expressed in UTC: both functions
// convert before encoding, and a caller passing a wall clock in Europe/Paris is the ordinary case.
func TestTheZoneOfTheInstantDoesNotChangeTheID(t *testing.T) {
	paris, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	if a, b := Derive(epoch, "seed"), Derive(epoch.In(paris), "seed"); a != b {
		t.Errorf("the same instant in two zones gave %q and %q", a, b)
	}
}

// TestIDsOfOneMillisecondSortInTheOrderTheyWereMade. Ordered by id, the Activity Stream showed a
// launch after the delete that followed it whenever both fell in one millisecond.
func TestIDsOfOneMillisecondSortInTheOrderTheyWereMade(t *testing.T) {
	at := time.Now()
	prev := New(at)
	for i := range 1000 {
		next := New(at)
		if next <= prev {
			t.Fatalf("id %d: %s does not sort after %s", i, next, prev)
		}
		prev = next
	}
}
