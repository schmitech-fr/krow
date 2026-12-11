package ui

import (
	"net/http"

	"github.com/a-h/templ"
)

// Helpers of the modern Repositories and Credentials screens (next_library.templ).

func repoURL(p ProjectRow) string { return "/repositories/" + p.ID }

// repoActions is a repository row's ⋯ menu. Run and Create a job are authoring actions, so a reader
// gets nothing rather than entries that can only be refused. Edit and Delete are withheld from a
// repository a Project custom resource declares: the form has no Save for it and a delete would be
// put back by the next reconcile, so offering either would only lead to a refusal.
func repoActions(nav Nav, p ProjectRow) []rowAction {
	if !nav.Can("author") {
		return nil
	}
	out := []rowAction{
		{Label: "Run", Icon: "play", Href: "/repositories/" + p.Name + "/run"},
		{Label: "Create a job", Icon: "plus", Href: "/jobs/new?project=" + p.Name},
	}
	if p.ManagedBy == "" {
		out = append(out,
			rowAction{Label: "Edit", Icon: "pencil", Href: repoURL(p) + "/edit", Divider: true},
			rowAction{Label: "Delete", Icon: "trash", Danger: true, Post: true, Href: repoURL(p) + "/delete"})
	}
	return out
}

// repoURLTitle is the whole clone URL plus, when there is no link, why there is none: the reason is
// kept (a URL shown without it reads as a broken link) but moves into the tooltip.
func repoURLTitle(p ProjectRow) string {
	if p.Browse.Linked() || p.Browse.Note == "" {
		return p.URL
	}
	return p.URL + " — " + p.Browse.Note
}

func repoRevision(p ProjectRow) string {
	if p.Revision == "" {
		return "—"
	}
	if p.FollowsBranch {
		return p.Revision + " (branch)"
	}
	return p.Revision
}

func repoRevisionTitle(p ProjectRow) string {
	switch {
	case p.Revision == "":
		return "No default revision: it is typed on each job."
	case p.FollowsBranch:
		return "Follows the branch " + p.Revision + ": resolved on every run."
	}
	return "Pinned to the commit " + p.Revision + "."
}

func credActions(nav Nav, c CredentialRow) []rowAction {
	if !nav.Can("author") {
		return nil
	}
	return []rowAction{
		{Label: "Edit", Icon: "pencil", Href: "/credentials/" + c.ID + "/edit"},
		{Label: "Delete", Icon: "trash", Danger: true, Divider: true, Post: true, Href: "/credentials/" + c.ID + "/delete"},
	}
}

func credRowAttrs(nav Nav, c CredentialRow) templ.Attributes {
	if !nav.Can("author") {
		return templ.Attributes{}
	}
	return rowAttrs("/credentials/" + c.ID + "/edit")
}

// driftKind maps a drift notice's classic box onto the kit's notice kinds.
func driftKind(n DriftNotice) string {
	switch n.Class {
	case "errbox":
		return "error"
	case "warnbox":
		return "warn"
	}
	return "ok"
}

func credKeys(c CredentialRow) string {
	if c.Keys == "" {
		return "—"
	}
	return c.Keys
}

const credDeleteHint = "Deleting a credential also removes the Secret krow created for it, when the instance is configured to allow that. It deletes by label, so it can only remove an object krow itself made."

const credValuesHint = "These go straight to the Kubernetes API server. They are never written to krow's database, never logged and never shown again, including if this form comes back with an error: you will have to retype them. The username is not confidential and is not masked, but krow still does not keep it."

// forgeHostKeysComponent and credentialFieldsComponent pick the htmx fragment in the skin of the
// request: they are swap targets, so what comes back has to match the page they land in.
func forgeHostKeysComponent(r *http.Request, f ProjectForm) templ.Component {
	return NextForgeHostKeys(f)
}

func credentialFieldsComponent(r *http.Request, v CredentialFieldsView) templ.Component {
	return NextCredentialFields(v)
}

// gitopsTitle is the tooltip of the GitOps pill of a repository.
func gitopsTitle(kind, name string) string {
	return "Declared by the " + kind + " custom resource " + name + ". Read-only here: change it in git."
}

// runtimeActions is a catalog row's menu: the one thing a runtime offers is a job that uses it, which
// is an authoring action, so a reader gets no menu.
func runtimeActions(canAuthor bool, t RuntimeTile) []rowAction {
	if !canAuthor {
		return nil
	}
	return []rowAction{{Label: "Use this", Icon: "rocket", Href: "/jobs/new?runtime=" + t.Name}}
}

// nextSub is a header's grey second line: the display name, unless it only repeats the title.
func nextSub(display, title string) string {
	if display == title {
		return ""
	}
	return display
}

// lastRevisionTitle is the tooltip of the last commit run: which job checked it out, and when.
func lastRevisionTitle(v ProjectDetailView) string {
	t := "checked out by " + v.LastRevisionJob
	if v.LastRevisionAt != nil {
		t += " on " + v.LastRevisionAt.Format("2006-01-02 15:04")
	}
	return t
}
