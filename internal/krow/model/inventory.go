package model

import (
	"fmt"
	"net/netip"
	"strings"
	"time"
)

// Inventory is a registered host list: the file a play runs against, and the host keys that verify
// the machines in it.
//
// A library object beside Project and Credential, rather than a block pasted into each definition,
// and the reason is the one thing this product got wrong twice. Verifying a host key needs two
// facts that were never in the same place: the addresses ssh will *connect to*, which only the
// inventory knows, and the keys those addresses present. They used to live in a credential's
// Secret, which krow writes and can never read back — so a file keyed on `edge-01` when the play
// connects to `10.42.7.11` was correct in every visible way and failed against every host, and no
// screen could say why. Twice, from the same install, with the documentation followed exactly.
//
// Putting both here removes the asymmetry rather than working around it. The addresses come out of
// Content by the same parser the NetworkPolicy stands on, so what is scanned is what is connected
// to; and KnownHosts is public by construction — every client is handed a host key on connect — so
// it lives in a ConfigMap krow can read back and show. Coverage stops being a fact derived at the
// boundary and stored on trust, and becomes a question answerable at any moment from two files.
//
// What this deliberately does not do is hold anything secret. The SSH identity a play logs in with
// is still a Credential; this object is the list of doors, never the key.
type Inventory struct {
	ObjectMeta `json:"metadata"`

	Spec InventorySpec `json:"spec"`

	// ScannedAt is when the host keys were last fetched, or nil for a file that was pasted or has
	// never been scanned.
	//
	// Outside Spec on purpose. Spec is what somebody declared and is what reaches the ConfigMap;
	// this is a fact about how the object came to be, in the same category as CreationTimestamp.
	// Shown and never enforced: how stale a scan may be is a judgement about a fleet krow knows
	// nothing about, and an expiry invented here would refuse jobs on an arbitrary number.
	ScannedAt *time.Time `json:"scannedAt,omitempty"`
}

// InventorySpec is the host list a job runs against — Ansible's inventory, carried as the file the
// author would have written, not as a krow-invented structure — plus the host keys for it.
//
// The resolved addresses that end up in the NetworkPolicy are deliberately NOT stored: they would
// have to be refreshed to stay true, and a stale address in a policy is a play that times out
// against a host nobody moved. Resolution happens at apply time, from Content, every time — see
// apply.inventoryAddrs — so the policy follows the hosts.
type InventorySpec struct {
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`

	// Content is the inventory file as pasted: INI-style, where a plain list of hostnames — one
	// per line — is already valid. Materialised as an immutable ConfigMap and mounted read-only.
	Content string `json:"content"`

	// KnownHosts is the host key file, in `ssh-keyscan` format, keyed on the addresses Content
	// connects to. Produced by scanning rather than pasted — see keyscan — though a paste is still
	// accepted, because an install with no egress from krow to its own fleet has no other way.
	//
	// Not a secret and not stored as one. It goes in the same ConfigMap as Content, which is what
	// lets every screen show it, diff it against the hosts, and say precisely which machine is not
	// covered. A pasted file is checked with KnownHostsProblem at the boundary for the same reason
	// it always was; the difference is that it can also be checked afterwards.
	KnownHosts string `json:"knownHosts,omitempty"`
	// Source takes the host list from a file in a library repository instead of Content, as AWX's
	// inventory source from a project. The repository's sync Job reads the file at the repository's
	// revision and writes it beside its host_vars and group_vars (repovars); krow reads it from there,
	// and Content stays empty. KnownHosts is still this object's: a host key is verified here, never
	// taken from the repository it would be verifying.
	Source *InventorySource `json:"source,omitempty"`
	// Synced is the file Source names, as the last sync read it. Filled on every read from the sync's
	// ConfigMap, never stored and never declared: it is the repository's, not this object's.
	Synced *SyncedInventory `json:"-"`
}

// InventorySource is where a repository-sourced inventory comes from.
type InventorySource struct {
	// Project names the library repository.
	Project string `json:"project"`
	// Path is the inventory file, relative to the repository's root: INI, or YAML (.yml, .yaml).
	Path string `json:"path"`
}

// SyncedInventory is a repository-sourced inventory as its last sync read it.
type SyncedInventory struct {
	// Commit is the commit the sync checked out.
	Commit string
	// File is the file as it is in the repository: what a job mounts and Ansible reads.
	File string
	// YAML is true for a YAML inventory, which a job must mount under a .yml name for Ansible's yaml
	// plugin to take it.
	YAML bool
	// Error is why the sync could not use the file (missing, too large, unreadable); File is then empty.
	Error string
}

// InventoryFileName is the name a job mounts the host list under.
func (s *InventorySpec) InventoryFileName() string {
	if s.Synced != nil && s.Synced.YAML {
		return "hosts.yml"
	}
	return "hosts"
}

// HostFile is the file a job mounts: the synced file for a repository-sourced inventory, else Content.
// For a YAML file, Content holds its INI view (hosts, ansible_host, groups) and is what every parser
// here reads; the job is given the original.
func (s *InventorySpec) HostFile() string {
	if s.Synced != nil {
		return s.Synced.File
	}
	return s.Content
}

// SourcedFrom reports whether the inventory takes its hosts from project.
func (s *InventorySpec) SourcedFrom(project string) bool {
	return s.Source != nil && s.Source.Project == project
}

// maxInventoryBytes bounds the pasted inventory. Far below the ConfigMap ceiling on purpose: an
// inventory is a list of hosts, and something approaching a megabyte of one is a generated artefact
// that belongs in git, referenced through a repository source.
const maxInventoryBytes = 64 * 1024

// Validate checks an inventory. Same one-pass, per-field shape as ProjectSpec.
//
// Both halves are checked here and not only the first, which is the whole point of the object: the
// host keys are readable, so they can be *examined* rather than accepted on the promise that
// whoever pasted them knew how ssh looks a host up.
func (s *InventorySpec) Validate() error {
	v := &ValidationError{Subject: "inventory"}

	switch {
	case s.Source != nil:
		// The hosts are the repository's: Content is ignored, and the store does not keep it (a list
		// left over from before the switch is not refused, so the switch is one edit).
		if !dns1123.MatchString(s.Source.Project) {
			v.add("source.project", "required: the name of a repository in the library")
		}
		if problem := CheckInventoryPath(s.Source.Path); problem != "" {
			v.add("source.path", "%s", problem)
		}
	case strings.TrimSpace(s.Content) == "":
		v.add("content", "required — list the hosts this runs against, one per line")
	case len(s.Content) > maxInventoryBytes:
		v.add("content", "over %d KiB. An inventory this size is a generated artefact; keep it "+
			"in a git repository and run against it from there", maxInventoryBytes/1024)
	default:
		// The parse runs at validation so its refusals land on the form, next to the field, instead
		// of at apply time where they would surface as a failed save with a stack of context.
		if _, err := InventoryHosts(s.Content); err != nil {
			v.add("content", "%s", err.Error())
		}
	}

	checkLibraryText(v, s.DisplayName, s.Description)

	if s.KnownHosts != "" {
		if len(s.KnownHosts) > maxKnownHostsBytes {
			v.add("knownHosts", "over %d KiB, which is more host keys than an inventory this size "+
				"can need", maxKnownHostsBytes/1024)
		} else if err := KnownHostsProblem([]byte(s.KnownHosts)); err != nil {
			// The same check a credential's known_hosts went through, and it still earns its place:
			// a file with nothing readable in it verifies nothing, and BatchMode means the pod
			// cannot ask anybody about it. What has changed is that this is no longer the only
			// moment the file can be looked at — see Coverage.
			v.add("knownHosts", "%s", err.Error())
		}
	}
	return v.orNil()
}

// CheckInventoryPath is the rule for an inventory file inside a repository: relative, inside it, a file.
// "" when it is fine.
func CheckInventoryPath(p string) string {
	switch {
	case strings.TrimSpace(p) == "":
		return "required: the inventory file, relative to the repository's root (inventory/hosts.ini)"
	case strings.HasPrefix(p, "/") || strings.Contains(p, "\\"):
		return "must be relative to the repository's root, with / between directories"
	case strings.HasSuffix(p, "/"):
		return "names a directory: name the inventory file in it"
	case len(p) > 1024:
		return "longer than 1024 characters"
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." || part == "." || part == "" {
			return "must stay inside the repository: no '..', '.' or empty segment"
		}
	}
	return ""
}

// Coverage reports which of the inventory's hosts no host key vouches for.
//
// This is the check that could not be written honestly before. It used to take the hosts from one
// object and a list of patterns *recorded at the boundary* from another, because the file itself
// was in a Secret nobody could read — so it had to abstain wherever the record was missing, and an
// abstention on a security check is a check people stop reading. Both files are in hand here, so
// there is no third answer: either every host is vouched for or these are the ones that are not.
//
// Loopback targets are dropped, the same exclusion InventoryConnectAddrs makes for the
// NetworkPolicy: a play against localhost runs inside the pod and presents no host key.
//
// A parse failure in Content returns the error rather than an empty list, because "no hosts" and
// "could not read the hosts" must not look alike to a caller about to report a clean bill.
func (s *InventorySpec) Coverage() (missing []string, err error) {
	hosts, err := InventoryHosts(s.Content)
	if err != nil {
		return nil, err
	}
	missing, _ = HostsWithoutHostKey(hosts, KnownHostsPatterns([]byte(s.KnownHosts)))
	return missing, nil
}

// ScanTargets is the list of addresses to fetch host keys for: the inventory's own connection
// targets, which is what makes a scanned file correctly keyed by construction.
//
// The bug this closes is worth naming at the function that closes it. `ssh-keyscan edge-01` is the
// natural thing to run and produces an entry keyed `edge-01`; with `edge-01 ansible_host=10.42.7.11`
// in the inventory ssh looks up `10.42.7.11`, finds nothing, and fails against a host whose
// fingerprint is sitting in the file. Scanning what InventoryHosts returns means the key of every
// entry is the string ssh will ask for, because it came from the same parser.
func (s *InventorySpec) ScanTargets() ([]string, error) {
	hosts, err := InventoryHosts(s.Content)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		if isLoopbackTarget(h) {
			continue
		}
		out = append(out, h)
	}
	return out, nil
}

// InventoryHosts extracts the connection targets from an INI-style inventory.
//
// This is the parser the NetworkPolicy stands on, so it is honest about its limits rather than
// permissive at them: a construct it cannot turn into addresses is *refused at save*, because the
// alternative is a policy that silently fails to admit a host the play will then time out against —
// and that timeout blames the host, not this parser.
//
// What it understands: comments, group headers, `[group:children]` group names, per-host variables
// (`ansible_host=` overrides the connection target, matching what Ansible actually connects to),
// and `[group:vars]` sections (skipped whole — they hold variables, not hosts). What it refuses:
// numeric patterns like web[01:50].example.com, which would need expansion this parser does not do.
// Expand the range, or keep a generated inventory in git.
func InventoryHosts(content string) ([]string, error) {
	var hosts []string
	seen := map[string]bool{}
	skipSection := false
	for n, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			// A section header. :vars sections hold variables and :children hold group names —
			// neither contributes a connection target, and reading a group name as a hostname
			// would put a made-up host in the NetworkPolicy.
			skipSection = strings.HasSuffix(line, ":vars]") || strings.HasSuffix(line, ":children]")
			continue
		}
		if skipSection {
			continue
		}

		fields := strings.Fields(line)
		target := fields[0]
		// ansible_host is what Ansible connects to when present; the first token is then only a
		// display alias, and a policy admitting the alias would admit the wrong machine.
		for _, kv := range fields[1:] {
			if v, ok := strings.CutPrefix(kv, "ansible_host="); ok && v != "" {
				target = v
			}
		}
		if strings.ContainsAny(target, "[]") {
			return nil, fmt.Errorf(
				"inventory line %d: %q looks like a numeric pattern, which krow does not expand — "+
					"the NetworkPolicy would silently not admit the generated hosts. List the hosts "+
					"individually, or keep a generated inventory in a git repository", n+1, target)
		}
		if seen[target] {
			continue
		}
		seen[target] = true
		hosts = append(hosts, target)
	}
	return hosts, nil
}

// InventoryConnectAddrs splits hosts into what the NetworkPolicy can use directly and what still
// needs DNS: literal IPs become /32 (or /128) blocks here, purely; names are returned for the
// caller to resolve at apply time. Loopback is dropped from both — a play against localhost runs
// inside the pod and needs no egress.
func InventoryConnectAddrs(hosts []string) (cidrs, names []string) {
	for _, h := range hosts {
		if h == "localhost" {
			continue
		}
		if ip, err := netip.ParseAddr(h); err == nil {
			if ip.IsLoopback() {
				continue
			}
			bits := 32
			if ip.Is6() {
				bits = 128
			}
			cidrs = append(cidrs, netip.PrefixFrom(ip, bits).String())
			continue
		}
		names = append(names, h)
	}
	return cidrs, names
}
