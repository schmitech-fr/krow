package ui

// routeConfirmations is the complete set of routes that ask before they act.
//
// Keyed on the mux pattern, exactly like routePolicies, and for the same reason: the strings are
// the router's own, so the table and the routes cannot drift apart on a trailing slash.
//
// The line the table draws is **creating is free, changing and removing ask**. Registering a new
// repository is a decision somebody is in the middle of making and can undo by deleting what they
// just made. Editing or forgetting one acts on something that already exists, that other things
// already point at, and that nobody can retrieve afterwards. Launching a run is on the free side
// too: running jobs is what the product is for, and a run that should not have happened is
// cancelled — which is itself on the asking side.
//
// Two kinds of route sit outside that line, and both are in confirmExempt with the sentence that
// puts them there. A body carrying key material cannot come back through an interstitial, because
// the interstitial would have to render it — see secretShapedField, which refuses at runtime what
// this table should never have asked for. And a route that already asks its own, better question
// is not improved by a generic one in front of it: two questions for one act is how people learn
// to click through both.
var routeConfirmations = map[string]confirmSpec{
	"POST /jobs/{name}": {
		question:    "Save these changes to the template?",
		consequence: "The next run uses the new version; the previous one is not kept.",
		action:      "Save the template",
	},

	"POST /jobs/{name}/cancel": {
		question:    "Cancel this run?",
		consequence: "The pod stops mid-step; work already done stays done.",
		action:      "Cancel the run",
	},
	"POST /jobs/{name}/delete-run": {
		question:    "Delete this run's Kubernetes Job?",
		consequence: "The Job and its pods leave the cluster; the archived run and its output stay.",
		action:      "Delete the Job",
	},
	"POST /jobs/{name}/schedule": {
		question:    "Change when this runs?",
		consequence: "Rewrites the CronJob. On demand only deletes it; a run in progress finishes.",
		action:      "Change the schedule",
	},
	"POST /jobs/{name}/notify": {
		question:    "Change who is told about this job's runs?",
		consequence: "Replaces who is told about failures and successes.",
		action:      "Change notifications",
	},
	"POST /jobs/{name}/suspend": {
		question:    "Change whether this template runs?",
		consequence: "Disabled means no runs and no failures. Missed runs are not made up.",
		action:      "Change it",
	},
	"POST /inventories/{id}": {
		question:    "Save these changes to the inventory?",
		consequence: "Every job using this inventory acts on the new host list at its next run.",
		action:      "Save the inventory",
	},

	"POST /repositories/{id}": {
		question: "Save these changes to the repository?",
		// A template follows its repository unless it pins a commit (package follow), so the save
		// re-applies the followers: the consequence is said here, before it happens.
		consequence: "Following templates are re-applied at its revision; pinned ones keep their commit.",
		action:      "Save the repository",
	},

	"POST /admin/accounts/{id}": {
		question:    "Save these changes to the account?",
		consequence: "The role sets what this account reaches, other accounts' roles included.",
		action:      "Save the account",
	},

	"POST /admin/organisations/{id}/members": {
		question:    "Change this membership?",
		consequence: "The role applies to all this organisation owns, its logs included.",
		action:      "Save the membership",
	},
	"POST /admin/organisations/{id}/members/{account}/delete": {
		question:    "Remove this member?",
		consequence: "Their access ends and their sessions close.",
		action:      "Remove the member",
	},
}

// confirmExempt is the other half, and exists so the set is closed.
//
// A mutating route is confirmed or it is written down here with a reason.
// TestEveryMutatingRouteIsConfirmedOrExempt enumerates the mux and fails on anything in neither,
// which is what stops a new destructive route from shipping unconfirmed because nobody thought
// about it. The value is the reason, and it is read by whoever questions the entry later.
var confirmExempt = map[string]string{
	// The deletes ask in their handlers, by name — see nameConfirmations below. A second, generic
	// question in front of the one that makes you type the name would be two questions for one act.
	"POST /jobs/{name}/delete":              "asks by name: nameConfirmations",
	"POST /inventories/{id}/delete":         "asks by name: nameConfirmations",
	"POST /repositories/{id}/delete":        "asks by name: nameConfirmations",
	"POST /credentials/{id}/delete":         "asks by name: nameConfirmations, and names the jobs it would break",
	"POST /admin/accounts/{id}/delete":      "asks by name: nameConfirmations",
	"POST /admin/organisations/{id}/delete": "asks by name: nameConfirmations",
	"POST /login": "signing in changes nothing, and it cannot be confirmed by a session that does " +
		"not exist yet",
	"POST /logout": "ending a session destroys nothing, and a question on the way out is how somebody " +
		"stays signed in on a shared machine by accident",
	"POST /login/sso": "the same, for the federated form. It begins a sign-in and writes nothing but " +
		"a state cookie",

	"POST /hooks/github/{definition}": "a forge is not a person and cannot answer a question. Signed " +
		"routes are settled before this check for the same reason",
	"POST /hooks/gitlab/{definition}":    "as above",
	"POST /hooks/bitbucket/{definition}": "as above",

	"POST /jobs": "creating. Nothing exists yet to lose, and the form itself is the deliberation",
	"POST /jobs/{name}/launch": "running a job is what the product is for, and a launch is the one " +
		"write undone by a control beside it — cancel, which does ask",

	"POST /repositories/{name}/run": "the same two acts as the two entries above, on one press: it creates, or it " +
		"reuses a job without writing to it, and it launches. Nothing that exists can be lost, and the one " +
		"screen it is submitted from is the deliberation",

	"POST /inventories":          "creating",
	"POST /inventories/keyscan":  "a probe. It opens an SSH connection to read a host key and writes nothing",
	"POST /repositories":         "creating",
	"POST /repositories/keyscan": "the forge half of the same probe, and equally read-only",
	"POST /repositories/{id}/sync": "reads the repository again. It starts a Job that writes only the " +
		"repository's variables ConfigMap, which the next sync rewrites anyway: nothing can be lost",
	"POST /credentials": "creating. The Secret it writes is new, so there is no previous value to " +
		"destroy",
	"POST /credentials/{id}": "a rotation, and the one route whose body IS the secret. The " +
		"interstitial carries every submitted field forward as a hidden input, so confirming this " +
		"would render the new key into a page — the exact thing the credential screens promise not " +
		"to do. What stands in its place is on the form: the warning box states that filling in any " +
		"field deletes the Secret and writes a new one, that it is all the values or none, and that " +
		"krow cannot read the old ones back. Pasting key material and pressing Save is deliberation " +
		"of the same kind the create form is trusted with",
	"POST /account/password": "one's own password, and the form already requires the current one — a " +
		"stronger check than a confirmation, and not skippable",
	"POST /admin/accounts/{id}/password": "the same body problem as a rotation: the new password is " +
		"in it, and the interstitial cannot ask about a request without carrying it. The consequence " +
		"is stated under the accounts table instead, where it is read before the field is typed rather " +
		"than after",

	"POST /admin/accounts":      "creating",
	"POST /admin/organisations": "creating",
}

// nameConfirmations are the deletes, which ask in their handler rather than in the guard, and ask for
// the object's name to be typed.
//
// In the handler because only the handler has the object: the name to type, and — for a credential —
// the jobs it would break, which a table of static sentences cannot say. Typing the name is the
// confirmation: it cannot be supplied by a stray click or a double submit, and it says which object
// the person meant, which a button that reads "Delete" on every row does not. Checked on the server, so
// a form that skipped the dialog still has to carry it.
var nameConfirmations = map[string]confirmSpec{
	"POST /jobs/{name}/delete": {
		question:    "Delete this template?",
		consequence: "The CronJob is removed; the run history stays.",
		action:      "Delete the template",
	}, "POST /inventories/{id}/delete": {
		question:    "Delete this inventory?",
		consequence: "The host list and its host keys are removed.",
		action:      "Delete the inventory",
	}, "POST /repositories/{id}/delete": {
		question:    "Delete this repository?",
		consequence: "Templates already saved from it keep running.",
		action:      "Delete the repository",
	}, "POST /admin/accounts/{id}/delete": {
		question:    "Delete this account?",
		consequence: "The account and its sessions are removed; what it created stays.",
		action:      "Delete the account",
	}, "POST /admin/organisations/{id}/delete": {
		question:    "Delete this organisation?",
		consequence: "Its memberships are removed, and the access they gave.",
		action:      "Delete the organisation",
	}, "POST /credentials/{id}/delete": {
		question:    "Delete this credential?",
		consequence: "The Secret is deleted, and krow cannot read it back.",
		action:      "Delete the credential",
	},
}
