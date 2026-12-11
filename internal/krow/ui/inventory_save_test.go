package ui

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"krow/internal/krow/model"
)

// The inventory half of the save checks, driven through the function `validate` actually calls.
//
// These exist because of a defect this file is the fix for, and the defect is worth stating: the
// lookup and the coverage check were both written, both tested, and **neither was ever called**.
// `TestEverySaveCheckIsReachedByValidate` did not notice — it walks write.go for functions returning
// `[]model.FieldError` and treats those as the checks validate must call, and both helpers returned a
// single `*model.FieldError`, so they were invisible to it. `go tool staticcheck ./...` found them,
// as dead code, which is the argument for the Definition of Done listing it rather than trusting a
// green suite.
//
// So the two live inside `checkInventory` now, which *is* on validate's list and is therefore
// covered by that AST test. What is left to prove here is that they do their job — the pair being
// reachability plus behaviour, neither of which is worth much alone.

func inventorySaveServer(t *testing.T) (*Server, model.Scope) {
	t.Helper()
	st := scopedStore(t)
	s, _ := contributionServer(t)
	s.Defs = st
	s.Logger = slog.New(slog.DiscardHandler)
	return s, model.AllOrganisations()
}

func addInventory(t *testing.T, s *Server, name, content, knownHosts string) {
	t.Helper()
	_, err := s.Defs.CreateInventory(context.Background(), model.Inventory{
		ObjectMeta: model.ObjectMeta{Name: name, Namespace: testNamespace, Organisation: "acme"},
		Spec:       model.InventorySpec{Content: content, KnownHosts: knownHosts},
	})
	if err != nil {
		t.Fatalf("create inventory %s: %v", name, err)
	}
}

func inventorySpec(ref string) model.DefinitionSpec {
	sp := ansibleSpec()
	sp.InventoryRef = ref
	return sp
}

// TestSavingAgainstAnInventoryThatIsNotRegisteredIsRefused.
//
// Reachable from a stale bookmark, a hand-made POST, a Definition CR, or simply an inventory that was
// deleted between the form being opened and submitted. Refused with the screen that fixes it named,
// because a definition pointing at nothing is a job that runs against ansible's implicit localhost
// and reports success having touched nothing.
func TestSavingAgainstAnInventoryThatIsNotRegisteredIsRefused(t *testing.T) {
	s, scope := inventorySaveServer(t)

	errs := s.checkInventory(context.Background(), inventorySpec("edge-fleet"), scope)
	if len(errs) == 0 {
		t.Fatal("a definition naming an unregistered inventory was accepted")
	}
	for _, want := range []string{"edge-fleet", "Inventories"} {
		if !strings.Contains(errs[0].Message, want) {
			t.Errorf("the refusal does not mention %q: %s", want, errs[0].Message)
		}
	}
	if errs[0].Field != "inventoryRef" {
		t.Errorf("the refusal is on field %q, want inventoryRef — it has to land on the picker", errs[0].Field)
	}
}

// TestSavingAgainstAnUnscannedInventoryIsRefused is the check that was written and never called.
//
// The runtime declares that it verifies host keys — Ansible's descriptor carries a
// `when: inventory-host-keys` contribution — so an inventory with none fails against every host in
// it. Refused at the form, where the fix is one button, rather than inside a pod at 3am.
func TestSavingAgainstAnUnscannedInventoryIsRefused(t *testing.T) {
	s, scope := inventorySaveServer(t)
	addInventory(t, s, "edge-fleet", "edge-01 ansible_host=10.42.7.11\n", "")

	errs := s.checkInventory(context.Background(), inventorySpec("edge-fleet"), scope)
	if len(errs) == 0 {
		t.Fatal("a definition was saved against an inventory with no host keys; every host would " +
			"fail with \"Host key verification failed\" and no screen would say why")
	}
	if !strings.Contains(errs[0].Message, "Scan hosts") {
		t.Errorf("the refusal does not name the control that fixes it: %s", errs[0].Message)
	}
}

// TestSavingAgainstAnInventoryKeyedOnTheAliasIsRefused — the original bug, now caught at the save.
func TestSavingAgainstAnInventoryKeyedOnTheAliasIsRefused(t *testing.T) {
	s, scope := inventorySaveServer(t)
	addInventory(t, s, "edge-fleet",
		"edge-01 ansible_host=10.42.7.11\n",
		"edge-01 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample000000000000000000000001\n")

	errs := s.checkInventory(context.Background(), inventorySpec("edge-fleet"), scope)
	if len(errs) == 0 {
		t.Fatal("an inventory keyed on the alias was accepted; ssh looks up 10.42.7.11")
	}
	if !strings.Contains(errs[0].Message, "10.42.7.11") {
		t.Errorf("the refusal does not name the uncovered address: %s", errs[0].Message)
	}
}

// TestACoveredInventorySaves: the negatives above are worth nothing without this one.
func TestACoveredInventorySaves(t *testing.T) {
	s, scope := inventorySaveServer(t)
	addInventory(t, s, "edge-fleet",
		"edge-01 ansible_host=10.42.7.11\n",
		"10.42.7.11 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample000000000000000000000001\n")

	if errs := s.checkInventory(context.Background(), inventorySpec("edge-fleet"), scope); len(errs) > 0 {
		t.Errorf("a fully covered inventory was refused: %v", errs)
	}
}

// TestAnInventoryOnARuntimeThatTakesNoneIsRefused keeps the older half of this check working: the
// catalog knows which runtimes accept a host list, and model.Validate cannot see the catalog.
func TestAnInventoryOnARuntimeThatTakesNoneIsRefused(t *testing.T) {
	s, scope := inventorySaveServer(t)
	addInventory(t, s, "edge-fleet", "edge-01\n", "edge-01 ssh-ed25519 AAAA01\n")

	sp := inventorySpec("edge-fleet")
	sp.Runtime = model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"}

	errs := s.checkInventory(context.Background(), sp, scope)
	if len(errs) == 0 {
		t.Fatal("an inventory was accepted on a runtime with no way to pass one; the file would be " +
			"mounted and read by nothing")
	}
	if !strings.Contains(errs[0].Message, "does not take an inventory") {
		t.Errorf("the refusal does not say what is wrong: %s", errs[0].Message)
	}
}

// TestAnAnsibleJobWithNoInventoryIsRefused is the regression test for what was found in a real
// cluster on 2026-08-11, and the failure is worth describing exactly because nothing reported it.
//
// A GitOps definition still carried the pre-2026-08-10 `spec.inventory` block. The apiserver prunes
// a field its structural schema does not declare — silently — so what reached krow named no hosts at
// all. It validated. It applied. `status.applied: true`, twelve hosts in git, zero in the cluster,
// and not a word anywhere. Launch it and `ansible-playbook` runs with no `-i`, matches ansible's
// implicit localhost, touches nothing and exits 0: a green run against an empty fleet.
//
// Two lines now stop it, and this is the first. The second is the Inventory CRD, which gives git
// somewhere to declare the fleet again.
func TestAnAnsibleJobWithNoInventoryIsRefused(t *testing.T) {
	s, scope := inventorySaveServer(t)

	sp := ansibleSpec() // an Ansible runtime, and no InventoryRef at all
	errs := s.checkInventory(context.Background(), sp, scope)
	if len(errs) == 0 {
		t.Fatal("an Ansible definition naming no inventory was accepted. It would run against " +
			"ansible's implicit localhost and report success having touched nothing, which is the " +
			"one outcome this product exists to refuse.")
	}
	if errs[0].Field != "inventoryRef" {
		t.Errorf("the refusal is on %q, want inventoryRef", errs[0].Field)
	}
	for _, want := range []string{"implicit localhost", "report success"} {
		if !strings.Contains(errs[0].Message, want) {
			t.Errorf("the refusal does not say what would happen: %s", errs[0].Message)
		}
	}
}

// TestAnExplicitCommandIsTheEscapeForALocalhostPlay.
//
// The refusal above must not be unconditional: `hosts: localhost` is a real pattern. krow does not
// read the code it runs — a rule worth more than this check — so it cannot tell one playbook from
// another, and the author says so by owning argv instead. Anything cleverer here would be krow
// guessing at the contents of a file it has a rule against opening.
func TestAnExplicitCommandIsTheEscapeForALocalhostPlay(t *testing.T) {
	s, scope := inventorySaveServer(t)

	sp := ansibleSpec()
	sp.Command = []string{"ansible-playbook", "site.yml"}
	if errs := s.checkInventory(context.Background(), sp, scope); len(errs) > 0 {
		t.Errorf("a definition with an explicit command was refused for naming no inventory: %v", errs)
	}
}

// TestARuntimeThatTakesNoHostListIsUnaffected: python has no flag to pass an inventory to, so a
// python job naming none is simply a python job.
func TestARuntimeThatTakesNoHostListIsUnaffected(t *testing.T) {
	s, scope := inventorySaveServer(t)

	sp := ansibleSpec()
	sp.Runtime = model.RuntimeSelector{Kind: model.RuntimeCatalog, Ref: "python-3.12"}
	if errs := s.checkInventory(context.Background(), sp, scope); len(errs) > 0 {
		t.Errorf("a runtime that takes no host list was refused for naming none: %v", errs)
	}
}
