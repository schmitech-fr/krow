package ui

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"krow/internal/krow/auth"
	"krow/internal/krow/model"
)

// TestASessionEndsAtItsMaximumHoweverActive (audit SEC-41). A role is computed at sign-in, so a
// session that slides for ever keeps an administrator removed at the identity provider an
// administrator in krow. Activity slides the idle window, never past the sign-in plus the maximum.
func TestASessionEndsAtItsMaximumHoweverActive(t *testing.T) {
	for _, tc := range []struct {
		name    string
		created time.Duration // before now
		reached bool
	}{
		{name: "signed in an hour ago", created: time.Hour, reached: true},
		{name: "signed in a week ago, active a minute ago", created: defaultSessionMax + time.Minute, reached: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := newFakeIdentity()
			acct := id.add("gina", model.RoleViewer)
			cookie, _ := id.session(acct)
			sess := id.sessions[auth.HashToken(cookie)]
			sess.CreatedAt = time.Now().Add(-tc.created)
			sess.LastSeenAt = time.Now().Add(-10 * time.Minute) // due for a slide
			id.sessions[auth.HashToken(cookie)] = sess

			mux, reached := stubMux("GET /executions")
			req := httptest.NewRequest(http.MethodGet, "/executions", nil)
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
			guardServer(t, id).Guard(mux).ServeHTTP(httptest.NewRecorder(), req)
			if *reached != tc.reached {
				t.Fatalf("reached = %v, want %v", *reached, tc.reached)
			}
			if tc.reached && id.touched.After(sess.CreatedAt.Add(defaultSessionMax)) {
				t.Errorf("the slide went past the maximum: expires %v, sign-in %v", id.touched, sess.CreatedAt)
			}
		})
	}

	// Near the end, a slide stops at the maximum rather than a full idle window later.
	id := newFakeIdentity()
	acct := id.add("gina", model.RoleViewer)
	cookie, _ := id.session(acct)
	sess := id.sessions[auth.HashToken(cookie)]
	sess.CreatedAt = time.Now().Add(-defaultSessionMax + time.Hour)
	sess.LastSeenAt = time.Now().Add(-10 * time.Minute)
	id.sessions[auth.HashToken(cookie)] = sess
	mux, _ := stubMux("GET /executions")
	req := httptest.NewRequest(http.MethodGet, "/executions", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	guardServer(t, id).Guard(mux).ServeHTTP(httptest.NewRecorder(), req)
	if want := sess.CreatedAt.Add(defaultSessionMax); !id.touched.Equal(want) {
		t.Errorf("slide = %v, want the maximum %v", id.touched, want)
	}
}
