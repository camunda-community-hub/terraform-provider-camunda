package provider

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func response(status int, header http.Header, body string) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

// recordingTransport answers with the given statuses in order and records what it saw.
func recordingTransport(statuses []int, header http.Header) (*rateLimitTransport, *[]string, *[]time.Duration) {
	var bodies []string
	var sleeps []time.Duration

	attempt := 0
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := ""
		if req.Body != nil {
			b, _ := io.ReadAll(req.Body)
			body = string(b)
		}
		bodies = append(bodies, body)

		status := statuses[min(attempt, len(statuses)-1)]
		attempt++
		return response(status, header, "status "+http.StatusText(status)), nil
	})

	tr := newRateLimitTransport(base)
	tr.sleep = func(ctx context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return ctx.Err()
	}
	return tr, &bodies, &sleeps
}

// newPost builds a replayable POST, as made through withReplayableWrite.
func newPost(t *testing.T, ctx context.Context) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(withReplayableWrite(ctx), http.MethodPost, "http://console.test/members/a@b.c", strings.NewReader(`{"roles":["admin"]}`))
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestRateLimitTransportRetriesUntilSuccess(t *testing.T) {
	tr, bodies, sleeps := recordingTransport([]int{429, 429, 200}, nil)

	resp, err := tr.RoundTrip(newPost(t, context.Background()))
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if len(*bodies) != 3 {
		t.Fatalf("attempts = %d, want 3", len(*bodies))
	}
	for i, body := range *bodies {
		if body != `{"roles":["admin"]}` {
			t.Errorf("attempt %d sent body %q, want the original body", i, body)
		}
	}
	if len(*sleeps) != 2 {
		t.Fatalf("slept %d times, want 2", len(*sleeps))
	}
}

func TestRateLimitTransportBackoffGrowsWithJitterAndIsCapped(t *testing.T) {
	tr, _, sleeps := recordingTransport([]int{429}, nil)
	tr.maxRetries = 8
	tr.maxWait = time.Hour

	resp, err := tr.RoundTrip(newPost(t, context.Background()))
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if len(*sleeps) != 8 {
		t.Fatalf("slept %d times, want 8", len(*sleeps))
	}
	for attempt, got := range *sleeps {
		full := min(tr.minBackoff<<attempt, tr.maxBackoff)
		if got < full/2 || got > full {
			t.Errorf("attempt %d slept %s, want between %s and %s", attempt, got, full/2, full)
		}
	}
}

func TestRateLimitTransportHonorsRetryAfter(t *testing.T) {
	tr, _, sleeps := recordingTransport([]int{429, 200}, http.Header{"Retry-After": []string{"3"}})

	if _, err := tr.RoundTrip(newPost(t, context.Background())); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}

	if len(*sleeps) != 1 || (*sleeps)[0] != 3*time.Second {
		t.Errorf("slept %v, want [3s]", *sleeps)
	}
}

func TestRateLimitTransportReturnsThe429WhenRetryAfterExceedsTheBudget(t *testing.T) {
	for name, retryAfter := range map[string]string{
		"longer than the budget":         "3600",
		"overflows a duration":           "9223372037",
		"saturates to the maximum value": "9223372036",
		"larger than int64":              "99999999999999999999",
	} {
		t.Run(name, func(t *testing.T) {
			tr, bodies, sleeps := recordingTransport([]int{429, 200}, http.Header{"Retry-After": []string{retryAfter}})

			resp, err := tr.RoundTrip(newPost(t, context.Background()))
			if err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()

			// Waiting less than asked would only produce another 429.
			if resp.StatusCode != http.StatusTooManyRequests || len(*sleeps) != 0 || len(*bodies) != 1 {
				t.Errorf("status = %d, sleeps = %v, attempts = %d; want the 429 returned without waiting or retrying",
					resp.StatusCode, *sleeps, len(*bodies))
			}
		})
	}
}

func TestRateLimitTransportGivesUpWithLastResponse(t *testing.T) {
	tr, bodies, _ := recordingTransport([]int{429}, nil)
	tr.maxRetries = 2

	resp, err := tr.RoundTrip(newPost(t, context.Background()))
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429", resp.StatusCode)
	}
	if got, _ := io.ReadAll(resp.Body); !strings.Contains(string(got), "Too Many Requests") {
		t.Errorf("final response body was consumed or replaced: %q", got)
	}
	if len(*bodies) != 3 {
		t.Errorf("attempts = %d, want 1 try + 2 retries", len(*bodies))
	}
}

func TestRateLimitTransportRetriesGatewayErrors(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			tr, bodies, sleeps := recordingTransport([]int{status, 200}, nil)
			req, err := http.NewRequest(http.MethodGet, "http://console.test/regions", nil)
			if err != nil {
				t.Fatal(err)
			}

			resp, err := tr.RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}

			if resp.StatusCode != http.StatusOK {
				t.Errorf("status = %d, want 200", resp.StatusCode)
			}
			if len(*bodies) != 2 || len(*sleeps) != 1 {
				t.Errorf("attempts = %d, sleeps = %d, want 2 and 1", len(*bodies), len(*sleeps))
			}
		})
	}
}

func TestRateLimitTransportDoesNotRetryGatewayErrorsOfUnsafeWrites(t *testing.T) {
	tr, bodies, _ := recordingTransport([]int{http.StatusGatewayTimeout, 200}, nil)
	req, err := http.NewRequest(http.MethodPost, "http://console.test/clusters", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}

	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}

	if resp.StatusCode != http.StatusGatewayTimeout || len(*bodies) != 1 {
		t.Errorf("status = %d, attempts = %d, want 504 after 1 attempt", resp.StatusCode, len(*bodies))
	}
}

func conflictTransport(message string, conflicts int) (*rateLimitTransport, *int, *[]time.Duration) {
	var sleeps []time.Duration
	attempts := 0
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		attempts++
		if attempts <= conflicts {
			return response(http.StatusConflict, nil, `{"message":"`+message+`"}`), nil
		}
		return response(http.StatusOK, nil, "ok"), nil
	})
	tr := newRateLimitTransport(base)
	tr.sleep = func(ctx context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return ctx.Err()
	}
	return tr, &attempts, &sleeps
}

const secretsInProgress = "Another change to the connector secrets of this cluster is in progress. Try again."

func TestRateLimitTransportRetriesSecretsConflictOfUnmarkedPost(t *testing.T) {
	tr, attempts, sleeps := conflictTransport(secretsInProgress, 2)
	req, err := http.NewRequest(http.MethodPost, "http://console.test/clusters/c1/secrets", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}

	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}

	if resp.StatusCode != http.StatusOK || *attempts != 3 || len(*sleeps) != 2 {
		t.Errorf("status = %d, attempts = %d, sleeps = %d, want 200 after 3 attempts and 2 sleeps", resp.StatusCode, *attempts, len(*sleeps))
	}
}

func TestRateLimitTransportDoesNotRetryOtherConflicts(t *testing.T) {
	tr, attempts, _ := conflictTransport("Secret already exists", 5)
	req, err := http.NewRequest(http.MethodPost, "http://console.test/clusters/c1/secrets", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}

	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusConflict || *attempts != 1 {
		t.Errorf("status = %d, attempts = %d, want 409 after 1 attempt", resp.StatusCode, *attempts)
	}
	if !strings.Contains(string(body), "already exists") {
		t.Errorf("body = %q, want the original body to stay readable", body)
	}
}

func TestRateLimitTransportDoesNotRetryUnrelatedInProgressConflicts(t *testing.T) {
	tr, attempts, _ := conflictTransport("Another change to this cluster is in progress. Try again.", 5)
	req, err := http.NewRequest(http.MethodPost, "http://console.test/clusters/c1/secrets", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}

	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}

	if resp.StatusCode != http.StatusConflict || *attempts != 1 {
		t.Errorf("status = %d, attempts = %d, want 409 after 1 attempt", resp.StatusCode, *attempts)
	}
}

func TestRateLimitTransportSecretsConflictStopsAtMaxRetries(t *testing.T) {
	tr, attempts, _ := conflictTransport(secretsInProgress, 1000)
	tr.maxWait = time.Hour
	req, err := http.NewRequest(http.MethodPost, "http://console.test/clusters/c1/secrets", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}

	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}

	if resp.StatusCode != http.StatusConflict || *attempts != tr.maxRetries+1 {
		t.Errorf("status = %d, attempts = %d, want 409 after %d attempts", resp.StatusCode, *attempts, tr.maxRetries+1)
	}
}

func TestRateLimitTransportSecretsConflictStopsAtMaxWait(t *testing.T) {
	tr, _, sleeps := conflictTransport(secretsInProgress, 1000)
	tr.maxWait = time.Second
	tr.minBackoff = 400 * time.Millisecond
	req, err := http.NewRequest(http.MethodDelete, "http://console.test/clusters/c1/secrets/x", nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := tr.RoundTrip(req); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}

	var total time.Duration
	for _, d := range *sleeps {
		total += d
	}
	if total > tr.maxWait {
		t.Errorf("waited %s, want at most %s", total, tr.maxWait)
	}
}

func TestRateLimitTransportDoesNotRetryOtherStatuses(t *testing.T) {
	tr, bodies, _ := recordingTransport([]int{500}, nil)

	if _, err := tr.RoundTrip(newPost(t, context.Background())); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}

	if len(*bodies) != 1 {
		t.Errorf("attempts = %d, want 1", len(*bodies))
	}
}

func TestRateLimitTransportStopsWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	tr, bodies, _ := recordingTransport([]int{429}, nil)
	tr.sleep = func(ctx context.Context, d time.Duration) error {
		cancel()
		return ctx.Err()
	}

	_, err := tr.RoundTrip(newPost(t, ctx))

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(*bodies) != 1 {
		t.Errorf("attempts = %d, want 1", len(*bodies))
	}
}

func TestRateLimitTransportDoesNotRetryBodiesItCannotReplay(t *testing.T) {
	tr, bodies, _ := recordingTransport([]int{429}, nil)

	req := newPost(t, context.Background())
	req.GetBody = nil

	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusTooManyRequests || len(*bodies) != 1 {
		t.Errorf("status = %d, attempts = %d, want the first 429 returned", resp.StatusCode, len(*bodies))
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)

	tests := map[string]struct {
		value string
		want  time.Duration
		ok    bool
	}{
		"empty":     {"", 0, false},
		"seconds":   {"7", 7 * time.Second, true},
		"zero":      {"0", 0, true},
		"negative":  {"-1", 0, false},
		"http date": {now.Add(10 * time.Second).Format(http.TimeFormat), 10 * time.Second, true},
		"past date": {now.Add(-time.Minute).Format(http.TimeFormat), 0, true},
		"garbage":   {"soon", 0, false},
		"overflows when converted to nanoseconds":  {"9223372037", time.Duration(math.MaxInt64), true},
		"larger than int64":                        {"99999999999999999999", time.Duration(math.MaxInt64), true},
		"largest value that still fits a duration": {"9223372036", 9223372036 * time.Second, true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := retryAfter(tc.value, now)
			if got != tc.want || ok != tc.ok {
				t.Errorf("retryAfter(%q) = %s, %v; want %s, %v", tc.value, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestRateLimitTransportDoesNotReplayUnsafeWrites(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			tr, bodies, _ := recordingTransport([]int{429, 200}, nil)

			req, err := http.NewRequest(method, "http://console.test/clusters", strings.NewReader(`{"name":"c"}`))
			if err != nil {
				t.Fatal(err)
			}

			resp, err := tr.RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()

			if resp.StatusCode != http.StatusTooManyRequests || len(*bodies) != 1 {
				t.Errorf("status = %d, attempts = %d, want the first 429 returned without a retry", resp.StatusCode, len(*bodies))
			}
		})
	}
}

func TestRateLimitTransportReplaysIdempotentMethods(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			tr, bodies, _ := recordingTransport([]int{429, 200}, nil)

			req, err := http.NewRequest(method, "http://console.test/clusters/c1", nil)
			if err != nil {
				t.Fatal(err)
			}

			resp, err := tr.RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()

			if resp.StatusCode != http.StatusOK || len(*bodies) != 2 {
				t.Errorf("status = %d, attempts = %d, want a retry that succeeds", resp.StatusCode, len(*bodies))
			}
		})
	}
}

func TestRateLimitTransportStopsWhenTotalWaitWouldExceedBudget(t *testing.T) {
	tr, bodies, sleeps := recordingTransport([]int{429}, http.Header{"Retry-After": []string{"30"}})
	tr.maxWait = 70 * time.Second

	resp, err := tr.RoundTrip(newPost(t, context.Background()))
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("status = %d, want the last 429", resp.StatusCode)
	}
	// Two 30s waits fit into 70s, a third would not.
	if len(*sleeps) != 2 || len(*bodies) != 3 {
		t.Errorf("slept %d times over %d attempts, want 2 waits and 3 attempts", len(*sleeps), len(*bodies))
	}
}

func TestRateLimitTransportDefaultsStayWithinTheWaitBudget(t *testing.T) {
	tr, _, sleeps := recordingTransport([]int{429}, http.Header{"Retry-After": []string{"30"}})

	resp, err := tr.RoundTrip(newPost(t, context.Background()))
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var total time.Duration
	for _, d := range *sleeps {
		total += d
	}
	if total > tr.maxWait {
		t.Errorf("waited %s in total, want at most %s", total, tr.maxWait)
	}
}

// bodyTracker counts the bodies handed out by GetBody and how many were closed.
type bodyTracker struct{ opened, closed int }

func (b *bodyTracker) getBody() (io.ReadCloser, error) {
	b.opened++
	return &trackedBody{Reader: strings.NewReader(`{}`), tracker: b}, nil
}

type trackedBody struct {
	io.Reader
	tracker *bodyTracker
}

func (b *trackedBody) Close() error {
	b.tracker.closed++
	return nil
}

func TestRateLimitTransportDoesNotOpenBodiesItNeverSends(t *testing.T) {
	t.Run("wait budget exhausted", func(t *testing.T) {
		tr, _, _ := recordingTransport([]int{429}, http.Header{"Retry-After": []string{"30"}})
		tr.maxWait = 10 * time.Second

		tracker := &bodyTracker{}
		req := newPost(t, context.Background())
		req.GetBody = tracker.getBody

		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if tracker.opened != 0 {
			t.Errorf("opened %d bodies that were never sent", tracker.opened)
		}
	})

	t.Run("cancelled while waiting", func(t *testing.T) {
		tr, _, _ := recordingTransport([]int{429}, nil)
		tr.sleep = func(ctx context.Context, d time.Duration) error { return context.Canceled }

		tracker := &bodyTracker{}
		req := newPost(t, context.Background())
		req.GetBody = tracker.getBody

		if _, err := tr.RoundTrip(req); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if tracker.opened != 0 {
			t.Errorf("opened %d bodies that were never sent", tracker.opened)
		}
	})
}

func TestRateLimitTransportWaitsAtLeastMinBackoffForElapsedRetryAfter(t *testing.T) {
	past := time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)

	for name, value := range map[string]string{"zero seconds": "0", "past date": past} {
		t.Run(name, func(t *testing.T) {
			tr, _, sleeps := recordingTransport([]int{429, 200}, http.Header{"Retry-After": []string{value}})

			if _, err := tr.RoundTrip(newPost(t, context.Background())); err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}

			if len(*sleeps) != 1 || (*sleeps)[0] != tr.minBackoff {
				t.Errorf("slept %v, want [%s]", *sleeps, tr.minBackoff)
			}
		})
	}
}

type drainTracker struct {
	io.Reader
	read, closed bool
}

func (d *drainTracker) Read(p []byte) (int, error) {
	d.read = true
	return d.Reader.Read(p)
}

func (d *drainTracker) Close() error {
	d.closed = true
	return nil
}

func TestRateLimitTransportDrainsAndClosesDiscardedResponses(t *testing.T) {
	var discarded []*drainTracker
	calls := 0
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			body := &drainTracker{Reader: strings.NewReader("local_rate_limited")}
			discarded = append(discarded, body)
			return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}, Body: body}, nil
		}
		return response(http.StatusOK, nil, "ok"), nil
	})
	tr := newRateLimitTransport(base)
	tr.sleep = func(context.Context, time.Duration) error { return nil }

	if _, err := tr.RoundTrip(newPost(t, context.Background())); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}

	if len(discarded) != 1 || !discarded[0].read || !discarded[0].closed {
		t.Errorf("discarded 429 body must be drained and closed, got %+v", discarded)
	}
}

func TestSleepContext(t *testing.T) {
	t.Run("waits for the duration", func(t *testing.T) {
		start := time.Now()
		if err := sleepContext(context.Background(), 20*time.Millisecond); err != nil {
			t.Fatalf("sleepContext: %v", err)
		}
		if elapsed := time.Since(start); elapsed < 20*time.Millisecond {
			t.Errorf("returned after %s, want at least 20ms", elapsed)
		}
	})

	t.Run("returns early when the context is cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(10 * time.Millisecond)
			cancel()
		}()

		start := time.Now()
		err := sleepContext(ctx, time.Minute)

		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("did not return promptly after cancellation (%s)", elapsed)
		}
	})
}
