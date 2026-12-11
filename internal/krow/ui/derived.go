package ui

import (
	"context"
	"fmt"

	"krow/internal/krow/model"
)

// networkPolicyMissing is the finding for a scheduled job whose NetworkPolicy is not in the cluster. A
// constant because the page also rewrites its egress line when it is present — the two must not drift.
const networkPolicyMissing = "network policies are on, but this job's NetworkPolicy is not in the cluster — " +
	"its egress is whatever the namespace allows, not what this page records. It was most likely applied " +
	"before --job-network-policies was turned on. Save the template to re-apply it."

// cronJobWithoutSchedule is the finding for an on-demand job whose CronJob is still installed.
const cronJobWithoutSchedule = "this job has no schedule, but its CronJob is still in the cluster and keeps " +
	"firing. Save the template to remove it — runs already started are not affected."

// The definition page's derived status: what the cluster holds versus what this page shows,
// recomputed on every read and never stored.
//
// Each finding here is a failure that is otherwise discovered at the worst possible time. A Secret
// deleted after a job referenced it is discovered by a pod stuck in CreateContainerConfigError at
// 03:00; a CronJob deleted by hand is discovered by the report that never arrived; a hash mismatch
// is discovered by a run whose behaviour matches nothing in the UI. All three are one cheap read
// ahead of time, so the page does the read.
//
// The honesty rule is the dashboard's: **"could not check" is its own answer and must never render
// as "clean".** A nil inspector, a nil inventory, an RBAC refusal — each one is reported as the
// check that did not happen, because the difference between "no drift" and "no idea" is the whole
// value of the screen.
func (s *Server) derivedStatus(ctx context.Context, d model.Definition) (findings, unchecked []string) {
	// Referenced Secrets first: checkable even with no workload inspector, and the sharpest
	// failure of the three — a missing Secret blocks the pod for ever.
	type ref struct{ credential, secret string }
	var wanted []ref
	for _, r := range d.Spec.SecretRefs {
		if r.SecretName != "" {
			wanted = append(wanted, ref{r.CredentialRef, r.SecretName})
		}
	}
	if g := d.Spec.Code.Git; g != nil && g.CredentialsSecret != "" {
		wanted = append(wanted, ref{g.CredentialRef, g.CredentialsSecret})
	}
	if len(wanted) > 0 {
		switch {
		case s.SecretsPresent == nil:
			unchecked = append(unchecked, "whether the referenced Secrets still exist")
		default:
			present, err := s.SecretsPresent.List(ctx, d.Namespace)
			if err != nil {
				unchecked = append(unchecked, "whether the referenced Secrets still exist ("+err.Error()+")")
				break
			}
			have := map[string]bool{}
			for _, p := range present {
				have[p.Name] = true
			}
			for _, w := range wanted {
				if !have[w.secret] {
					findings = append(findings, fmt.Sprintf(
						"references credential %q whose Secret %q no longer exists — the next run's pod "+
							"will sit in CreateContainerConfigError until its deadline. Re-register the "+
							"credential on the Credentials screen, or remove the reference.", w.credential, w.secret))
				}
			}
		}
	}

	// The workload, for scheduled definitions only: an on-demand Job is transient, but the CronJob
	// is standing configuration the product claims is installed — so the claim gets verified.
	if d.Spec.Schedule == nil {
		// On demand only — so a CronJob under this job's name is one that should be gone: a schedule
		// removed before krow deleted CronJobs on unschedule, or an apply that did not complete. It keeps
		// firing whatever this page says, which is the one thing worth a read here.
		if s.Inspector != nil {
			if state, err := s.Inspector.CronJobState(ctx, d.Namespace, model.EmittedNamePrefix+d.Name); err == nil && state.Exists {
				findings = append(findings, cronJobWithoutSchedule)
			}
		}
		return findings, unchecked
	}
	if s.Inspector == nil {
		return findings, append(unchecked, "whether the CronJob in the cluster matches this job")
	}
	state, err := s.Inspector.CronJobState(ctx, d.Namespace, model.EmittedNamePrefix+d.Name)
	if err != nil {
		return findings, append(unchecked,
			"whether the CronJob in the cluster matches this job ("+err.Error()+")")
	}
	if !state.Exists {
		return append(findings,
			"this job is scheduled, but its CronJob is not in the cluster — nothing will fire. "+
				"Save the template to re-apply it."), unchecked
	}

	storedHash, err := s.Defs.SpecHashOf(ctx, d.UID)
	switch {
	case err != nil:
		unchecked = append(unchecked, "the stored spec hash ("+err.Error()+")")
	case state.SpecHash == "":
		findings = append(findings,
			"the CronJob in the cluster carries no krow spec-hash annotation, so it was not applied "+
				"by krow — or the annotation was stripped. Save to re-apply and re-stamp it.")
	case state.SpecHash != storedHash:
		findings = append(findings,
			"the CronJob in the cluster was emitted from a different version of this job — "+
				"someone changed it directly, or an apply did not complete. What actually runs is not "+
				"what this page shows; Save to re-apply this version.")
	}
	// The NetworkPolicy, when this instance emits one: the page's egress line says the mode is
	// enforced, and that sentence needs the object that enforces it (audit SEC-19).
	if s.JobNetworkPolicies {
		switch {
		case state.NetworkPolicyErr != "":
			unchecked = append(unchecked, "whether the job's NetworkPolicy exists ("+state.NetworkPolicyErr+")")
		case !state.NetworkPolicy:
			findings = append(findings, networkPolicyMissing)
		}
	}
	for _, m := range state.ForeignManagers {
		findings = append(findings, fmt.Sprintf(
			"the CronJob's spec has also been written by %q. krow applies with its own field manager, "+
				"so the next save will overwrite whatever that writer changed — if their change matters, "+
				"it belongs in this job.", m))
	}
	return findings, unchecked
}
