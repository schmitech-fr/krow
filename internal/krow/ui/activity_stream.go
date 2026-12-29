package ui

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"krow/internal/krow/model"
)

// The Activity Stream: who changed what, when.
//
// Recorded in the guard, around the handler, rather than by each handler: a table of every mutation is
// only complete if nothing has to remember to write to it, which is the argument routePolicies makes for
// authorisation. What is recorded is the route, the object and the outcome — never the body, which can
// carry key material.
//
// **Only what happened is recorded.** A change on the screens answers with a redirect (POST, then 303 to
// the page that shows the result); a refusal, a form sent back with its errors and a confirmation asking
// first all answer otherwise, and none of them changed anything. A forge delivery answers 2xx when it
// launched. A failure to write the entry is logged and does not fail the request: the change already
// happened, and the stream is its history, not its precondition.

// ActivityLog is the store behind the stream.
type ActivityLog interface {
	RecordActivity(ctx context.Context, a model.Activity) error
	ListActivity(ctx context.Context, q model.ActivityQuery) ([]model.Activity, string, error)
}

// unrecorded are the writes that change no object: signing in and out, the host-key probes, the
// choice of skin.
var unrecorded = map[string]bool{
	"POST /login": true, "POST /logout": true, "POST /login/sso": true,
	"POST /inventories/keyscan": true, "POST /repositories/keyscan": true,
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Flush keeps a streaming handler streaming through the wrapper.
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// serveRecorded runs the handler and, when it changed something, records it.
func (s *Server) serveRecorded(w http.ResponseWriter, r *http.Request, next http.Handler, pattern, actor string) {
	if s.Activity == nil || isSafeMethod(r.Method) || unrecorded[pattern] || isProbe(r) {
		next.ServeHTTP(w, r)
		return
	}
	// The object is named before the handler runs, because a delete is the change that removes the
	// name from where it could be looked up afterwards.
	kind, object := s.activityObject(r, pattern, actor)
	sw := &statusWriter{ResponseWriter: w}
	next.ServeHTTP(sw, r)
	signed := strings.HasPrefix(pattern, "POST /hooks/")
	if !(sw.status == http.StatusSeeOther || (signed && sw.status >= 200 && sw.status < 300)) {
		return
	}
	// One route both disables and enables; the redirect it answered with says which it did.
	action := pattern
	if pattern == "POST /jobs/{name}/suspend" {
		action += map[bool]string{true: "#disabled", false: "#enabled"}[strings.Contains(w.Header().Get("Location"), "saved=suspended")]
	}
	if err := s.Activity.RecordActivity(context.WithoutCancel(r.Context()), model.Activity{
		Actor: actor, Action: action, Kind: kind, Object: object, Path: r.URL.Path, Status: sw.status,
	}); err != nil {
		s.Logger.Warn("activity stream: not recorded", "action", pattern, "err", err)
	}
}

// activityObject names what a route acts on, from the path, or from the form for a create.
func (s *Server) activityObject(r *http.Request, pattern, actor string) (kind, object string) {
	seg := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	at := func(i int) string {
		if i < len(seg) {
			return seg[i]
		}
		return ""
	}
	ctx := r.Context()
	all := model.AllOrganisations()
	switch {
	case pattern == "POST /jobs":
		return "template", r.PostFormValue("name")
	case strings.HasPrefix(pattern, "POST /jobs/"):
		ref := at(1)
		if d, err := s.jobByRef(ctx, ref, all); err == nil {
			ref = d.Name
		}
		return "template", ref
	case strings.HasPrefix(pattern, "POST /hooks/"):
		return "template", at(2)
	case pattern == "POST /credentials":
		return "credential", r.PostFormValue("name")
	case strings.HasPrefix(pattern, "POST /credentials/"):
		if c, err := s.Defs.GetCredential(ctx, at(1), all); err == nil {
			return "credential", c.Name
		}
		return "credential", at(1)
	case pattern == "POST /inventories":
		return "inventory", r.PostFormValue("name")
	case strings.HasPrefix(pattern, "POST /inventories/"):
		if inv, err := s.Defs.GetInventory(ctx, at(1), all); err == nil {
			return "inventory", inv.Name
		}
		return "inventory", at(1)
	case pattern == "POST /repositories":
		return "repository", r.PostFormValue("name")
	case pattern == "POST /repositories/{name}/run":
		return "repository", at(1)
	case strings.HasPrefix(pattern, "POST /repositories/"):
		if p, err := s.Defs.GetProject(ctx, at(1), all); err == nil {
			return "repository", p.Name
		}
		return "repository", at(1)
	case pattern == "POST /account/password":
		return "account", actor
	case pattern == "POST /admin/accounts":
		return "account", r.PostFormValue("username")
	case strings.HasPrefix(pattern, "POST /admin/accounts/"):
		if s.Identity != nil {
			if a, err := s.Identity.AccountByID(ctx, at(2)); err == nil {
				return "account", a.Username
			}
		}
		return "account", at(2)
	case pattern == "POST /admin/organisations":
		return "organisation", r.PostFormValue("name")
	case strings.HasPrefix(pattern, "POST /admin/organisations/"):
		if s.Identity != nil {
			if orgs, err := s.Identity.ListOrganisations(ctx); err == nil {
				if i := slices.IndexFunc(orgs, func(o model.Organisation) bool { return o.UID == at(2) }); i >= 0 {
					return "organisation", orgs[i].Name
				}
			}
		}
		return "organisation", at(2)
	}
	return "other", r.URL.Path
}

// activityVerbs says each recorded route as a sentence fragment. A route missing here reads as its
// pattern, which is ugly and still true; TestEveryWriteHasAnActivityVerb keeps the table complete.
var activityVerbs = map[string]string{
	"POST /jobs": "created", "POST /jobs/{name}": "saved", "POST /jobs/{name}/delete": "deleted",
	"POST /jobs/{name}/launch": "launched", "POST /jobs/{name}/cancel": "stopped a job of",
	"POST /jobs/{name}/delete-run": "deleted a finished job of",
	"POST /jobs/{name}/schedule":   "changed the schedule of", "POST /jobs/{name}/suspend": "disabled or enabled",
	"POST /jobs/{name}/suspend#disabled": "disabled", "POST /jobs/{name}/suspend#enabled": "enabled",
	"POST /jobs/{name}/notify":        "changed the notifications of",
	"POST /hooks/github/{definition}": "launched", "POST /hooks/gitlab/{definition}": "launched",
	"POST /hooks/bitbucket/{definition}": "launched",
	"POST /credentials":                  "created", "POST /credentials/{id}": "rotated", "POST /credentials/{id}/delete": "deleted",
	"POST /inventories": "created", "POST /inventories/{id}": "saved", "POST /inventories/{id}/delete": "deleted",
	"POST /repositories": "registered", "POST /repositories/{id}": "saved", "POST /repositories/{id}/delete": "deleted",
	"POST /repositories/{name}/run": "quick-ran a playbook from",
	"POST /repositories/{id}/sync":  "synced",
	"POST /account/password":        "changed the password of",
	"POST /admin/accounts":          "created", "POST /admin/accounts/{id}": "changed",
	"POST /admin/accounts/{id}/password": "reset the password of", "POST /admin/accounts/{id}/delete": "deleted",
	"POST /admin/organisations": "created", "POST /admin/organisations/{id}/delete": "deleted",
	"POST /admin/organisations/{id}/members":                  "changed a membership of",
	"POST /admin/organisations/{id}/members/{account}/delete": "removed a member from",
}

// ActivityRow is one line of the screen.
type ActivityRow struct {
	When, WhenAbs, Actor, Verb, Kind, Object, Href string
}

// ActivityStreamView is the Activity Stream screen.
type ActivityStreamView struct {
	Rows        []ActivityRow
	Actor, Kind string
	Kinds       []string
	Next        string
}

var activityKinds = []string{"template", "credential", "inventory", "repository", "account", "organisation"}

func (s *Server) activityStream(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	v := ActivityStreamView{Actor: strings.TrimSpace(q.Get("actor")), Kinds: activityKinds}
	if slices.Contains(activityKinds, q.Get("kind")) {
		v.Kind = q.Get("kind")
	}
	var items []model.Activity
	if s.Activity != nil {
		var err error
		items, v.Next, err = s.Activity.ListActivity(r.Context(), model.ActivityQuery{
			Actor: v.Actor, Kind: v.Kind, Cursor: q.Get("cursor"), Limit: 50,
		})
		if err != nil {
			s.fail(w, r, err)
			return
		}
	}
	for _, a := range items {
		verb, ok := activityVerbs[a.Action]
		if !ok {
			verb = a.Action
		}
		row := ActivityRow{
			When: relative(a.At), WhenAbs: a.At.Format("2006-01-02 15:04:05 MST"),
			Actor: firstNonEmpty(a.Actor, "—"), Verb: verb, Kind: a.Kind, Object: a.Object,
		}
		// A link only where the object has a page and still has the name it had.
		if a.Kind == "template" && !strings.HasSuffix(a.Action, "/delete") {
			row.Href = jobURL(a.Object)
		}
		v.Rows = append(v.Rows, row)
	}
	s.render(w, r, NextActivityStreamPage(s.nav(r, "Activity Stream", "activity-stream"), v))
}

// NextHref is the address of the next page, with the filter kept.
func (v ActivityStreamView) NextHref() string {
	u := "/activity-stream?cursor=" + v.Next
	if v.Actor != "" {
		u += "&actor=" + url.QueryEscape(v.Actor)
	}
	if v.Kind != "" {
		u += "&kind=" + v.Kind
	}
	return u
}
