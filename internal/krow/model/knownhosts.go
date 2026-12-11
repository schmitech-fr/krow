package model

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"path"
	"strings"
)

// known_hosts, read for the one question krow is able to answer about it.
//
// krow never reads back a secret it wrote, so no screen can show that a stored known_hosts is
// wrong — which is why "Host key verification failed" was, until this file existed, a failure with
// no cause visible anywhere in the product. The answer is not to start reading the Secret. It is to
// record, at the one boundary where the bytes are visible, the *non-secret* fact the file asserts:
// which hosts it vouches for. A host key is public by construction — it is what every client
// receives on connect — so the host patterns are not material krow is keeping from itself.
//
// With that recorded, the failure moves to the authoring form, where the inventory is also in hand:
// see ui.checkCredentialBindings. What follows is therefore a *matcher*, not a verifier. It decides
// whether an entry claims to speak for a host, never whether the key behind it is right.

// KnownHostsPatterns returns the host field of every usable entry, exactly as written.
//
// One string per entry rather than one per host, because the comma-separated list is a unit: a line
// reading `*.example.com,!bastion.example.com` means something different from those two patterns
// held separately, and flattening it would silently turn an exclusion into a permission. Recording
// the field verbatim also means the Credentials screen can show an operator what krow believes the
// file covers, in the spelling they pasted.
//
// Entries this cannot use are dropped rather than guessed at: a `@revoked` line vouches for nothing
// by definition, and a line too short to be an entry is a line with no key in it.
func KnownHostsPatterns(content []byte) []string {
	var out []string
	seen := map[string]bool{}
	for raw := range strings.SplitSeq(string(content), "\n") {
		field, ok := knownHostsField(raw)
		if !ok || seen[field] {
			continue
		}
		seen[field] = true
		out = append(out, field)
	}
	return out
}

// knownHostsLine splits one line and says where its host field is, or that it has none.
//
// Shared with KnownHostsProblem so that "which lines count" is decided once. The two used to answer
// it separately and disagreed on the case below.
func knownHostsLine(raw string) (fields []string, at int, ok bool) {
	line := strings.TrimSpace(raw)
	if line == "" || strings.HasPrefix(line, "#") {
		return nil, 0, false
	}
	fields = strings.Fields(line)
	if strings.HasPrefix(fields[0], "@") {
		// A marker. @cert-authority vouches for every host matching the pattern, through a
		// certificate rather than a key, so it counts. @revoked is the opposite of vouching and
		// must not be recorded as coverage — a host whose only entry is a revocation has to read
		// as uncovered, which is what dropping it here produces.
		if fields[0] != "@cert-authority" {
			return fields, 0, false
		}
		at = 1
	}
	// hosts, key type, key, and a comment may follow.
	if len(fields) < at+3 {
		return fields, at, false
	}
	// A host pattern is never a key algorithm name, and checking that here is not pedantry: a
	// public key with a comment on the end — `ssh-ed25519 AAAA... alice@laptop` — is *exactly*
	// three fields, so counting fields alone accepted it and recorded a credential that vouched
	// for a host named "ssh-ed25519". It looked full and matched nothing.
	if isKeyType(fields[at]) {
		return fields, at, false
	}
	return fields, at, true
}

// knownHostsField pulls the host field out of one line, reporting whether the line was an entry
// that vouches for anything at all.
func knownHostsField(raw string) (string, bool) {
	fields, at, ok := knownHostsLine(raw)
	if !ok {
		return "", false
	}
	return fields[at], true
}

// HostsWithoutHostKey reports which of hosts no recorded pattern vouches for.
//
// The second return value is the load-bearing one. This function is asked its question in order to
// *refuse a save*, so "I could not tell" and "nothing covers this host" must not be the same
// answer: the first is true of every credential registered before krow recorded patterns at all,
// and refusing those would break every existing definition on the next edit. certain is false
// whenever the recorded set is empty or contains a pattern this matcher cannot interpret, and the
// caller is expected to stay silent rather than to warn — a maybe-warning on a form is a warning
// people learn to click past.
func HostsWithoutHostKey(hosts, patterns []string) (missing []string, certain bool) {
	if len(patterns) == 0 {
		return nil, false
	}
	for _, p := range patterns {
		if !interpretable(p) {
			return nil, false
		}
	}
	for _, h := range hosts {
		// A play against the loopback runs inside the pod and connects to nothing, so it needs no
		// host key — the same exclusion InventoryConnectAddrs makes for the same reason.
		//
		// Every loopback address and not just the string "localhost", which is what this checked and
		// what made the comment untrue: `127.0.0.1 ansible_connection=local` is the conventional
		// inventory line, and it made the definition unsaveable with a refusal whose own advice —
		// `ssh-keyscan 127.0.0.1` — scans krow's own pod. Two exclusions that claim to mirror each
		// other have to be the same exclusion.
		if isLoopbackTarget(h) {
			continue
		}
		if !vouchedFor(patterns, h) {
			missing = append(missing, h)
		}
	}
	return missing, true
}

// isLoopbackTarget reports whether a connection target is this pod.
//
// Shared shape with InventoryConnectAddrs, which drops `localhost` and any ip.IsLoopback() before
// building the NetworkPolicy. The two are separate functions because one produces CIDRs and the
// other filters names, and keeping the *rule* identical is the only thing that matters: a host krow
// will not open egress to is a host it must not demand a key for either.
func isLoopbackTarget(h string) bool {
	if h == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && ip.IsLoopback()
}

// vouchedFor is OpenSSH's lookup, reduced to the part that matters here.
func vouchedFor(patterns []string, host string) bool {
	for _, field := range patterns {
		if entryVouchesFor(field, host) {
			return true
		}
	}
	return false
}

// entryVouchesFor decides one entry against one host.
func entryVouchesFor(field, host string) bool {
	if strings.HasPrefix(field, "|") {
		return hashedMatches(field, host)
	}
	matched := false
	for p := range strings.SplitSeq(field, ",") {
		negated := strings.HasPrefix(p, "!")
		p = strings.TrimPrefix(p, "!")
		if !patternMatches(p, host) {
			continue
		}
		// A negation beats every match on the same entry, which is the whole point of writing one.
		if negated {
			return false
		}
		matched = true
	}
	return matched
}

// patternMatches is a host pattern against a connection target, case-insensitively.
//
// path.Match rather than a hand-rolled globber: `*` and `?` mean the same thing in both, a hostname
// contains no `/` for the one documented difference to bite, and a matcher for this is not worth
// owning. A pattern path.Match rejects is treated as no-match here and separately makes the whole
// check abstain — see interpretable.
//
// The bracket-and-port spelling is reduced to its host. That is deliberately generous: a file keyed
// `[10.42.7.11]:2222` will read as covering 10.42.7.11 even though ssh on port 22 would not match
// it. Erring towards "covered" is the only safe direction for a check that refuses saves, because a
// false refusal blocks work that would have succeeded, while a false pass leaves the behaviour
// exactly as it is today.
func patternMatches(pattern, host string) bool {
	pattern = strings.ToLower(bracketHost(pattern))
	ok, err := path.Match(pattern, strings.ToLower(bracketHost(host)))
	return err == nil && ok
}

// bracketHost turns `[host]:port` into `host` and leaves anything else alone.
func bracketHost(s string) string {
	if !strings.HasPrefix(s, "[") {
		return s
	}
	if i := strings.LastIndex(s, "]:"); i > 0 {
		return s[1:i]
	}
	return s
}

// interpretable reports whether this matcher understands a pattern well enough for its verdict on
// it to be worth acting on.
func interpretable(field string) bool {
	// Any leading `|` is a hash marker, and only `|1|` is a format this can reproduce. Testing the
	// full `|1|` prefix alone was wrong in the direction that matters: a `|2|` entry fell through
	// to the glob branch, where path.Match accepts it as a literal, matches no host, and the check
	// then confidently accused a host it had no way to look up.
	if strings.HasPrefix(field, "|") {
		if !strings.HasPrefix(field, "|1|") {
			return false
		}
		// |1|salt|hash, both base64.
		parts := strings.Split(field, "|")
		if len(parts) != 4 {
			return false
		}
		if _, err := base64.StdEncoding.DecodeString(parts[2]); err != nil {
			return false
		}
		_, err := base64.StdEncoding.DecodeString(parts[3])
		return err == nil
	}
	for p := range strings.SplitSeq(field, ",") {
		p = strings.ToLower(bracketHost(strings.TrimPrefix(p, "!")))
		if p == "" {
			return false
		}
		if _, err := path.Match(p, "probe"); err != nil {
			return false
		}
	}
	return true
}

// hashedMatches recomputes OpenSSH's host hash.
//
// `HashKnownHosts yes` is the default on Debian and Ubuntu, so a file copied out of somebody's
// ~/.ssh is *usually* hashed — which makes this the difference between the coverage check working
// for most operators and abstaining for most operators. SHA-1 here is not a security choice and
// carries none: it is the digest OpenSSH specified, and this code reproduces it in order to compare
// two strings that are both already public.
func hashedMatches(field, host string) bool {
	// parts[1] is the hash format, and it has to be checked rather than assumed: `|2|a|b` splits
	// into four parts just as `|1|a|b` does, so a length test alone would compare a SHA-1 against
	// a digest computed some other way and report a confident mismatch.
	parts := strings.Split(field, "|")
	if len(parts) != 4 || parts[1] != "1" {
		return false
	}
	salt, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	want, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil {
		return false
	}
	mac := hmac.New(sha1.New, salt)
	mac.Write([]byte(host))
	return hmac.Equal(mac.Sum(nil), want)
}

// maxKnownHostsBytes bounds a known_hosts. Generous next to any real fleet — a host key line is
// about 100 bytes, so this is thousands of hosts — and present because the value reaches a
// ConfigMap it shares with the inventory, where the apiserver's own 1 MiB ceiling would otherwise
// be the first thing to complain, about an object rather than about a field.
const maxKnownHostsBytes = 256 * 1024

// ErrNoKnownHostsEntries is returned for content with nothing in it krow could read as an entry.
var ErrNoKnownHostsEntries = errors.New("no known_hosts entry in this value")

// KnownHostsProblem names what is wrong with a pasted known_hosts, or returns nil.
//
// This exists because of the asymmetry that made the CRLF bug invisible for so long: krow writes
// this value once and can never look at it again, so *every* mistake in it surfaces as the same
// failure inside a pod hours later. The checks are therefore about shapes that are certainly wrong
// rather than about taste, and each names what was pasted instead — telling somebody "that is your
// public key, not your known_hosts" is the entire difference between a five-second fix and an
// afternoon.
func KnownHostsProblem(content []byte) error {
	if len(content) > maxKnownHostsBytes {
		return fmt.Errorf("known_hosts is %d bytes, over the %d-byte limit; a generated host list "+
			"that large belongs in configuration management rather than in a credential",
			len(content), maxKnownHostsBytes)
	}
	text := string(content)
	if strings.Contains(text, "-----BEGIN") {
		// The worst paste of the lot, and the reason this check is first: it would have written a
		// private key into a field nothing treats as one, and the operator would have no way to
		// see it there.
		return errors.New("this looks like a private key, not a known_hosts file. It belongs in " +
			"the SSH private key field. A known_hosts line starts with a hostname or address, " +
			"then a key type — `ssh-keyscan <host>` prints them")
	}
	for n, raw := range strings.Split(text, "\n") {
		fields, at, ok := knownHostsLine(raw)
		if ok || len(fields) == 0 {
			continue // an entry, or a blank/comment line
		}
		// `at` is where the host *would* be, and on a line consisting of nothing but a marker there
		// is no such field: `@cert-authority` alone gives fields=["@cert-authority"] with at=1, and
		// indexing it panicked the handler — a 500 and a dropped connection instead of a validation
		// message, and on the rotation path before the delete, so the credential became unsaveable
		// with no explanation. An index derived from one branch and used in another has to be
		// re-checked against the slice it indexes; returning it at all is what invited this.
		if at >= len(fields) {
			return fmt.Errorf("line %d is only the marker %q, with no host or key after it. A "+
				"known_hosts line is `<host> <key-type> <key>`, optionally preceded by "+
				"`@cert-authority` or `@revoked`", n+1, fields[0])
		}
		if isKeyType(fields[at]) {
			// A public key or an authorized_keys line: same three-ish fields as an entry, shifted
			// by one, because the host is missing. Silently dropping it is how a credential ends
			// up vouching for nothing while looking full.
			return fmt.Errorf("line %d starts with the key type %q, so it has no host in front of "+
				"it — that is a public key or an authorized_keys line, not a known_hosts entry. "+
				"A known_hosts line is `<host> %s <key>`, which is what `ssh-keyscan <host>` prints",
				n+1, fields[0], fields[0])
		}
		if fields[0] == "@revoked" || fields[0] == "@cert-authority" {
			// Legitimate markers. @revoked is deliberately not recorded as coverage, and neither is
			// refused here: an operator revoking a key is doing the right thing.
			continue
		}
		return fmt.Errorf("line %d is not a known_hosts entry: %q. Each line is a host, a key type "+
			"and a key, as printed by `ssh-keyscan <host>`", n+1, truncate(strings.Join(fields, " "), 60))
	}
	if len(KnownHostsPatterns(content)) == 0 {
		return ErrNoKnownHostsEntries
	}
	return nil
}

// isKeyType reports whether a token is an SSH key algorithm name.
//
// Prefix-matched rather than an exhaustive list on purpose: the set grows with every algorithm
// OpenSSH adds, and a list here would go stale into a *false accusation* — telling somebody their
// perfectly good entry is a public key. Every name in the family begins one of these ways.
func isKeyType(token string) bool {
	for _, prefix := range []string{"ssh-", "ecdsa-", "sk-ssh-", "sk-ecdsa-", "rsa-sha2-"} {
		if strings.HasPrefix(token, prefix) {
			return true
		}
	}
	return false
}

// truncate keeps an error message readable when the offending line is a wall of base64.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
