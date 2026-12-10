package catalog

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// realRetryWait is initialised before init() replaces retryWait, so the
// production schedule can still be asserted while no test sleeps.
var realRetryWait = retryWait

// realPause likewise keeps the real timer; the stub records the requested
// pauses and never sleeps.
var realPause = pause

var (
	pausesMu sync.Mutex
	pauses   []time.Duration
)

func init() {
	retryWait = func(int) time.Duration { return 0 }
	pause = func(ctx context.Context, d time.Duration) error {
		pausesMu.Lock()
		pauses = append(pauses, d)
		pausesMu.Unlock()
		return ctx.Err()
	}
}

// takePauses returns and clears the pauses requested so far.
func takePauses() []time.Duration {
	pausesMu.Lock()
	defer pausesMu.Unlock()
	p := pauses
	pauses = nil
	return p
}

func TestPauseTimer(t *testing.T) {
	if err := realPause(context.Background(), time.Millisecond); err != nil {
		t.Errorf("pause = %v, want nil after the delay", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := realPause(ctx, time.Hour); err != context.Canceled {
		t.Errorf("pause on a cancelled ctx = %v, want context.Canceled", err)
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"5", 5 * time.Second, true},
		{" 7 ", 7 * time.Second, true},
		{"0", 0, true},
		{"60", 60 * time.Second, true},
		{"61", maxRetryAfter, true},
		{"3600", maxRetryAfter, true},
		{"99999999999999999999999", maxRetryAfter, true},
		{"-5", 0, false},
		{"+5", 0, false},
		{"1.5", 0, false},
		{"soon", 0, false},
		{"", 0, false},
		{now.Add(30 * time.Second).Format(http.TimeFormat), 30 * time.Second, true},
		{now.Add(time.Hour).Format(http.TimeFormat), maxRetryAfter, true},
		{now.Add(-time.Hour).Format(http.TimeFormat), 0, true},
	} {
		got, ok := retryAfter(c.in, now)
		if got != c.want || ok != c.ok {
			t.Errorf("retryAfter(%q) = %v, %v; want %v, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

// status answers code with a Retry-After header (omitted when empty) for the
// first fails requests, then a one-org page.
func limited(t *testing.T, code int, after string, fails int) (*httptest.Server, *int32) {
	t.Helper()
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if int(atomic.AddInt32(&hits, 1)) <= fails {
			if after != "" {
				w.Header().Set("Retry-After", after)
			}
			http.Error(w, "slow down", code)
			return
		}
		fmt.Fprint(w, `[{"login":"go-gfx"}]`)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestRetryAfterHonoured(t *testing.T) {
	for _, code := range []int{http.StatusTooManyRequests, http.StatusForbidden, http.StatusServiceUnavailable} {
		takePauses()
		srv, hits := limited(t, code, "7", 2)
		got, err := (&Client{BaseURL: srv.URL}).Orgs(context.Background())
		if err != nil || len(got) != 1 || *hits != 3 {
			t.Fatalf("%d: orgs=%v err=%v hits=%d, want success after 3", code, got, err, *hits)
		}
		p := takePauses()
		if len(p) != 2 || p[0] != 7*time.Second || p[1] != 7*time.Second {
			t.Errorf("%d: pauses = %v, want 7s twice", code, p)
		}
	}
}

func TestRetryAfterCapped(t *testing.T) {
	takePauses()
	srv, _ := limited(t, http.StatusTooManyRequests, "86400", 1)
	if _, err := (&Client{BaseURL: srv.URL}).Orgs(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p := takePauses(); len(p) != 1 || p[0] != maxRetryAfter {
		t.Errorf("pauses = %v, want %v", p, maxRetryAfter)
	}
}

// A 429 without a usable Retry-After falls back to the backoff schedule.
func TestRateLimitWithoutRetryAfter(t *testing.T) {
	takePauses()
	srv, hits := limited(t, http.StatusTooManyRequests, "garbage", 1)
	if _, err := (&Client{BaseURL: srv.URL}).Orgs(context.Background()); err != nil || *hits != 2 {
		t.Fatalf("err=%v hits=%d, want success after 2", err, *hits)
	}
	if p := takePauses(); len(p) != 1 || p[0] != 0 {
		t.Errorf("pauses = %v, want the stubbed backoff (0)", p)
	}
}

// The attempts bound holds for a server that keeps asking to wait.
func TestRetryAfterBounded(t *testing.T) {
	srv, hits := limited(t, http.StatusTooManyRequests, "1", 99)
	if _, err := (&Client{BaseURL: srv.URL}).Orgs(context.Background()); err == nil {
		t.Fatal("want the 429")
	}
	if *hits != attempts {
		t.Errorf("requests = %d, want %d", *hits, attempts)
	}
}

// A 403 with a malformed Retry-After, or none, is a refusal.
func TestForbiddenWithoutValidRetryAfterIsFinal(t *testing.T) {
	for _, after := range []string{"", "-3", "later"} {
		srv, hits := limited(t, http.StatusForbidden, after, 99)
		if _, err := (&Client{BaseURL: srv.URL}).Orgs(context.Background()); err == nil || *hits != 1 {
			t.Errorf("Retry-After %q: err=%v hits=%d, want a final error after 1", after, err, *hits)
		}
	}
}

// A connection reset while the body is read is a transport error: retried.
func TestBodyReadErrorRetried(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&hits, 1) == 1 {
			w.Header().Set("Content-Length", "1000")
			fmt.Fprint(w, `[{"login":"go-`)
			w.(http.Flusher).Flush()
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		fmt.Fprint(w, `[{"login":"go-gfx"}]`)
	}))
	defer srv.Close()
	got, err := (&Client{BaseURL: srv.URL}).Orgs(context.Background())
	if err != nil || len(got) != 1 || hits != 2 {
		t.Errorf("orgs=%v err=%v hits=%d, want success after 2", got, err, hits)
	}
}

// A connection closed before any response is a transport error: retried, and
// the error names the request when it keeps failing.
func TestTransportErrorRetried(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&hits, 1) <= 2 {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		fmt.Fprint(w, `[{"login":"go-gfx"}]`)
	}))
	defer srv.Close()
	got, err := (&Client{BaseURL: srv.URL}).Orgs(context.Background())
	if err != nil || len(got) != 1 || hits != 3 {
		t.Errorf("orgs=%v err=%v hits=%d, want success after 3", got, err, hits)
	}
	hits = -99
	_, err = (&Client{BaseURL: srv.URL}).Orgs(context.Background())
	if err == nil || !strings.HasPrefix(err.Error(), "get ") {
		t.Errorf("err = %v, want a get error", err)
	}
}

// bigBody serves `[` + spaces + `]` of exactly n bytes, valid JSON.
func bigBody(t *testing.T, n int, hits *int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(hits, 1)
		w.Write([]byte("["))
		w.Write([]byte(strings.Repeat(" ", n-2)))
		w.Write([]byte("]"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A body of exactly maxPageBytes is read; one byte more is refused, finally.
func TestBodyCeiling(t *testing.T) {
	var okHits, hits int32
	ok := bigBody(t, maxPageBytes, &okHits)
	if got, err := (&Client{BaseURL: ok.URL}).Orgs(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("body of maxPageBytes: orgs=%v err=%v, want success", got, err)
	}
	over := bigBody(t, maxPageBytes+1, &hits)
	_, err := (&Client{BaseURL: over.URL}).Orgs(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exceeds") || hits != 1 {
		t.Errorf("err=%v hits=%d, want a final ceiling error after 1 request", err, hits)
	}
}

// The wait budget is cumulative across pages: once spent, the last error is
// returned without waiting.
func TestWaitBudget(t *testing.T) {
	takePauses()
	srv, hits := limited(t, http.StatusTooManyRequests, "7", 99)
	cl := &Client{BaseURL: srv.URL, WaitBudget: 10 * time.Second}
	_, err := cl.Orgs(context.Background())
	if err == nil || !strings.Contains(err.Error(), "budget") || !strings.Contains(err.Error(), "429") {
		t.Fatalf("err = %v, want the budget error wrapping the 429", err)
	}
	if p := takePauses(); len(p) != 1 || p[0] != 7*time.Second || *hits != 2 {
		t.Errorf("pauses=%v hits=%d, want one 7s pause and 2 requests", p, *hits)
	}
	// The budget is per Client, not per page: 3 of the 10 s remain, a new page
	// cannot wait 7 s, but exactly the remainder is allowed.
	if cl.waited != 7*time.Second {
		t.Errorf("waited = %v, want 7s", cl.waited)
	}
	if !cl.spend(3 * time.Second) {
		t.Error("spending exactly the remainder must be allowed")
	}
	if cl.spend(time.Nanosecond) {
		t.Error("spending past the budget must be refused")
	}
	if got := (&Client{}).budget(); got != defaultWaitBudget {
		t.Errorf("default budget = %v, want %v", got, defaultWaitBudget)
	}
}

// Malformed JSON is content, not transport: final after one request.
func TestMalformedJSONFinal(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		fmt.Fprint(w, `{"not": a list`)
	}))
	defer srv.Close()
	_, err := (&Client{BaseURL: srv.URL}).Orgs(context.Background())
	if err == nil || !strings.Contains(err.Error(), "decode") || hits != 1 {
		t.Errorf("err=%v hits=%d, want a decode error after 1", err, hits)
	}
}

// A 5xx body is drained so the retry reuses the connection.
func TestErrorBodyDrainedForReuse(t *testing.T) {
	var conns, hits int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&hits, 1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, strings.Repeat("x", 32<<10))
			return
		}
		fmt.Fprint(w, `[{"login":"go-gfx"}]`)
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			atomic.AddInt32(&conns, 1)
		}
	}
	srv.Start()
	defer srv.Close()
	cl := &Client{BaseURL: srv.URL, HTTP: &http.Client{Transport: &http.Transport{}}}
	if _, err := cl.Orgs(context.Background()); err != nil {
		t.Fatal(err)
	}
	if conns != 1 {
		t.Errorf("connections = %d over 3 requests, want 1 (body drained)", conns)
	}
}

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
	saved, savedPause := retryWait, pause
	retryWait, pause = func(int) time.Duration { return time.Hour }, realPause
	defer func() { retryWait, pause = saved, savedPause }()

	srv, hits := failing(t, http.StatusServiceUnavailable, 99)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	if _, err := (&Client{BaseURL: srv.URL, WaitBudget: 2 * time.Hour}).Orgs(ctx); err == nil {
		t.Fatal("want an error once cancelled")
	}
	if d := time.Since(start); d > 10*time.Second || *hits != 1 {
		t.Errorf("took %v over %d requests, want a prompt stop after 1", d, *hits)
	}

	// Already cancelled when the failure arrives: no wait is even started.
	done, stop := context.WithCancel(context.Background())
	stop()
	if _, err := (&Client{BaseURL: srv.URL, WaitBudget: 2 * time.Hour}).Orgs(done); err == nil {
		t.Fatal("want an error on a cancelled context")
	}
}
