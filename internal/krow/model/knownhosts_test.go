package model

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

// A real ed25519 host key line's worth of base64. The bytes are never verified by anything here —
// this matcher decides which hosts an entry speaks for and never whether the key is good — so a
// fixed placeholder is honest about what is under test.
const testHostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"

func TestKnownHostsPatternsRecordsWhatEachEntryVouchesFor(t *testing.T) {
	content := "# a comment\n" +
		"10.42.7.11 " + testHostKey + "\n" +
		"edge-02,10.42.7.12 " + testHostKey + "\n" +
		"@cert-authority *.example.com " + testHostKey + "\n" +
		"@revoked old-edge " + testHostKey + "\n" +
		"\n" +
		"10.42.7.11 " + testHostKey + "\n" // duplicate: two key types for one host is normal

	got := KnownHostsPatterns([]byte(content))
	want := []string{"10.42.7.11", "edge-02,10.42.7.12", "*.example.com"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("patterns = %v, want %v — the comma list stays one unit, a certificate authority "+
			"counts and a revocation does not", got, want)
	}
}

// TestARevokedEntryVouchesForNothing is the one case where dropping an entry is the security
// answer rather than a parsing convenience.
func TestARevokedEntryVouchesForNothing(t *testing.T) {
	patterns := KnownHostsPatterns([]byte("@revoked edge-01 " + testHostKey + "\n" +
		"10.42.7.11 " + testHostKey + "\n"))

	missing, certain := HostsWithoutHostKey([]string{"edge-01"}, patterns)
	if !certain {
		t.Fatal("the check abstained on a file it can read completely")
	}
	if len(missing) != 1 || missing[0] != "edge-01" {
		t.Errorf("missing = %v, want [edge-01]: a revoked host key is the operator saying "+
			"explicitly that this host must not be trusted", missing)
	}
}

// TestTheHostsCheckedAreTheOnesAnsibleConnectsTo is the bug this whole file exists for, reported
// from a real cluster as "I followed the doc and it still fails".
//
// `ssh-keyscan edge-01` produces an entry keyed on the alias, and ssh looks up whatever
// `ansible_host=` says — so the file is full, the fingerprints are right, and verification fails
// against every host. Nothing in the product could say why, because the value is in a Secret krow
// will never read again.
func TestTheHostsCheckedAreTheOnesAnsibleConnectsTo(t *testing.T) {
	hosts, err := InventoryHosts("[edge]\nedge-01 ansible_host=10.42.7.11\nedge-02 ansible_host=10.42.7.12\n")
	if err != nil {
		t.Fatalf("inventory: %v", err)
	}

	keyedOnTheAlias := KnownHostsPatterns([]byte(
		"edge-01 " + testHostKey + "\nedge-02 " + testHostKey + "\n"))
	missing, certain := HostsWithoutHostKey(hosts, keyedOnTheAlias)
	if !certain {
		t.Fatal("the check abstained on a file it can read completely")
	}
	if len(missing) != 2 {
		t.Errorf("missing = %v, want both addresses: an entry keyed on the inventory alias is "+
			"looked up by nobody", missing)
	}

	keyedOnTheAddress := KnownHostsPatterns([]byte(
		"10.42.7.11 " + testHostKey + "\n10.42.7.12 " + testHostKey + "\n"))
	missing, certain = HostsWithoutHostKey(hosts, keyedOnTheAddress)
	if !certain || len(missing) != 0 {
		t.Errorf("missing = %v (certain=%v), want none: these are the strings ssh will look up",
			missing, certain)
	}
}

func TestAWildcardCoversItsHostsAndANegationTakesOneBack(t *testing.T) {
	patterns := KnownHostsPatterns([]byte(
		"*.example.com,!bastion.example.com " + testHostKey + "\n"))

	missing, certain := HostsWithoutHostKey(
		[]string{"edge-01.example.com", "bastion.example.com"}, patterns)
	if !certain {
		t.Fatal("the check abstained on a wildcard it understands")
	}
	if len(missing) != 1 || missing[0] != "bastion.example.com" {
		t.Errorf("missing = %v, want [bastion.example.com] — a negation is written in order to "+
			"beat the wildcard beside it, and flattening the list would lose that", missing)
	}
}

// TestAHashedKnownHostsIsMatchedRatherThanAbstainedOn matters more than it looks: HashKnownHosts is
// the default on Debian and Ubuntu, so a file copied out of a working ~/.ssh is usually hashed. A
// matcher that gave up on those would abstain for most operators and the check would be decoration.
func TestAHashedKnownHostsIsMatchedRatherThanAbstainedOn(t *testing.T) {
	patterns := KnownHostsPatterns([]byte(hashedEntry("10.42.7.11") + " " + testHostKey + "\n"))

	missing, certain := HostsWithoutHostKey([]string{"10.42.7.11", "10.42.7.12"}, patterns)
	if !certain {
		t.Fatal("the check abstained on a hashed entry, which is the common case")
	}
	if len(missing) != 1 || missing[0] != "10.42.7.12" {
		t.Errorf("missing = %v, want [10.42.7.12]", missing)
	}
}

// TestTheCheckAbstainsRatherThanRefusingWhatItCannotRead is the guard on a check that refuses
// saves. Both cases would otherwise break definitions that work: a credential registered before
// krow recorded patterns at all, and a file using something this matcher has never seen.
func TestTheCheckAbstainsRatherThanRefusingWhatItCannotRead(t *testing.T) {
	for _, tc := range []struct {
		name     string
		patterns []string
	}{
		{"nothing recorded", nil},
		{"a hash format from the future", []string{"|2|c2FsdA==|aGFzaA=="}},
		{"a truncated hashed entry", []string{"|1|c2FsdA=="}},
		{"base64 that is not", []string{"|1|not base64|nor this"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			missing, certain := HostsWithoutHostKey([]string{"10.42.7.11"}, tc.patterns)
			if certain {
				t.Error("the check claimed certainty about a pattern set it cannot read")
			}
			if missing != nil {
				t.Errorf("missing = %v, want none: an abstention must not also accuse", missing)
			}
		})
	}
}

// TestALocalhostPlayNeedsNoHostKey — a play against localhost runs inside the pod and connects to
// nothing, the same exclusion InventoryConnectAddrs makes for the NetworkPolicy.
func TestALocalhostPlayNeedsNoHostKey(t *testing.T) {
	patterns := KnownHostsPatterns([]byte("10.42.7.11 " + testHostKey + "\n"))
	missing, certain := HostsWithoutHostKey([]string{"localhost", "10.42.7.11"}, patterns)
	if !certain || len(missing) != 0 {
		t.Errorf("missing = %v (certain=%v), want none", missing, certain)
	}
}

// TestTheWrongPasteIsNamedRatherThanStoredSilently. krow writes this value once and can never look
// at it again, so a paste that is certainly wrong has to be refused at the boundary or not at all.
func TestTheWrongPasteIsNamedRatherThanStoredSilently(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		wants   []string
	}{
		{
			name:    "a private key",
			content: "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEA\n-----END OPENSSH PRIVATE KEY-----\n",
			wants:   []string{"private key", "SSH private key field"},
		},
		{
			name:    "a public key with no host in front of it",
			content: testHostKey + " alice@laptop\n",
			wants:   []string{"ssh-ed25519", "ssh-keyscan"},
		},
		{
			name:    "a bare hostname somebody typed",
			content: "edge-01\nedge-02\n",
			wants:   []string{"line 1", "key type"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := KnownHostsProblem([]byte(tc.content))
			if err == nil {
				t.Fatal("accepted, and the operator would next see it as a failed play")
			}
			for _, want := range tc.wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not mention %q: %v", want, err)
				}
			}
		})
	}
}

func TestAGoodKnownHostsIsAccepted(t *testing.T) {
	content := "# scanned 2026-08-05\n" +
		"10.42.7.11 " + testHostKey + "\n" +
		"@revoked 10.42.7.99 " + testHostKey + "\n" +
		hashedEntry("10.42.7.12") + " " + testHostKey + "\n"
	if err := KnownHostsProblem([]byte(content)); err != nil {
		t.Errorf("refused a file ssh-keyscan could have produced: %v", err)
	}
}

func TestAnEmptyKnownHostsIsRefusedAsEmptyRatherThanAsMalformed(t *testing.T) {
	err := KnownHostsProblem([]byte("# nothing but a comment\n"))
	if !errors.Is(err, ErrNoKnownHostsEntries) {
		t.Errorf("err = %v, want ErrNoKnownHostsEntries", err)
	}
}

// hashedEntry produces the `|1|salt|hash` spelling OpenSSH writes with HashKnownHosts on.
func hashedEntry(host string) string {
	salt := []byte("krow-fixed-salt-1234")
	mac := hmac.New(sha1.New, salt)
	mac.Write([]byte(host))
	return "|1|" + base64.StdEncoding.EncodeToString(salt) +
		"|" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// TestAMarkerOnItsOwnLineIsRefusedRatherThanPanicking.
//
// `@cert-authority` alone gives fields=["@cert-authority"] with the host index at 1, and indexing it
// panicked the credential save handler: a 500 and a dropped connection instead of a validation
// message, and on the rotation path before the delete — so the credential became unsaveable with no
// explanation. An index computed in one branch and used in another has to be re-checked against the
// slice it indexes.
func TestAMarkerOnItsOwnLineIsRefusedRatherThanPanicking(t *testing.T) {
	for _, content := range []string{
		"@cert-authority\n",
		"@revoked\n",
		"@cert-authority host-with-no-key\n",
		"10.42.7.11 " + testHostKey + "\n@cert-authority\n",
	} {
		err := KnownHostsProblem([]byte(content))
		if err == nil {
			t.Errorf("accepted %q, which carries no usable entry", content)
		}
	}
	// And the pattern extractor must survive the same input, since it runs on the write path.
	if got := KnownHostsPatterns([]byte("@cert-authority\n@revoked\n")); len(got) != 0 {
		t.Errorf("patterns = %v, want none from marker-only lines", got)
	}
}

// TestALoopbackInventoryHostNeedsNoHostKey.
//
// InventoryConnectAddrs drops localhost and every ip.IsLoopback(); this dropped only the literal
// string. `127.0.0.1 ansible_connection=local` is the conventional inventory line, so a definition
// carrying it became unsaveable — with a refusal whose own advice, `ssh-keyscan 127.0.0.1`, scans
// krow's own pod. Two exclusions that claim to mirror each other have to be the same exclusion.
func TestALoopbackInventoryHostNeedsNoHostKey(t *testing.T) {
	patterns := KnownHostsPatterns([]byte("10.0.0.1 " + testHostKey + "\n"))
	for _, host := range []string{"localhost", "127.0.0.1", "::1", "127.0.1.1"} {
		missing, certain := HostsWithoutHostKey([]string{host, "10.0.0.1"}, patterns)
		if !certain {
			t.Fatalf("the check abstained for %q", host)
		}
		if len(missing) != 0 {
			t.Errorf("%q was reported as needing a host key: %v", host, missing)
		}
	}
	// A real address still is: the exclusion must not have widened into "anything numeric".
	missing, _ := HostsWithoutHostKey([]string{"10.42.7.11"}, patterns)
	if len(missing) != 1 {
		t.Errorf("missing = %v, want the routable address still reported", missing)
	}
}
