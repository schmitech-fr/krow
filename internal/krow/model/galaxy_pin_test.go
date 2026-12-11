package model_test

import (
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// READY_2_PROD §5: the reproducibility contradiction.
//
// Every image krow emits is pinned by digest, and there is a test for it. Then an init container
// installed, at every run, whatever the author had typed — so the content of a run was decided afresh
// by galaxy.ansible.com, for a five-minute cron, every five minutes. Signing that image would have
// been signing a container whose effective content is not in the container.
//
// The refusal is at authoring, where the fix is one edit, rather than at apply, where it would be a
// save that succeeded and a job that could not start.

func galaxySpec(requirements ...string) model.DefinitionSpec {
	sp := model.DefinitionSpec{
		Code: model.CodeSource{
			Kind:    model.CodeSourceSnippet,
			Snippet: &model.SnippetSource{Filename: "site.yml", Content: "- hosts: all\n"},
		},
		Runtime: model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "ansible-2.21"},
		Dependencies: model.DependencySpec{
			Manager:      model.DependencyManagerGalaxy,
			Requirements: requirements,
		},
	}
	sp.Defaults()
	return sp
}

func TestAnUnpinnedCollectionIsRefused(t *testing.T) {
	cases := []struct {
		name        string
		requirement string
		// mentions is what the message has to say, because the fix differs per mistake.
		mentions string
	}{
		{name: "no version at all", requirement: "community.general", mentions: "no version"},
		{name: "a lower bound", requirement: "community.general:>=8.0.0", mentions: "range"},
		{name: "a range", requirement: "community.general:>=8.0.0,<9.0.0", mentions: "range"},
		{name: "a wildcard", requirement: "community.general:8.*", mentions: "range"},
		{
			name: "a bare version, which galaxy reads as a minimum and a human reads as a pin",
			// The nastiest of the four: it looks pinned and is not, so it would have been the one
			// that shipped.
			requirement: "community.general:8.6.0", mentions: "not an exact pin",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sp := galaxySpec(tc.requirement)
			err := sp.Validate()
			if err == nil {
				t.Fatalf("%q was accepted; every run would install whatever Galaxy served that day",
					tc.requirement)
			}
			if !strings.Contains(err.Error(), tc.mentions) {
				t.Errorf("the refusal does not say %q: %v", tc.mentions, err)
			}
			if !strings.Contains(err.Error(), ":==") {
				t.Errorf("the refusal does not show the form that would work: %v", err)
			}
		})
	}
}

func TestAPinnedCollectionIsAccepted(t *testing.T) {
	for _, req := range []string{
		"community.general:==8.6.0",
		"ansible.posix:==1.5.4",
		// Pre-release and build metadata are versions too; refusing them would be refusing a real
		// pin for looking unusual.
		"my_namespace.my_collection:==2.0.0-rc1",
	} {
		sp := galaxySpec(req)
		if err := sp.Validate(); err != nil {
			t.Errorf("%q was refused: %v", req, err)
		}
	}
}

// TestTheOtherManagersAreNotAffected.
//
// Galaxy is enforced first because it is the one with no cache — the descriptor says so out loud,
// "installing *is* the download" — and because Ansible is the runtime the supply-chain work is about
// to sign. pip and the rest are on the same road; widening the rule to them is a one-line change to
// validateDependencies, and this test is what says the widening has not happened by accident.
func TestTheOtherManagersAreNotAffected(t *testing.T) {
	sp := galaxySpec()
	sp.Dependencies = model.DependencySpec{
		Manager:      model.DependencyManagerPip,
		Requirements: []string{"requests"},
	}
	if err := sp.Validate(); err != nil {
		t.Errorf("an unpinned pip requirement was refused; only galaxy is enforced today: %v", err)
	}
}

// TestTheInstallerOutputBecomesTheDependencyList: the other half of §5.
//
// Pinning the declaration is not the whole answer. A pinned collection still pulls in its own
// requirements at whatever version they allowed, and that set appears in no definition anywhere —
// so "which code ran on 12 March" needs what the installer actually reported.
func TestTheInstallerOutputBecomesTheDependencyList(t *testing.T) {
	// The pattern catalog/ansible-2.21.yaml ships.
	p, err := model.NewPackageParser(
		`^Installing '(?P<name>[a-z0-9_]+\.[a-z0-9_]+):(?P<version>[^']+)' to `)
	if err != nil {
		t.Fatalf("compile the shipped pattern: %v", err)
	}
	for line := range strings.SplitSeq(`Starting galaxy collection install process
Process install dependency map
Starting collection install process
Installing 'community.general:8.6.0' to '/collections/ansible_collections/community/general'
Installing 'ansible.posix:1.5.4' to '/collections/ansible_collections/ansible/posix'
Installing 'community.general:8.6.0' to '/collections/ansible_collections/community/general'
community.general:8.6.0 was installed successfully`, "\n") {
		p.Feed(line)
	}

	got := p.Packages()
	if len(got) != 2 {
		t.Fatalf("read %d packages, want 2 (the repeat must not double): %+v", len(got), got)
	}
	if got[0].Name != "community.general" || got[0].Version != "8.6.0" {
		t.Errorf("first = %+v, want community.general 8.6.0", got[0])
	}
	if got[1].Name != "ansible.posix" || got[1].Version != "1.5.4" {
		t.Errorf("second = %+v, want ansible.posix 1.5.4 — the transitive set is the point", got[1])
	}
}

// TestAPatternWithoutBothGroupsIsRefused: a descriptor that named only one of them would produce a
// list of names with no versions, which answers nothing and looks like it does.
func TestAPatternWithoutBothGroupsIsRefused(t *testing.T) {
	for _, pattern := range []string{
		`^Installing '(?P<name>[^']+)'`,
		`^Installing ':(?P<version>[^']+)'`,
		`^Installing '(?P<name>[^:]+):(?P<release>[^']+)'`,
	} {
		if _, err := model.NewPackageParser(pattern); err == nil {
			t.Errorf("%q was accepted; it cannot produce a name and a version", pattern)
		}
	}
}
