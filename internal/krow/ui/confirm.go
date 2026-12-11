package ui

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// Confirmation: nothing that changes or removes an existing thing happens on one click.
//
// The shape of this file mirrors guard.go on purpose, and for the same reason. A confirmation
// written as `if r.PostFormValue("sure") != "1"` at the top of each handler has one failure mode
// that no amount of care removes: the handler added later without it. Nothing fails, nothing is
// there to grep for, and a button quietly destroys something again.
//
// So it is a field on the route's policy, applied by the middleware, and
// TestEveryMutatingRouteIsConfirmedOrExempt fails the build when a mutating route is neither.
// A maintainer adding `POST /widgets/{id}/delete` cannot ship it unconfirmed by accident; they
// have to write down, in the table, that it is exempt and why.
//
// # Why an interstitial and not a dialog
//
// The obvious implementation is `onsubmit="return confirm(...)"`. It was not used, for three
// reasons that all point the same way:
//
//   - It fails open. With JavaScript unavailable — an extension, a locked-down browser, a
//     scripted client — the form submits and the object is gone. A guard whose absence is
//     silent is not a guard.
//   - It cannot say anything useful. A native dialog gets one line of unstyled text, so the
//     sentence that actually prevents the mistake ("three definitions still run against this
//     inventory") has nowhere to go.
//   - It is not what this product is. Server-rendered HTML, no npm, no client state — a
//     confirmation that only existed in the browser would be the one screen that does not work
//     the way every other screen works.
//
// The interstitial is a page. It states what is about to happen, carries every field the
// original form submitted as hidden inputs, and posts to the same URL a second time. The
// handler behind it is untouched and does not know it exists.
//
// # No pending state
//
// Nothing is written while a confirmation is outstanding. There is no table of half-finished
// intentions, nothing expires, and closing the tab leaves nothing behind — which is the rule
// docs/DESIGN.md states as never persisting state on the critical path. The token below is an HMAC
// over the request, so the second POST proves the first one rendered a page without the server
// having remembered that it did.
const confirmField = "confirm_token"

// confirmSpec is what the interstitial says. Every field is prose shown to a person, because a
// confirmation that reads "Are you sure?" trains people to click through it — the sentence has
// to name the thing and the consequence, or it is a speed bump and not a check.
type confirmSpec struct {
	// question is the heading, phrased as the question being asked.
	question string
	// consequence is the paragraph under it: what this does that cannot be taken back, in the
	// product's own terms. Not "this action is irreversible".
	consequence string
	// action is the confirming button's label. A verb naming the specific act — "Forget the
	// inventory" — so the button and the heading cannot drift into disagreeing.
	action string
}

// confirmProcessKey signs confirmations when there is no session to key on, which is the
// `--auth=false` deployment. Per process and never persisted: a confirmation is worth seconds,
// and a restart invalidating an open interstitial costs one extra click.
var confirmProcessKey = func() []byte {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		// A process that cannot read the kernel's entropy pool has worse problems than this,
		// and continuing with a predictable key would make the token decorative.
		panic("krow: cannot read random bytes for the confirmation key: " + err.Error())
	}
	return k
}()

// confirmKeyFor prefers the session's CSRF token, which binds a confirmation to the person who
// asked for it and — because it lives in the sessions table rather than in this process — keeps
// working if the instance is ever replicated. The process key is the fallback for the identityless
// mode, where there is no session to bind to and the interstitial is a usability guard alone.
func confirmKeyFor(session sessionInfo) []byte {
	if session.CSRFToken != "" {
		return []byte(session.CSRFToken)
	}
	return confirmProcessKey
}

// confirmToken is an HMAC over the exact request being confirmed.
//
// The path and not the pattern, deliberately: a token minted for /inventories/a/delete must not
// confirm /inventories/b/delete. That is the difference between "this person meant to delete
// something" and "this person meant to delete *this*".
func confirmToken(key []byte, method, path string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(method))
	mac.Write([]byte{0})
	mac.Write([]byte(path))
	return hex.EncodeToString(mac.Sum(nil))
}

// confirmedRequest reports whether this request carries the confirmation minted for it.
//
// Fail closed at every branch: a body that will not parse, an absent field and a wrong value are
// all "not confirmed", and none of them reaches the handler.
func confirmedRequest(r *http.Request, session sessionInfo) bool {
	if err := r.ParseForm(); err != nil {
		return false
	}
	want := confirmToken(confirmKeyFor(session), r.Method, r.URL.Path)
	return sameToken(want, r.PostFormValue(confirmField))
}

// secretShapedField reports whether a submitted field carries key material rather than a reference
// to some.
//
// The interstitial carries the whole body forward as hidden inputs, which is what makes the second
// request mean what the first one meant — and which is exactly why a route whose body holds a new
// password or a new private key must not be confirmed here. Rendering it would put the material in
// a page, and krow's line on secret values is that they are never echoed back: not into a redirect,
// not into a page, not into a form after an error. A confirmation is worth one click; it is not
// worth breaking the one rule the credential screens are built on.
//
// Two names, and no pattern-matching beyond them, because a loose matcher would be worse than none.
// The definition form's `secret.name`, `secret.key` and `secret.credentialRef` are *references* —
// the picker exists so that a value never travels on that form — and a matcher sweeping up anything
// containing "secret" would refuse the confirmation this product most wants to keep.
//
//   - `value.<key>` is the credential form's convention for the material itself (library.templ).
//   - `password` is the admin account reset (identity.templ). Creating an account carries one too,
//     and is exempt from confirmation for the ordinary reason that it creates.
//
// One's own password change is exempt already, and for a better reason than either: the form
// requires the current password, which is a stronger check than a question and not skippable.
func secretShapedField(name string) bool {
	return strings.HasPrefix(name, "value.") || name == "password"
}

// ConfirmField is one value carried across the interstitial.
type ConfirmField struct {
	Name  string
	Value string
}

// ConfirmView is the interstitial's data.
type ConfirmView struct {
	Question    string
	Consequence string
	Action      string
	// Path reproduces the original submission's target exactly.
	Path string
	// Token is the HMAC the second POST must carry.
	Token string
	// Fields is everything the first form submitted, so the confirmed request means exactly what
	// the first one meant. Without this a confirmation would quietly drop the schedule somebody
	// typed and submit the form's defaults instead — a confirmation that changes what it confirms.
	Fields []ConfirmField
	// Back is where "no, leave it alone" goes. Always a relative path.
	Back string
	// TypeName is the name to type before the act goes through, for the deletes that ask by name;
	// empty for the routes the guard asks for. Mistyped says the last attempt did not match.
	TypeName string
	Mistyped bool
}

// renderConfirm answers the first POST with the question instead of the act.
//
// The status is 200 and not a redirect: a redirect loses the body, which is the whole thing this
// page exists to carry forward.
func (s *Server) renderConfirm(w http.ResponseWriter, r *http.Request, session sessionInfo, spec confirmSpec) {
	_ = r.ParseForm()

	// Fail closed rather than redact, because both repairs available at this point are worse than
	// stopping. Dropping the field silently would confirm a rotation the handler then refuses as
	// partial — a confirmation that changes what it confirms — and carrying it would put the
	// material in the page. A route reaching here with key material in its body is a table entry
	// that should not exist, so this branch is unreachable, and
	// TestTheConfirmationRefusesToCarrySecretMaterial is what keeps it that way.
	for name := range r.PostForm {
		if secretShapedField(name) {
			s.Logger.Error("a confirmed route carries secret material",
				"route", r.Method+" "+r.URL.Path, "field", name)
			http.Error(w, "This route cannot ask before it acts: its form carries a secret value, "+
				"and the question would have to carry that value through a page to ask it. See "+
				"routeConfirmations in internal/krow/ui/confirm_table.go.",
				http.StatusInternalServerError)
			return
		}
	}

	names := make([]string, 0, len(r.PostForm))
	for name := range r.PostForm {
		// The CSRF token is re-emitted from the session by the form's own component, and the
		// confirmation token is minted below. Echoing either from the body would mean the page
		// carries forward whatever was submitted rather than what the session says.
		if name == csrfField || name == confirmField {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)

	fields := make([]ConfirmField, 0, len(names))
	for _, name := range names {
		// Every value, not the first: a multi-select and a set of checkboxes share a name, and
		// keeping one of them would silently narrow what was asked for.
		for _, value := range r.PostForm[name] {
			fields = append(fields, ConfirmField{Name: name, Value: value})
		}
	}

	token := confirmToken(confirmKeyFor(session), r.Method, r.URL.Path)
	if isProbe(r) {
		writeConfirmQuestion(w, spec, token, "")
		return
	}
	v := ConfirmView{
		Question:    spec.question,
		Consequence: spec.consequence,
		Action:      spec.action,
		Path:        r.URL.Path,
		Token:       token,
		Fields:      fields,
		Back:        backTo(r),
	}

	// Only the keyscan fragments post over htmx today and neither is confirmed, so this is
	// defensive rather than load-bearing: a full page swapped into a fragment's target would be
	// a confirmation nobody can read.
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Retarget", "body")
		w.Header().Set("HX-Reswap", "innerHTML")
	}
	w.Header().Set("Cache-Control", "no-store")
	page := NextConfirmPage
	_ = page(s.nav(r, "Confirm", ""), v).Render(r.Context(), w)
}

// backTo is the page the request came from, reduced to a path.
//
// Only the path and query survive, and only when the Referer names this host. Sending a browser
// to a host out of a header is how an open redirect gets shipped, and there is already a test in
// this package about that on the login form.
func backTo(r *http.Request) string {
	ref := r.Header.Get("Referer")
	if ref == "" {
		return "/"
	}
	u, err := url.Parse(ref)
	if err != nil || u.Path == "" {
		return "/"
	}
	if u.Host != "" && u.Host != r.Host {
		return "/"
	}
	back := u.Path
	if u.RawQuery != "" {
		back += "?" + u.RawQuery
	}
	return back
}

// The modal. A form posting to a route that asks is intercepted by confirm.js, which first sends the
// same body with this header: the probe. A probe never acts — the guard answers it with the question
// (JSON) for a route that asks, with 204 for one that does not, and never calls the handler of a route
// in neither table; the deletes, which ask in their handler, answer it there and return before they
// touch anything. The dialog then submits the form for real, with the token or the typed name. With
// JavaScript off nothing probes, and the page this file renders asks instead: the modal is a better
// way to show the same question, not a second mechanism.
const confirmProbeHeader = "X-Krow-Confirm"

// confirmNameField carries the typed name of the object a delete acts on.
const confirmNameField = "confirm_name"

func isProbe(r *http.Request) bool { return r.Header.Get(confirmProbeHeader) == "probe" }

// confirmQuestion is the probe's answer. Token is set for a route the guard asks for, Name for a
// delete that asks for the name to be typed; never both.
type confirmQuestion struct {
	Question    string `json:"question"`
	Consequence string `json:"consequence"`
	Action      string `json:"action"`
	Token       string `json:"token,omitempty"`
	Name        string `json:"name,omitempty"`
}

func writeConfirmQuestion(w http.ResponseWriter, spec confirmSpec, token, name string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(confirmQuestion{
		Question: spec.question, Consequence: spec.consequence, Action: spec.action, Token: token, Name: name,
	})
}

// confirmByName is how a delete asks: it goes ahead only when the request carries the object's name,
// typed. Otherwise it answers with the question — JSON to a probe, the page to a form — and the caller
// returns. A probe is answered even when the name matches, because a probe must never act.
//
// consequence, when not empty, replaces the table's sentence: the handler knows what this particular
// object's removal breaks, and the table does not.
func (s *Server) confirmByName(w http.ResponseWriter, r *http.Request, pattern, name, consequence string) bool {
	spec, ok := nameConfirmations[pattern]
	if !ok {
		// A handler asking by a pattern the table does not have is a bug, and acting anyway would turn it
		// into a delete that never asks.
		s.Logger.Error("a delete asked by name for a route with no entry", "pattern", pattern)
		http.Error(w, "This delete has no confirmation; this is a bug in krow.", http.StatusInternalServerError)
		return false
	}
	if consequence != "" {
		spec.consequence = consequence
	}
	if isProbe(r) {
		writeConfirmQuestion(w, spec, "", name)
		return false
	}
	typed := r.PostFormValue(confirmNameField)
	if typed == name {
		return true
	}
	var fields []ConfirmField
	names := make([]string, 0, len(r.PostForm))
	for n := range r.PostForm {
		if n != csrfField && n != confirmField && n != confirmNameField && !secretShapedField(n) {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	for _, n := range names {
		for _, v := range r.PostForm[n] {
			fields = append(fields, ConfirmField{Name: n, Value: v})
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	page := NextConfirmPage
	_ = page(s.nav(r, "Confirm", ""), ConfirmView{
		Question: spec.question, Consequence: spec.consequence, Action: spec.action,
		Path: r.URL.Path, Fields: fields, Back: backTo(r), TypeName: name, Mistyped: typed != "",
	}).Render(r.Context(), w)
	return false
}
