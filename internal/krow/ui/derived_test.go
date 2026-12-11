package ui

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"krow/internal/krow/model"
	"krow/internal/krow/port"
)

// Tests for the derived status: what the definition page says about the cluster.
//
// The property under test is the honesty rule, in both directions. A finding must be reported when
// the cluster disagrees with the page — that is the feature — and "could not check" must stay a
// separate answer from "clean", because rendering an unchecked state as a healthy one is how a
// deleted CronJob hides behind a nil inspector.

type stubInspector struct {
	state port.WorkloadState
	err   error
}

func (s stubInspector) CronJobState(context.Context, string, string) (port.WorkloadState, error) {
	return s.state, s.err
}

type stubInventory struct {
	names []string
	err   error
}

func (s stubInventory) List(context.Context, string) ([]port.SecretPresence, error) {
	if s.err != nil {
		return nil, s.err
	}
	var out []port.SecretPresence
	for _, n := range s.names {
		out = append(out, port.SecretPresence{Name: n})
	}
	return out, nil
}

// derivedServer stores one scheduled definition with a secret reference and returns it with the
// hash the store computed — the same value the emitter stamps on the CronJob, which is what makes
// the drift comparison meaningful.
func derivedServer(t *testing.T) (*Server, model.Definition, string) {
	t.Helper()
	st := scopedStore(t)
	d := model.Definition{Spec: minimalSpec()}
	d.Name, d.Namespace = "derived", "krow-jobs"
	d.Spec.Schedule = &model.ScheduleSpec{Cron: "0 3 * * *"}
	d.Spec.SecretRefs = []model.SecretRef{{
		Name: "db", CredentialRef: "reporting-db", SecretName: "krow-cred-reporting-db",
		Key: "password", Target: model.SecretTargetEnv, EnvName: "DB_PASSWORD",
	}}
	created, err := st.Create(t.Context(), d)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	hash, err := st.SpecHashOf(t.Context(), created.UID)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	s := &Server{Logger: slog.New(slog.DiscardHandler), Defs: st}
	return s, created, hash
}

func TestACleanClusterProducesNoFindingsAndNothingUnchecked(t *testing.T) {
	s, d, hash := derivedServer(t)
	s.Inspector = stubInspector{state: port.WorkloadState{Exists: true, SpecHash: hash}}
	s.SecretsPresent = stubInventory{names: []string{"krow-cred-reporting-db"}}

	findings, unchecked := s.derivedStatus(t.Context(), d)
	if len(findings) != 0 || len(unchecked) != 0 {
		t.Errorf("clean state produced findings=%v unchecked=%v", findings, unchecked)
	}
}

func TestAMissingCronJobIsAFindingNotAnError(t *testing.T) {
	s, d, _ := derivedServer(t)
	s.Inspector = stubInspector{state: port.WorkloadState{Exists: false}}
	s.SecretsPresent = stubInventory{names: []string{"krow-cred-reporting-db"}}

	findings, _ := s.derivedStatus(t.Context(), d)
	if len(findings) != 1 || !strings.Contains(findings[0], "nothing will fire") {
		t.Errorf("a deleted CronJob on a scheduled definition must be the finding; got %v", findings)
	}
}

func TestAHashMismatchAndAForeignManagerAreBothReported(t *testing.T) {
	s, d, _ := derivedServer(t)
	s.Inspector = stubInspector{state: port.WorkloadState{
		Exists: true, SpecHash: "sha256:somebody-elses", ForeignManagers: []string{"kubectl-edit"},
	}}
	s.SecretsPresent = stubInventory{names: []string{"krow-cred-reporting-db"}}

	findings, _ := s.derivedStatus(t.Context(), d)
	if len(findings) != 2 {
		t.Fatalf("findings = %v, want the drift and the foreign manager", findings)
	}
	if !strings.Contains(findings[0], "different version") {
		t.Errorf("the drift finding does not say what happened: %q", findings[0])
	}
	if !strings.Contains(findings[1], "kubectl-edit") {
		t.Errorf("the manager finding does not name the writer: %q", findings[1])
	}
}

func TestAMissingSecretNamesTheCredentialAndTheConsequence(t *testing.T) {
	s, d, hash := derivedServer(t)
	s.Inspector = stubInspector{state: port.WorkloadState{Exists: true, SpecHash: hash}}
	s.SecretsPresent = stubInventory{names: []string{}} // the Secret is gone

	findings, _ := s.derivedStatus(t.Context(), d)
	if len(findings) != 1 {
		t.Fatalf("findings = %v, want exactly the missing Secret", findings)
	}
	if !strings.Contains(findings[0], "reporting-db") || !strings.Contains(findings[0], "CreateContainerConfigError") {
		t.Errorf("the finding must name the credential and the failure the next run hits: %q", findings[0])
	}
}

// TestUncheckedIsNeverClean is the rule the whole screen stands on.
func TestUncheckedIsNeverClean(t *testing.T) {
	s, d, _ := derivedServer(t)
	// No inspector, no inventory: nothing checkable was checked.
	findings, unchecked := s.derivedStatus(t.Context(), d)
	if len(findings) != 0 {
		t.Errorf("nothing was checked, yet findings were produced: %v", findings)
	}
	if len(unchecked) != 2 {
		t.Errorf("unchecked = %v, want both the Secrets and the CronJob named as not checked", unchecked)
	}

	// And an inspector that errors is unchecked too — an RBAC refusal is not a clean cluster.
	s.Inspector = stubInspector{err: errors.New("forbidden: grant get on cronjobs")}
	s.SecretsPresent = stubInventory{err: errors.New("forbidden: grant list on secrets")}
	findings, unchecked = s.derivedStatus(t.Context(), d)
	if len(findings) != 0 || len(unchecked) != 2 {
		t.Errorf("errors must read as unchecked, never as findings or as clean: findings=%v unchecked=%v",
			findings, unchecked)
	}
	for _, u := range unchecked {
		if !strings.Contains(u, "forbidden") {
			t.Errorf("the unchecked line does not carry the reason: %q", u)
		}
	}
}

// TestAnOnDemandDefinitionChecksOnlyItsSecrets: there is no standing workload to verify, and
// reporting "the CronJob is missing" for a job that never had one would be a false alarm teaching
// people to ignore the true ones.
func TestAnOnDemandDefinitionChecksOnlyItsSecrets(t *testing.T) {
	s, d, _ := derivedServer(t)
	d.Spec.Schedule = nil
	s.SecretsPresent = stubInventory{names: []string{"krow-cred-reporting-db"}}
	// No inspector at all: for an on-demand definition that must not matter.

	findings, unchecked := s.derivedStatus(t.Context(), d)
	if len(findings) != 0 || len(unchecked) != 0 {
		t.Errorf("on-demand with intact secrets: findings=%v unchecked=%v, want none", findings, unchecked)
	}
}

// Audit SEC-19: with network policies on, the page says the egress mode is enforced — so a scheduled
// job whose NetworkPolicy is not in the cluster is a finding, a policy that could not be read is
// unchecked, and with policies off the absence is expected and says nothing.
func TestAMissingNetworkPolicyIsAFindingOnlyWhenPoliciesAreOn(t *testing.T) {
	s, d, hash := derivedServer(t)
	s.SecretsPresent = stubInventory{names: []string{"krow-cred-reporting-db"}}

	s.Inspector = stubInspector{state: port.WorkloadState{Exists: true, SpecHash: hash}}
	if findings, unchecked := s.derivedStatus(t.Context(), d); len(findings) != 0 || len(unchecked) != 0 {
		t.Fatalf("policies off: a missing policy is expected, got findings=%v unchecked=%v", findings, unchecked)
	}

	s.JobNetworkPolicies = true
	findings, _ := s.derivedStatus(t.Context(), d)
	if !slices.Contains(findings, networkPolicyMissing) {
		t.Errorf("policies on and no NetworkPolicy: want the finding, got %v", findings)
	}

	s.Inspector = stubInspector{state: port.WorkloadState{Exists: true, SpecHash: hash, NetworkPolicy: true}}
	if findings, unchecked := s.derivedStatus(t.Context(), d); len(findings) != 0 || len(unchecked) != 0 {
		t.Errorf("policies on and present: want clean, got findings=%v unchecked=%v", findings, unchecked)
	}

	s.Inspector = stubInspector{state: port.WorkloadState{Exists: true, SpecHash: hash, NetworkPolicyErr: "forbidden"}}
	findings, unchecked := s.derivedStatus(t.Context(), d)
	if len(findings) != 0 || len(unchecked) != 1 || !strings.Contains(unchecked[0], "NetworkPolicy") {
		t.Errorf("an unreadable policy must be unchecked, never absent: findings=%v unchecked=%v", findings, unchecked)
	}
}

// The egress line is rewritten when the policy is missing: it is the sentence somebody auditing the
// job's network reads, and it must not say "dns-only" over a job the cluster does not restrict.
func TestTheEgressLineSaysNotEnforcedWhenThePolicyIsMissing(t *testing.T) {
	_, d, _ := derivedServer(t)
	detail := buildDefinitionDetail(d, DefinitionRow{}, true)
	detail.markPolicyMissing(d.Spec)
	for _, kv := range detail.Resources {
		if kv.Key == "Egress" && !strings.Contains(kv.Value, "not enforced: the NetworkPolicy is missing") {
			t.Errorf("egress line = %q", kv.Value)
		}
	}
}

// A job with no schedule whose CronJob is still installed: it keeps firing whatever the page says, so
// it is drift. Absent is the ordinary case and says nothing.
func TestACronJobLeftUnderAnOnDemandJobIsDrift(t *testing.T) {
	s, d, _ := derivedServer(t)
	d.Spec.Schedule = nil
	s.SecretsPresent = stubInventory{names: []string{"krow-cred-reporting-db"}}

	s.Inspector = stubInspector{state: port.WorkloadState{Exists: true}}
	findings, _ := s.derivedStatus(t.Context(), d)
	if !slices.Contains(findings, cronJobWithoutSchedule) {
		t.Errorf("a CronJob left under an on-demand job is not reported: %v", findings)
	}

	s.Inspector = stubInspector{state: port.WorkloadState{Exists: false}}
	if findings, unchecked := s.derivedStatus(t.Context(), d); len(findings) != 0 || len(unchecked) != 0 {
		t.Errorf("no CronJob for an on-demand job is the ordinary case: findings=%v unchecked=%v", findings, unchecked)
	}
}
