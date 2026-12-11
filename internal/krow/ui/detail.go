package ui

import (
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"krow/internal/archive"
	"krow/internal/krow/model"
)

// buildDefinitionDetail flattens a definition into everything the page displays.
//
// Note what it does not do: it never reaches for a cluster, a clock or a database.
// The page is a pure function of the definition plus the archive rows the handler
// already fetched, which is what makes it renderable in the demo with no cluster.
func buildDefinitionDetail(d model.Definition, row DefinitionRow, policies bool) DefinitionDetail {
	sp := d.Spec
	detail := DefinitionDetail{
		Row:         row,
		Definition:  d,
		CodeKind:    string(sp.Code.Kind),
		RuntimeKind: string(sp.Runtime.Kind),
		RuntimeRef:  firstNonEmpty(sp.Runtime.Ref, sp.Runtime.Image),
	}

	switch sp.Code.Kind {
	case model.CodeSourceSnippet:
		if sp.Code.Snippet != nil {
			detail.CodeFilename = sp.Code.Snippet.Filename
			detail.CodeBody = sp.Code.Snippet.Content
		}
	case model.CodeSourceGit:
		if g := sp.Code.Git; g != nil {
			detail.GitURL = g.URL
			detail.GitRevision = g.Revision
			// Joined carefully: with no subdirectory this used to print "/run.py", which
			// says the file is at the filesystem root rather than at the repository's.
			detail.GitPath = repoPath(g.Path, g.Entrypoint)
			// Provenance, shown because it is the answer to "where did this URL come
			// from" and because it is what the library consults before letting anyone
			// forget the credential.
			detail.GitProject = g.ProjectRef
			detail.GitCredential = g.CredentialRef
			detail.GitSecret = g.CredentialsSecret
		}
	}

	if len(sp.Command) > 0 || len(sp.Args) > 0 {
		detail.Command = strings.Join(append(append([]string{}, sp.Command...), sp.Args...), " ")
	}
	detail.Dependencies = sp.Dependencies.Requirements
	detail.Inventory = sp.InventoryRef

	for _, p := range sp.Parameters {
		detail.Parameters = append(detail.Parameters, ParameterView{
			Name: p.Name, Type: string(p.Type), Default: p.Default,
			Description: p.Description, Required: p.Required,
			Options: strings.Join(p.Options, ", "),
		})
	}
	for _, r := range sp.SecretRefs {
		detail.SecretRefs = append(detail.SecretRefs, SecretRefView{
			Name: r.Name, Credential: r.CredentialRef, Secret: r.SecretName, Key: r.Key,
			Target:      string(r.Target),
			Destination: firstNonEmpty(r.EnvName, r.MountPath),
		})
	}
	for _, e := range sp.Env {
		detail.EnvVars = append(detail.EnvVars, KV{Key: e.Name, Value: e.Value})
	}

	// On the view as well as passed to egressLabel: two places on this page describe the job's network
	// and both have to say the same thing. The inventory sentence used to assert a policy that was not
	// emitted.
	detail.NetworkPolicies = policies
	detail.Policy = policyRows(sp)
	detail.Resources = []KV{
		{Key: "CPU request", Value: sp.Resources.CPURequest},
		{Key: "CPU limit", Value: sp.Resources.CPULimit},
		{Key: "Memory request", Value: sp.Resources.MemoryRequest},
		{Key: "Memory limit", Value: sp.Resources.MemoryLimit},
		{Key: "ServiceAccount", Value: sp.ServiceAccountName},
		{Key: "Egress", Value: egressLabel(sp, policies)},
	}
	detail.Placement = sp.Placement
	return detail
}

// markPolicyMissing restates the egress line for a job whose NetworkPolicy the cluster does not hold:
// the mode as recorded, and not enforced — the same wording as policies off, with the other reason.
func (d *DefinitionDetail) markPolicyMissing(sp model.DefinitionSpec) {
	for i, kv := range d.Resources {
		if kv.Key == "Egress" {
			d.Resources[i].Value = string(sp.Network.EgressMode) + " (recorded, not enforced: the " +
				"NetworkPolicy is missing from the cluster — save to re-apply)"
		}
	}
}

// egressLabel names what the emitted policy actually admits, which is more than the stored mode in
// two cases and this line must not under-report either.
//
// The legacy "deny-all" reads as the DNS floor it now is — a screen printing "deny-all" above a
// policy that admits port 53 would report a strictness the cluster does not enforce. And declared
// packages open 443 whatever the mode says, so a job that declares any gets that stated here, with
// the reason, because this row is where somebody auditing a job's network reads what it can reach.
//
// `policies` is the instance flag, Server.JobNetworkPolicies: whether a NetworkPolicy is emitted for
// jobs at all. Whether this job's policy is in the cluster is checked separately, by the derived status,
// and markPolicyMissing restates this line when it is not.
//
// With it false no NetworkPolicy is emitted at all and the stored mode enforces nothing. Saying
// "dns-only" there would be the worst line on any screen in this product: a security control
// reported as active over a job whose egress is whatever the namespace allows. So the mode is still
// shown, because it is what the definition says and it will apply the day policies are turned on —
// but as *recorded* rather than as *enforced*, and the sentence names the flag that turns them on.
func egressLabel(sp model.DefinitionSpec, policies bool) string {
	if !policies {
		return string(sp.Network.EgressMode) + " (recorded, not enforced: no NetworkPolicy is " +
			"emitted for this job — see --job-network-policies)"
	}
	base := string(sp.Network.EgressMode)
	switch sp.Network.EgressMode {
	case model.EgressDenyAll:
		base = "dns-only (saved as deny-all before DNS became the floor)"
	case model.EgressHTTPS:
		return "dns + https (443) to public addresses"
	case model.EgressAllow:
		return base
	}
	if len(sp.Dependencies.Requirements) > 0 {
		base += " + https (443) for the declared packages"
	}
	if sp.InventoryRef != "" {
		base += " + ssh (22) to the inventory hosts"
	}
	return base
}

// repoPath joins the repository subdirectory and the entrypoint into the path a reader would
// recognise, with neither a leading nor a doubled slash when either half is empty.
func repoPath(dir, entrypoint string) string {
	dir = strings.Trim(dir, "/")
	entrypoint = strings.TrimPrefix(entrypoint, "/")
	switch {
	case dir == "":
		return entrypoint
	case entrypoint == "":
		return dir
	default:
		return dir + "/" + entrypoint
	}
}

func policyRows(sp model.DefinitionSpec) []KV {
	out := []KV{{Key: "Schedule", Value: describeSchedule(sp.Schedule)}}
	if sp.Schedule != nil {
		out = append(out, KV{Key: "Concurrency", Value: string(sp.Schedule.ConcurrencyPolicy)})
		if sp.Schedule.StartingDeadlineSeconds != nil {
			out = append(out, KV{Key: "Starting deadline",
				Value: shortDuration(time.Duration(*sp.Schedule.StartingDeadlineSeconds) * time.Second)})
		}
	}
	if sp.Execution.BackoffLimit != nil {
		out = append(out, KV{Key: "Backoff limit", Value: fmt.Sprintf("%d", *sp.Execution.BackoffLimit)})
	}
	if sp.Execution.ActiveDeadlineSeconds != nil {
		out = append(out, KV{Key: "Active deadline",
			Value: shortDuration(time.Duration(*sp.Execution.ActiveDeadlineSeconds) * time.Second)})
	}
	if sp.Execution.TTLSecondsAfterFinished != nil {
		out = append(out, KV{Key: "TTL after finished",
			Value: shortDuration(time.Duration(*sp.Execution.TTLSecondsAfterFinished) * time.Second)})
	}
	// The trigger, beside the schedule because they answer one question between them: when does this
	// run. A row only when it is configured, so every definition that has never had a trigger reads
	// exactly as it did before this existed.
	if sp.Trigger.Configured() {
		out = append(out, KV{Key: "Forge trigger", Value: describeTrigger(sp.Trigger)})
	}
	return out
}

// describeTrigger says what a trigger accepts, in one line.
//
// The followRef half is stated first and in full, because it is the part that changes what the job
// *is*: everything else here filters when an already-pinned job runs, and that one hands the choice of
// code to whoever can push. A row reading "push on main" while the commit came from a stranger's
// branch would be the misleading-but-true failure this product works hardest to avoid.
func describeTrigger(t model.TriggerSpec) string {
	events, refs := "any event", "any ref"
	if len(t.Events) > 0 {
		events = strings.Join(t.Events, ", ")
	}
	if len(t.Refs) > 0 {
		refs = strings.Join(t.Refs, ", ")
	}
	out := events + " on " + refs
	if t.FollowRef {
		return out + " — runs the delivery's own commit, so whoever can push chooses the code"
	}
	return out + " — runs this job's pinned revision"
}

// buildExecutionDetail flattens one archived occurrence.
func buildExecutionDetail(e archive.Execution) ExecutionDetail {
	detail := ExecutionDetail{
		Row:        NewExecutionRow(e),
		Namespace:  e.Namespace,
		Workload:   e.WorkloadKind + "/" + e.WorkloadName,
		Job:        e.JobName,
		Node:       firstNonEmpty(e.NodeName, "—"),
		Image:      firstNonEmpty(e.ImageRequested, "—"),
		Digest:     firstNonEmpty(e.ImageDigest, "—"),
		SpecHash:   firstNonEmpty(e.SpecHash, "—"),
		Archived:   e.ArchivedAt.Format("2006-01-02 15:04:05 MST"),
		Reason:     e.Reason,
		Message:    e.Message,
		SourceName: firstNonEmpty(e.SourceName, "(unowned)"),
		Revision:   e.GitRevision,
	}
	if e.SourceKind == archive.SourceKindDefinition {
		detail.SourceID = e.SourceKey
	}
	if e.SourceKind == archive.SourceKindObserved && e.ExternalRunName != "" {
		detail.RunName, detail.RunURL = e.ExternalRunName, e.ExternalRunURL
	}
	if e.ScheduledFor != nil {
		detail.Scheduled = e.ScheduledFor.Format("2006-01-02 15:04:05 MST")
	}
	for _, p := range e.Parameters {
		detail.Parameters = append(detail.Parameters, KV{Key: p.Name, Value: p.Value})
	}
	for _, o := range e.Options {
		detail.Options = append(detail.Options, KV{Key: o.Name, Value: o.Value})
	}
	for _, d := range e.Dependencies {
		detail.Dependencies = append(detail.Dependencies, KV{Key: d.Name, Value: d.Version})
	}
	detail.Hosts = newHostSummary(e.HostResults)
	return detail
}

// ExpectsHosts reports whether the Hosts section belongs on this page at all.
//
// Three states, not two, and conflating the first two is what made the section noise. A Python job
// has no hosts and the question does not apply — a card answering "not applicable" is a card that
// should not have been rendered. A play that *should* have printed a recap and did not is a
// different thing entirely: there the absence is the finding, and "—" with an explanation is the
// honest rendering.
//
//	rows present      the table
//	none, but the runtime declares a summary   "—", and why
//	none, and it declares none                 nothing at all
//
// The third case also catches an archived run whose definition has since been deleted: krow can no
// longer tell which runtime produced it, so it says nothing rather than guessing. Storing the
// runtime on the archive row would answer that, and it is a column for a rare case — the run's
// output is still there, which is what somebody looking at an old deleted job actually wants.
func (d ExecutionDetail) ExpectsHosts() bool { return d.Hosts != nil || d.RuntimeSummarises }

// newHostSummary builds the per-host table, and decides which columns it has.
//
// A column is shown only when some host has a non-zero value in it. That is not tidiness: a table
// with `rescued` and `ignored` at zero on every row is four columns of noise in front of the two
// numbers a reader is looking for, and the ones that matter — unreachable and failed — are then the
// ones that scroll off a narrow screen. ok and changed are always shown, because "nothing changed" is
// itself the answer to the question a convergence run asks.
//
// Nil in, nil out. The run page then says the runtime printed no summary, which is the case a play
// killed by activeDeadlineSeconds produces — and rendering zeros there would be a statement the log
// does not support.
//
// Rows are reordered: unreachable hosts first, then failed ones, then the rest in the order the
// runtime printed them. The printed order is alphabetical for Ansible, which puts the one failed
// host wherever its name falls — row 3 of 11 here, row 140 of 200 on a fleet. The sort is stable so
// that within each group the order is still the log's, and a reader comparing table and log finds
// the same sequence.
func newHostSummary(results []archive.HostResult) *HostSummary {
	if len(results) == 0 {
		return nil
	}
	s := &HostSummary{Rows: make([]HostResultRow, 0, len(results))}
	for _, r := range results {
		s.Rows = append(s.Rows, HostResultRow{
			Host: r.Host, OK: r.OK, Changed: r.Changed, Unreachable: r.Unreachable,
			Failed: r.Failed, Skipped: r.Skipped, Rescued: r.Rescued, Ignored: r.Ignored,
			// One host's verdict, for the row's colour. Derived here rather than in the template so
			// the ordering of the three cases is written down once: unreachable beats failed beats
			// changed, because "krow could not even connect" and "a task failed" are different
			// problems with different fixes and the first hides the second.
			Outcome: hostOutcome(r),
		})
		s.Unreachable += r.Unreachable
		s.Failed += r.Failed
		s.Changed += r.Changed
		s.HasSkipped = s.HasSkipped || r.Skipped > 0
		s.HasRescued = s.HasRescued || r.Rescued > 0
		s.HasIgnored = s.HasIgnored || r.Ignored > 0
	}
	slices.SortStableFunc(s.Rows, func(a, b HostResultRow) int {
		return outcomeRank(a.Outcome) - outcomeRank(b.Outcome)
	})
	for _, r := range s.Rows {
		switch r.Outcome {
		case "unreachable":
			s.UnreachableHosts = append(s.UnreachableHosts, r.Host)
		case "failed":
			s.FailedHosts = append(s.FailedHosts, r.Host)
		}
	}
	return s
}

// outcomeRank orders the table: what needs a person first. changed and ok share a rank on purpose —
// splitting them would scatter the converged hosts, and "changed" is the expected result of a
// convergence run, not a problem.
func outcomeRank(outcome string) int {
	switch outcome {
	case "unreachable":
		return 0
	case "failed":
		return 1
	}
	return 2
}

func hostOutcome(r archive.HostResult) string {
	switch {
	case r.Unreachable > 0:
		return "unreachable"
	case r.Failed > 0:
		return "failed"
	case r.Changed > 0:
		return "changed"
	default:
		return "ok"
	}
}

// fsSub is fs.Sub, wrapped so the caller gets a message naming the directory.
func fsSub(fsys fs.FS, dir string) (fs.FS, error) {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("open embedded dir %s: %w", dir, err)
	}
	return sub, nil
}

// splitNote separates a value from the parenthesised note some carry ("dns-only (recorded, not
// enforced: …)"), so the screen shows the value and keeps the note for its tooltip.
func splitNote(v string) (string, string) {
	i := strings.Index(v, " (")
	if i < 0 || !strings.HasSuffix(v, ")") {
		return v, ""
	}
	return v[:i], v[i+2 : len(v)-1]
}
