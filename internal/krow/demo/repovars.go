package demo

import (
	"context"
	"time"

	"k8s.io/client-go/kubernetes"

	"krow/internal/krow/repovars"
)

// SeedRepoVars writes, in the attached (fake) cluster, the variables ConfigMap a sync Job would have
// written for fleet-playbooks — the repository configure-fleet runs from, against the edge inventory.
//
// The fake cluster runs no pod, so no sync Job ever writes it; without this the inventory's Variables
// card would show "not synced" for ever. The values are made up, like everything the demo seeds, and
// they are chosen to show each case: a host_vars value over group_vars, a vault value, a file
// encrypted whole, and a variable the template overrides with one of its own parameters.
func SeedRepoVars(ctx context.Context, client kubernetes.Interface, namespace string, now time.Time) error {
	f := func(path string, vars ...repovars.Var) repovars.File { return repovars.File{Path: path, Vars: vars} }
	v := func(name, value string) repovars.Var { return repovars.Var{Name: name, Value: value} }
	snap := repovars.Snapshot{Dirs: []repovars.Dir{{
		Path: "",
		Hosts: map[string][]repovars.File{
			"edge-01": {f("host_vars/edge-01.yml", v("site", "lyon"), v("ntp_server", "10.42.7.1"))},
			"edge-02": {f("host_vars/edge-02.yml", v("site", "lyon"), v("ntp_server", "10.42.7.1"))},
			"edge-03": {f("host_vars/edge-03.yml", v("site", "nantes"), v("ntp_server", "10.42.8.1"),
				v("wg_endpoint", "wg.nantes.example:51820"))},
		},
		Groups: map[string][]repovars.File{
			"all": {
				f("group_vars/all/main.yml", v("ansible_user", "deploy"), v("ntp_server", "pool.ntp.org"),
					v("packages", `["chrony","wireguard-tools"]`), repovars.Var{Name: "admin_password", Vault: true}),
				{Path: "group_vars/all/vault.yml", Vault: true},
			},
			"edge": {f("group_vars/edge.yml", v("target_env", "staging"), v("serial", "2"),
				v("wg_endpoint", "wg.lyon.example:51820"))},
		},
	}}}
	return repovars.Publish(ctx, client, namespace, repovars.Meta{
		Project:  "fleet-playbooks",
		URL:      "ssh://git@github.com/example/fleet-playbooks.git",
		Revision: "main",
		Commit:   "d4e5f60718293a4b5c6d7e8f9012345678a1b2c3",
	}, snap, now)
}
