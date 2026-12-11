package model

import (
	"strings"
	"testing"
)

// Tests for the inventory parser — the parser the NetworkPolicy stands on.
//
// The stakes are asymmetric. A host this parser misses is a host the policy silently does not
// admit, and the failure arrives later as a play timing out against that one machine, blaming the
// machine. So every ambiguity is resolved toward refusal, and these tests pin both directions:
// what must be extracted, and what must be refused rather than guessed at.

func TestInventoryHostsReadsTheFileAnsibleWouldConnectWith(t *testing.T) {
	content := strings.Join([]string{
		"# fleet",
		"bare-host.example.com",
		"",
		"[edge]",
		"edge-01 ansible_host=10.42.7.11",
		"edge-02 ansible_host=10.42.7.12 ansible_user=ops",
		"10.42.7.13",
		"",
		"[edge:vars]",
		"ansible_user=deploy",
		"looks_like_a_host_but=is-a-var",
		"",
		"[all:children]",
		"edge",
		"",
		"[edge]",
		"edge-01 ansible_host=10.42.7.11", // duplicated on purpose: groups repeat hosts
	}, "\n")

	hosts, err := InventoryHosts(content)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []string{"bare-host.example.com", "10.42.7.11", "10.42.7.12", "10.42.7.13"}
	if strings.Join(hosts, "|") != strings.Join(want, "|") {
		t.Errorf("hosts = %v, want %v — ansible_host wins over the alias, vars sections and "+
			"group names contribute nothing, duplicates collapse", hosts, want)
	}
}

func TestInventoryRefusesNumericPatterns(t *testing.T) {
	_, err := InventoryHosts("web[01:50].example.com\n")
	if err == nil {
		t.Fatal("a numeric pattern was accepted; the policy would silently not admit the " +
			"generated hosts")
	}
	if !strings.Contains(err.Error(), "web[01:50].example.com") || !strings.Contains(err.Error(), "line 1") {
		t.Errorf("the refusal must name the token and the line: %v", err)
	}
}

func TestInventoryConnectAddrsSplitsLiteralsFromNames(t *testing.T) {
	cidrs, names := InventoryConnectAddrs([]string{
		"10.42.7.11", "fd00::1", "edge.example.com", "localhost", "127.0.0.1",
	})
	if strings.Join(cidrs, "|") != "10.42.7.11/32|fd00::1/128" {
		t.Errorf("cidrs = %v: an IPv4 is /32, an IPv6 is /128, loopback needs no egress", cidrs)
	}
	if strings.Join(names, "|") != "edge.example.com" {
		t.Errorf("names = %v: only what still needs DNS goes to the resolver", names)
	}
}

// TestAnEmptyInventoryIsRefused: the check moved from the definition to the object with the file.
// An inventory with nothing in it is not "no inventory" — it is a fleet somebody meant to fill in,
// and a play against it succeeds having touched nothing.
func TestAnEmptyInventoryIsRefused(t *testing.T) {
	err := (&InventorySpec{Content: "  \n"}).Validate()
	if err == nil || !strings.Contains(err.Error(), "content") {
		t.Errorf("an empty inventory passed validation: %v", err)
	}
}

// TestAnInventoryRefIsCheckedForShapeAndNothingElse pins the layering. Whether the inventory exists
// is the library's answer and this package cannot see the library — the same split as a credential.
func TestAnInventoryRefIsCheckedForShapeAndNothingElse(t *testing.T) {
	sp := DefinitionSpec{InventoryRef: "Not A Name"}
	sp.Code = CodeSource{Kind: CodeSourceSnippet,
		Snippet: &SnippetSource{Filename: "site.yml", Content: "- hosts: all\n"}}
	sp.Runtime = RuntimeSelector{Kind: RuntimeCatalog, Ref: "ansible-2.21"}
	sp.Defaults()
	if err := sp.Validate(); err == nil || !strings.Contains(err.Error(), "inventoryRef") {
		t.Errorf("a malformed inventory name passed validation: %v", err)
	}

	sp.InventoryRef = "edge-fleet"
	if err := sp.Validate(); err != nil && strings.Contains(err.Error(), "inventoryRef") {
		t.Errorf("a well-formed name that is simply not registered was refused here: %v", err)
	}
}

// TestCoverageAnswersWithoutAbstaining is the property the whole redesign buys. The old check had a
// third answer — "cannot tell" — because the file was in a Secret and only a record of its patterns
// survived. Both files are in hand now, so a host is covered or it is named.
func TestCoverageAnswersWithoutAbstaining(t *testing.T) {
	inv := InventorySpec{
		Content: "[edge]\nedge-01 ansible_host=10.42.7.11\nedge-02 ansible_host=10.42.7.12\n",
		// Keyed on the address, which is what ssh looks up. An entry keyed `edge-01` would be
		// read by nobody — the bug this object exists to make impossible.
		KnownHosts: "10.42.7.11 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample0000000000000000000000001\n",
	}
	missing, err := inv.Coverage()
	if err != nil {
		t.Fatalf("Coverage: %v", err)
	}
	if len(missing) != 1 || missing[0] != "10.42.7.12" {
		t.Errorf("missing = %v, want exactly [10.42.7.12]", missing)
	}
}

// TestScanTargetsAreTheAddressesSshWillLookUp is the other half, and the reason a scan needs no
// input of its own: the targets come from the same parser that decides what ansible connects to, so
// an entry cannot be keyed on a name nothing looks up.
func TestScanTargetsAreTheAddressesSshWillLookUp(t *testing.T) {
	inv := InventorySpec{Content: "[edge]\nedge-01 ansible_host=10.42.7.11\nlocalhost\n"}
	targets, err := inv.ScanTargets()
	if err != nil {
		t.Fatalf("ScanTargets: %v", err)
	}
	if len(targets) != 1 || targets[0] != "10.42.7.11" {
		t.Errorf("targets = %v, want [10.42.7.11]: the alias is not what ssh asks for, and "+
			"localhost presents no host key", targets)
	}
}

// TestWhatALibraryObjectSaysAboutItselfIsBounded.
//
// Neither field was checked at all, on either kind, and the failure that produces is invisible from
// the screen that caused it: both are mirrored into a ConfigMap, so the first thing to object is the
// apiserver's 1 MiB ceiling — about the *object*, on a write that is best-effort and therefore
// logged and swallowed. The symptom is a repository or a fleet whose cluster copy silently stops
// being updated, which is the shape the mirror's update-versus-patch bug already produced once.
//
// Both kinds in one test because both call one helper: a cap on one and not the other is exactly
// the drift `checkLibraryText` exists to make impossible.
func TestWhatALibraryObjectSaysAboutItselfIsBounded(t *testing.T) {
	long := strings.Repeat("x", 4*1024+1)

	t.Run("inventory", func(t *testing.T) {
		for field, spec := range map[string]InventorySpec{
			"displayName": {Content: "10.0.0.1\n", DisplayName: long},
			"description": {Content: "10.0.0.1\n", Description: long},
		} {
			err := spec.Validate()
			if err == nil {
				t.Fatalf("an inventory with a %d-byte %s was accepted", len(long), field)
			}
			if !strings.Contains(err.Error(), field) {
				t.Errorf("the refusal does not name %s: %v", field, err)
			}
		}
		// And the ordinary case is untouched: a bound nobody can reach by accident.
		ok := InventorySpec{
			Content: "10.0.0.1\n", DisplayName: "Production edge", Description: "the edge fleet",
		}
		if err := ok.Validate(); err != nil {
			t.Errorf("an ordinary inventory was refused: %v", err)
		}
	})

	t.Run("repository", func(t *testing.T) {
		for field, spec := range map[string]ProjectSpec{
			"displayName": {URL: "https://github.com/acme/infra.git", DisplayName: long},
			"description": {URL: "https://github.com/acme/infra.git", Description: long},
		} {
			err := spec.Validate()
			if err == nil {
				t.Fatalf("a repository with a %d-byte %s was accepted", len(long), field)
			}
			if !strings.Contains(err.Error(), field) {
				t.Errorf("the refusal does not name %s: %v", field, err)
			}
		}
		ok := ProjectSpec{
			URL: "https://github.com/acme/infra.git", DisplayName: "Infrastructure",
			Description: "the infrastructure repository",
		}
		if err := ok.Validate(); err != nil {
			t.Errorf("an ordinary repository was refused: %v", err)
		}
	})
}

func TestASourcedInventoryNeedsARepositoryAndAPathInsideIt(t *testing.T) {
	ok := InventorySpec{Source: &InventorySource{Project: "fleet-playbooks", Path: "inventory/inventory.ini"}}
	if err := ok.Validate(); err != nil {
		t.Errorf("a sourced inventory with no host list of its own is refused: %v", err)
	}
	for _, p := range []string{"", "/etc/hosts", "../x.ini", "inventory/../../x", "inventory/", "a//b"} {
		bad := InventorySpec{Source: &InventorySource{Project: "fleet-playbooks", Path: p}}
		if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "source.path") {
			t.Errorf("path %q: %v, want a refusal on source.path", p, err)
		}
	}
	if err := (&InventorySpec{Source: &InventorySource{Project: "Not A Name", Path: "a.ini"}}).Validate(); err == nil {
		t.Error("a repository name that is no name is accepted")
	}
}
