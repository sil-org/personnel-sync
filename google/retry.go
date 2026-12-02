package google

import (
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"

	"github.com/sil-org/personnel-sync/v8/internal"
)

const (
	defaultMaxRetries     = 5
	defaultRetryBaseDelay = time.Second
	defaultRetryMaxDelay  = 32 * time.Second
)

// retryTransport is an http.RoundTripper that retries requests that fail with a rate-limit (429) or transient
// server error (5xx) response, using exponential backoff with jitter. If the response includes a Retry-After
// header, it is honored (up to maxDelay).
//
// A 429 means the request wasn't processed, so it is retried for any method. A 5xx might come after the server has
// already acted on the request, so it is retried only for idempotent methods: retrying a POST could, for example,
// create a second contact.
//
// If the request's context is done during a wait, RoundTrip returns the context's cause. If the context's deadline
// would arrive before a retry could be sent, RoundTrip doesn't wait, and returns the last response instead.
type retryTransport struct {
	base       http.RoundTripper
	maxRetries int
	baseDelay  time.Duration
	maxDelay   time.Duration
}

func newRetryTransport(base http.RoundTripper) *retryTransport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &retryTransport{
		base:       base,
		maxRetries: defaultMaxRetries,
		baseDelay:  defaultRetryBaseDelay,
		maxDelay:   defaultRetryMaxDelay,
	}
}

func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		resp, err := t.base.RoundTrip(req)
		if err != nil || !t.shouldRetry(req, resp, attempt) {
			return resp, err
		}

		delay := t.backoff(attempt, resp.Header.Get("Retry-After"))

		// Don't wait for a retry that the deadline won't allow; return this response so the error says what happened
		if deadline, ok := req.Context().Deadline(); ok && time.Until(deadline) <= delay {
			return resp, nil
		}

		log.Printf("Google API returned %d for %s %s, retrying in %s (retry %d of %d)",
			resp.StatusCode, req.Method, req.URL.Path, delay.Round(time.Millisecond), attempt+1, t.maxRetries)

		// Drain and close the body so the connection can be reused
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()

		if err := internal.Sleep(req.Context(), delay); err != nil {
			return nil, err
		}

		if req, err = cloneForRetry(req); err != nil {
			return nil, err
		}
	}
}

// shouldRetry reports whether req, which got resp on the given attempt, should be sent again.
func (t *retryTransport) shouldRetry(req *http.Request, resp *http.Response, attempt int) bool {
	return attempt < t.maxRetries && isRetryable(req.Method, resp.StatusCode) && canReplayBody(req)
}

// canReplayBody reports whether req's body, if any, can be sent again.
func canReplayBody(req *http.Request) bool {
	return req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
}

// cloneForRetry returns a copy of req with a fresh body. RoundTrippers must not modify the caller's request.
func cloneForRetry(req *http.Request) (*http.Request, error) {
	clone := req.Clone(req.Context())
	if req.Body == nil || req.Body == http.NoBody {
		return clone, nil
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	clone.Body = body
	return clone, nil
}

// backoff returns the delay before the next retry. It uses the Retry-After header if present, otherwise exponential
// backoff with "equal jitter" (a random value between half and all of the exponential delay). Never exceeds maxDelay.
func (t *retryTransport) backoff(attempt int, retryAfter string) time.Duration {
	if d, ok := parseRetryAfter(retryAfter); ok {
		return min(d, t.maxDelay)
	}

	// Double baseDelay once per attempt, stopping at maxDelay (a plain shift could overflow)
	d := min(t.baseDelay, t.maxDelay)
	for range attempt {
		if d >= t.maxDelay/2 {
			d = t.maxDelay
			break
		}
		d *= 2
	}
	half := d / 2
	return half + rand.N(d-half+1)
}

// parseRetryAfter parses a Retry-After header value, which may be a number of seconds or an HTTP date.
func parseRetryAfter(value string) (time.Duration, bool) {
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		return max(time.Duration(seconds)*time.Second, 0), true
	}
	if t, err := http.ParseTime(value); err == nil {
		return max(time.Until(t), 0), true
	}
	return 0, false
}

func isRetryable(method string, code int) bool {
	switch code {
	case http.StatusTooManyRequests:
		return true
	case http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return isIdempotent(method)
	default:
		return false
	}
}

func isIdempotent(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete:
		return true
	default:
		return false
	}
}
