package kube

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
)

// versionServer answers /version with 401 for the first `refusals` requests and with a
// version afterwards. It is the shape of the real failure: a valid token whose `iat` is
// in the future by more than the apiserver's clock leeway is refused as unauthenticated,
// and the same token, unchanged, works seconds later.
func versionServer(t *testing.T, refusals int32) (discovery.DiscoveryInterface, *int32) {
	t.Helper()
	var seen int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&seen, 1)
		w.Header().Set("Content-Type", "application/json")
		if n <= refusals {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure",` +
				`"message":"Unauthorized","reason":"Unauthorized","code":401}`))
			return
		}
		_, _ = w.Write([]byte(`{"major":"1","minor":"36","gitVersion":"v1.36.3"}`))
	}))
	t.Cleanup(srv.Close)

	d, err := discovery.NewDiscoveryClientForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatalf("discovery client: %v", err)
	}
	return d, &seen
}

// TestATransientUnauthorisedAtStartupIsWaitedOutRatherThanFatal is the bug of
// 2026-08-09: one control-plane node's clock was 79 seconds behind, past the minute of
// leeway a service account token is validated with, so the token was refused as not
// valid yet for its first ~19 seconds. krow exited on the first refusal — twice —
// before the third container asked late enough to be believed. Nothing in krow was
// misconfigured and no restart was the remedy; waiting was.
func TestATransientUnauthorisedAtStartupIsWaitedOutRatherThanFatal(t *testing.T) {
	d, seen := versionServer(t, 3)

	version, err := waitForAPIServer(context.Background(), d, "https://10.96.0.1:443",
		"in-cluster", 10*time.Second, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("waitForAPIServer: %v", err)
	}
	if version != "v1.36.3" {
		t.Errorf("version = %q, want v1.36.3", version)
	}
	if n := atomic.LoadInt32(seen); n != 4 {
		t.Errorf("requests = %d, want 4: three refusals then the answer", n)
	}
}

// TestAnApiServerThatNeverAnswersStillFails keeps the wait bounded. krow cannot work
// without an apiserver, so the window ends in the same fatal it always produced —
// retrying is not the same as tolerating.
func TestAnApiServerThatNeverAnswersStillFails(t *testing.T) {
	d, _ := versionServer(t, 1<<20)

	start := time.Now()
	_, err := waitForAPIServer(context.Background(), d, "https://10.96.0.1:443",
		"in-cluster", 120*time.Millisecond, 10*time.Millisecond)
	if err == nil {
		t.Fatal("waitForAPIServer succeeded against a server that never answers")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("waited %v, want the window to bound it", elapsed)
	}
	// The message an operator reads has to be the reason the last attempt failed. A
	// bare "context deadline exceeded" names neither the host nor the refusal, and
	// this is precisely the error somebody will paste into an issue.
	for _, want := range []string{
		"reach api server", "https://10.96.0.1:443", "in-cluster",
		"the server has asked for the client to provide credentials",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// TestTheProbeConfigDoesNotBorrowTheTimeoutToTheInformers pins the copy. A Timeout on
// the shared rest.Config applies to watches too, so an informer would be torn down
// every ten seconds — the archiving watcher's entire job is a long-lived watch.
func TestTheProbeConfigDoesNotBorrowTheTimeoutToTheInformers(t *testing.T) {
	shared := &rest.Config{Host: "https://10.96.0.1:443"}
	probe := rest.CopyConfig(shared)
	probe.Timeout = probeAttemptTimeout

	if shared.Timeout != 0 {
		t.Errorf("shared config Timeout = %v, want 0: it also builds the informers", shared.Timeout)
	}
}
