// Package auth holds the credential primitives: password verifiers, session tokens and the
// login throttle.
//
// Separate from model because model is standard-library-only by design — the rule that keeps it
// promotable to a CRD without a rewrite — and separate from ui because "how a password is
// hashed" must be reviewable in one place rather than spread across handlers. Nothing here
// touches HTTP or SQL.
package auth

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The KDF, and why it is this one.
//
// PBKDF2-HMAC-SHA256 from the *standard library* (crypto/pbkdf2, Go 1.24+) rather than Argon2id
// from golang.org/x/crypto. Argon2id is the better function and OWASP's first choice; PBKDF2
// with a high iteration count is its documented fallback, and the trade here is deliberate:
//
//   - it adds no dependency. docs/step0 lists the libraries this project does not take and why,
//     and a password hash is not a good reason to add the first cryptographic one.
//   - it is FIPS-friendly, which matters for anywhere this might be deployed.
//
// The cost is that PBKDF2 is memory-cheap, so a GPU attacker gets more leverage per euro than
// against Argon2id. That is a real downside and it is bounded by the iteration count below plus
// the login throttle. If this ever needs to change, it changes without a migration: the
// algorithm and cost travel *inside* every stored verifier, so old hashes keep verifying and
// NeedsRehash reports which ones to upgrade on next successful login.
const (
	// algLabel is the prefix of an encoded verifier. Changing algorithm means adding a label,
	// never reinterpreting this one.
	algLabel = "pbkdf2-sha256"
	// iterations is OWASP's 2023 recommendation for PBKDF2-HMAC-SHA256. It costs a few hundred
	// milliseconds per login on server hardware, which is the point, and is the reason
	// unauthenticated login has to be throttled: an attacker who can call it freely is
	// spending the server's CPU, not their own.
	iterations = 600_000
	saltLen    = 16
	keyLen     = 32
)

// MinPasswordLength is the floor for a password a human chooses.
//
// Length only, with no character-class rules. Composition rules measurably push people towards
// "Password1!" and are not what stops an offline attack — the iteration count is. Twelve is
// NIST's recommendation for a memorised secret with no complexity requirement.
const MinPasswordLength = 12

// ErrWeakPassword is returned by ValidatePassword. Its message is shown to the user, so it says
// what to do rather than what was wrong.
var ErrWeakPassword = fmt.Errorf("a password must be at least %d characters; length is what "+
	"defeats an offline attack, so a long phrase beats a short puzzle", MinPasswordLength)

// ErrUnknownVerifier means a stored hash is not in a format this build understands. Treated as
// "cannot authenticate", never as "matches".
var ErrUnknownVerifier = errors.New("auth: unrecognised password verifier format")

// ValidatePassword applies the policy to a password a human just typed.
//
// Not applied to seeded credentials, which is intentional: the demo's admin/admin must exist
// and must be marked MustChangePassword, and forcing the policy there would mean either a demo
// nobody can log into or a policy with a hole in it.
func ValidatePassword(plain string) error {
	if utf8.RuneCountInString(plain) < MinPasswordLength {
		return ErrWeakPassword
	}
	return nil
}

// HashPassword returns an encoded verifier: label, cost, salt and digest in one string.
//
// Self-describing on purpose. The alternative — a bare digest plus a global cost constant —
// means raising the cost invalidates every existing password, so nobody ever raises it.
func HashPassword(plain string) (string, error) {
	if plain == "" {
		// Refused rather than hashed. An empty password with a valid verifier is an account
		// anyone can enter, and the SQL CHECK that requires a non-empty hash would not catch
		// it because the hash of "" is not empty.
		return "", errors.New("auth: refusing to hash an empty password")
	}
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("auth: read salt: %w", err)
	}
	digest, err := pbkdf2.Key(sha256.New, plain, salt, iterations, keyLen)
	if err != nil {
		return "", fmt.Errorf("auth: derive key: %w", err)
	}
	return strings.Join([]string{
		algLabel,
		strconv.Itoa(iterations),
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(digest),
	}, "$"), nil
}

// VerifyPassword reports whether plain matches the encoded verifier.
//
// Returns a bool and not an error on mismatch, because the caller must not be able to tell a
// mismatch from a malformed hash by branching on the error type — that difference leaks whether
// an account exists in a form that survives a careless refactor.
func VerifyPassword(encoded, plain string) bool {
	label, iter, salt, want, err := parseVerifier(encoded)
	if err != nil {
		return false
	}
	if label != algLabel {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, plain, salt, iter, len(want))
	if err != nil {
		return false
	}
	// Constant time, so the number of matching leading bytes is not observable through timing.
	return subtle.ConstantTimeCompare(got, want) == 1
}

// NeedsRehash reports whether a verifier was produced with a weaker configuration than this
// build uses, so a successful login can quietly upgrade it.
//
// The upgrade point is login and nowhere else: it is the only moment the plaintext exists.
func NeedsRehash(encoded string) bool {
	label, iter, _, want, err := parseVerifier(encoded)
	if err != nil {
		return true
	}
	return label != algLabel || iter < iterations || len(want) != keyLen
}

// DummyVerify burns roughly the same CPU as a real verification, against a throwaway salt.
//
// Called when the username does not exist. Without it, "no such account" returns in
// microseconds while a real account takes a few hundred milliseconds, and that difference is a
// reliable user-enumeration oracle over the network — a generic error message does not hide a
// timing difference of three orders of magnitude.
func DummyVerify(plain string) {
	var salt [saltLen]byte
	//nolint:errcheck // The result is discarded on purpose: this exists for its cost.
	_, _ = pbkdf2.Key(sha256.New, plain, salt[:], iterations, keyLen)
}

func parseVerifier(encoded string) (label string, iter int, salt, digest []byte, err error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 {
		return "", 0, nil, nil, ErrUnknownVerifier
	}
	iter, err = strconv.Atoi(parts[1])
	if err != nil || iter <= 0 {
		return "", 0, nil, nil, ErrUnknownVerifier
	}
	if salt, err = base64.RawStdEncoding.DecodeString(parts[2]); err != nil {
		return "", 0, nil, nil, ErrUnknownVerifier
	}
	if digest, err = base64.RawStdEncoding.DecodeString(parts[3]); err != nil {
		return "", 0, nil, nil, ErrUnknownVerifier
	}
	if len(salt) == 0 || len(digest) == 0 {
		return "", 0, nil, nil, ErrUnknownVerifier
	}
	return parts[0], iter, salt, digest, nil
}

// ---------------------------------------------------------------------------
// Tokens: session cookies and CSRF values.
// ---------------------------------------------------------------------------

// tokenBytes is 256 bits of entropy. Session cookies and CSRF tokens are both unguessable
// values whose only job is to be unguessable, so there is no reason for either to be smaller.
const tokenBytes = 32

// NewToken returns a fresh URL-safe random token.
//
// crypto/rand and not math/rand, obviously — but stated because a session token generated from
// a seeded PRNG is the single most common way this kind of code is got wrong, and a reviewer
// should be able to see the import satisfied from here.
func NewToken() (string, error) {
	b := make([]byte, tokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("auth: read token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// HashToken is what gets stored for a session.
//
// The database is the thing most likely to be copied — a backup, a `kubectl cp`, someone
// debugging with the sqlite CLI — and a table of live session tokens is a table of usable
// credentials. Storing the hash makes a leaked copy useless for impersonation while keeping the
// lookup a single indexed equality.
//
// A plain SHA-256 with no salt and no stretching, deliberately: the input is 256 bits of
// uniform randomness, so there is no dictionary to build and nothing for a slow hash to buy.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// SameToken compares two CSRF tokens in constant time.
func SameToken(a, b string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
