package catalog

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// realRetryWait is initialised before init() replaces retryWait, so the
// production schedule can still be asserted while no test sleeps.
var realRetryWait = retryWait

func init() { retryWait = func(int) time.Duration { return 0 } }

func TestRetryWaitSchedule(t *testing.T) {
	if got := realRetryWait(1); got != 2*time.Second {
		t.Errorf("wait before attempt 2 = %v, want 2s", got)
	}
	if got := realRetryWait(2); got != 4*time.Second {
		t.Errorf("wait before attempt 3 = %v, want 4s", got)
	}
}

// failing answers status for the first fails requests, then a one-org page.
func failing(t *testing.T, status, fails int) (*httptest.Server, *int32) {
	t.Helper()
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if int(atomic.AddInt32(&hits, 1)) <= fails {
			http.Error(w, "flaky", status)
			return
		}
		fmt.Fprint(w, `[{"login":"go-gfx"}]`)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// A transient 5xx is retried and the walk completes: this is what let one
// timeout among ~370 requests abort a whole fetch on 2026-12-10.
func TestGetRetriesTransient(t *testing.T) {
	srv, hits := failing(t, http.StatusServiceUnavailable, 2)
	got, err := (&Client{BaseURL: srv.URL}).Orgs(context.Background())
	if err != nil {
		t.Fatalf("Orgs after two 503s: %v", err)
	}
	if len(got) != 1 || *hits != 3 {
		t.Errorf("orgs = %v after %d requests, want go-gfx after 3", got, *hits)
	}
}

// The retry is bounded: a server that keeps failing is an error after
// `attempts` requests, never a loop and never a partial answer.
func TestGetRetryBounded(t *testing.T) {
	srv, hits := failing(t, http.StatusBadGateway, 99)
	_, err := (&Client{BaseURL: srv.URL}).Orgs(context.Background())
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("error = %v, want the 502", err)
	}
	if *hits != attempts {
		t.Errorf("requests = %d, want %d", *hits, attempts)
	}
}

// A 4xx is an answer, not a hiccup: retrying a 403 would only spend budget.
func TestGetNoRetryOnClientError(t *testing.T) {
	srv, hits := failing(t, http.StatusForbidden, 99)
	if _, err := (&Client{BaseURL: srv.URL}).Orgs(context.Background()); err == nil {
		t.Fatal("want the 403")
	}
	if *hits != 1 {
		t.Errorf("requests = %d, want 1", *hits)
	}
}

// Cancelling the context stops the wait between attempts at once.
func TestGetRetryStopsOnCancel(t *testing.T) {
	saved := retryWait
	retryWait = func(int) time.Duration { return time.Hour }
	defer func() { retryWait = saved }()

	srv, hits := failing(t, http.StatusServiceUnavailable, 99)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	if _, err := (&Client{BaseURL: srv.URL}).Orgs(ctx); err == nil {
		t.Fatal("want an error once cancelled")
	}
	if d := time.Since(start); d > 10*time.Second || *hits != 1 {
		t.Errorf("took %v over %d requests, want a prompt stop after 1", d, *hits)
	}

	// Already cancelled when the failure arrives: no wait is even started.
	done, stop := context.WithCancel(context.Background())
	stop()
	if _, err := (&Client{BaseURL: srv.URL}).Orgs(done); err == nil {
		t.Fatal("want an error on a cancelled context")
	}
}
