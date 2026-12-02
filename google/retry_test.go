package google

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newTestRetryTransport() *retryTransport {
	return &retryTransport{
		base:       http.DefaultTransport,
		maxRetries: 3,
		baseDelay:  time.Millisecond,
		maxDelay:   5 * time.Millisecond,
	}
}

// newFlakyServer returns a server that responds with failStatus for the first failCount requests, then 200.
// It records the body of every request received.
func newFlakyServer(t *testing.T, failStatus, failCount int) (*httptest.Server, *atomic.Int32, *[]string) {
	t.Helper()
	var calls atomic.Int32
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if int(calls.Add(1)) <= failCount {
			w.WriteHeader(failStatus)
			_, _ = w.Write([]byte(`{"error":"rate limited"}`))
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls, &bodies
}

func TestRetryTransport(t *testing.T) {
	tests := []struct {
		name       string
		failStatus int
		failCount  int
		wantStatus int
		wantCalls  int32
	}{
		{name: "success on first try", failStatus: http.StatusTooManyRequests, failCount: 0, wantStatus: 200, wantCalls: 1},
		{name: "429 then success", failStatus: http.StatusTooManyRequests, failCount: 2, wantStatus: 200, wantCalls: 3},
		{name: "503 then success", failStatus: http.StatusServiceUnavailable, failCount: 1, wantStatus: 200, wantCalls: 2},
		{name: "429 exhausts retries", failStatus: http.StatusTooManyRequests, failCount: 10, wantStatus: 429, wantCalls: 4},
		{name: "404 not retried", failStatus: http.StatusNotFound, failCount: 10, wantStatus: 404, wantCalls: 1},
		{name: "409 not retried", failStatus: http.StatusConflict, failCount: 10, wantStatus: 409, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, calls, _ := newFlakyServer(t, tt.failStatus, tt.failCount)
			client := &http.Client{Transport: newTestRetryTransport()}

			resp, err := client.Get(srv.URL)
			require.NoError(t, err)
			defer resp.Body.Close()

			require.Equal(t, tt.wantStatus, resp.StatusCode)
			require.Equal(t, tt.wantCalls, calls.Load())
		})
	}
}

func TestRetryTransport_ReplaysBody(t *testing.T) {
	srv, calls, bodies := newFlakyServer(t, http.StatusTooManyRequests, 2)
	client := &http.Client{Transport: newTestRetryTransport()}

	payload := `{"email":"someone@example.com","role":"MEMBER"}`
	resp, err := client.Post(srv.URL, "application/json", strings.NewReader(payload))
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, int32(3), calls.Load())
	require.Equal(t, []string{payload, payload, payload}, *bodies)
}

func TestRetryTransport_NonReplayableBodyNotRetried(t *testing.T) {
	srv, calls, _ := newFlakyServer(t, http.StatusTooManyRequests, 10)
	client := &http.Client{Transport: newTestRetryTransport()}

	// io.NopCloser hides the concrete reader type, so http.NewRequest can't set GetBody
	req, err := http.NewRequest(http.MethodPost, srv.URL, io.NopCloser(strings.NewReader("data")))
	require.NoError(t, err)
	require.Nil(t, req.GetBody)

	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	require.Equal(t, int32(1), calls.Load())
}

func TestRetryTransport_ContextCanceled(t *testing.T) {
	srv, calls, _ := newFlakyServer(t, http.StatusTooManyRequests, 10)
	rt := newTestRetryTransport()
	rt.baseDelay = time.Hour
	rt.maxDelay = time.Hour
	client := &http.Client{Transport: rt}

	// Cancel rather than set a deadline: with a deadline, the transport wouldn't start the wait at all
	cause := errors.New("test cause")
	ctx, cancel := context.WithCancelCause(t.Context())
	time.AfterFunc(50*time.Millisecond, func() { cancel(cause) })
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	require.NoError(t, err)

	start := time.Now()
	_, err = client.Do(req)
	require.ErrorIs(t, err, cause)
	require.GreaterOrEqual(t, time.Since(start), 40*time.Millisecond, "should have been waiting when canceled")
	require.Less(t, time.Since(start), 5*time.Second)
	require.Equal(t, int32(1), calls.Load())
}

func TestRetryTransport_Backoff(t *testing.T) {
	rt := &retryTransport{baseDelay: time.Second, maxDelay: 32 * time.Second}

	for _, attempt := range []int{0, 1, 2, 3, 4, 5, 6, 34, 63, 64, 100} {
		want := 32 * time.Second
		if attempt < 6 {
			want = time.Second << attempt
		}
		got := rt.backoff(attempt, "")
		require.GreaterOrEqual(t, got, want/2, "attempt %d", attempt)
		require.LessOrEqual(t, got, want, "attempt %d", attempt)
	}

	require.Equal(t, 7*time.Second, rt.backoff(0, "7"), "Retry-After should be honored")
	require.Equal(t, 32*time.Second, rt.backoff(0, "3600"), "Retry-After should be capped")
}

func TestParseRetryAfter(t *testing.T) {
	tests := []struct {
		name   string
		value  string
		want   time.Duration
		wantOK bool
	}{
		{name: "empty", value: "", wantOK: false},
		{name: "seconds", value: "5", want: 5 * time.Second, wantOK: true},
		{name: "negative seconds", value: "-5", want: 0, wantOK: true},
		{name: "past date", value: "Wed, 21 Oct 2015 07:28:00 GMT", want: 0, wantOK: true},
		{name: "garbage", value: "soon", wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseRetryAfter(tt.value)
			require.Equal(t, tt.wantOK, ok)
			require.Equal(t, tt.want, got)
		})
	}

	future := time.Now().Add(10 * time.Second).UTC().Format(http.TimeFormat)
	got, ok := parseRetryAfter(future)
	require.True(t, ok)
	require.InDelta(t, 10*time.Second, got, float64(2*time.Second))
}

func TestRetryTransport_5xxRetriedOnlyForIdempotentMethods(t *testing.T) {
	tests := []struct {
		method    string
		wantCalls int32
	}{
		{method: http.MethodGet, wantCalls: 2},
		{method: http.MethodPut, wantCalls: 2},
		{method: http.MethodDelete, wantCalls: 2},
		{method: http.MethodPost, wantCalls: 1},
		{method: http.MethodPatch, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			srv, calls, _ := newFlakyServer(t, http.StatusServiceUnavailable, 1)
			client := &http.Client{Transport: newTestRetryTransport()}

			req, err := http.NewRequestWithContext(t.Context(), tt.method, srv.URL, strings.NewReader("data"))
			require.NoError(t, err)
			resp, err := client.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			require.Equal(t, tt.wantCalls, calls.Load())
		})
	}
}

func TestRetryTransport_NoRetryPastDeadline(t *testing.T) {
	srv, calls, _ := newFlakyServer(t, http.StatusTooManyRequests, 10)
	rt := newTestRetryTransport()
	rt.baseDelay = time.Hour
	rt.maxDelay = time.Hour
	client := &http.Client{Transport: rt}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	require.NoError(t, err)

	start := time.Now()
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode, "should return the 429 rather than a context error")
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Contains(t, string(body), "rate limited", "the response body should still be readable")
	require.Less(t, time.Since(start), 5*time.Second)
	require.Equal(t, int32(1), calls.Load())
}
