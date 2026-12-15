package api

import (
	"fmt"
	"net/http"
	"sync"
	"time"
)

// WithRequestControls returns an independent client configuration for a caller that
// needs a hard per-HTTP-attempt timeout and/or a hard total-attempt ceiling.
//
// Unlike wrapping SendMessage in one context deadline, the timeout is applied to
// http.Client, so every retry receives its own budget. maxAttempts also caps the
// client's internal retry loop; the RoundTripper ceiling is a second, independent
// guard for cache-adaptation and fallback paths that do not consume the ordinary
// retry counter. A zero value leaves that dimension unchanged.
//
// The returned client preserves the existing metrics/event hooks and endpoint
// configuration. It never mutates the source client or its shared http.Client.
func (c *Client) WithRequestControls(timeout time.Duration, maxAttempts int) *Client {
	if c == nil {
		return nil
	}
	clone := c.ConfiguredCloneFull(
		c.BaseURL, c.APIKey, c.Model, c.FallbackModels,
		c.FallbackBaseURL, c.FallbackAPIKey,
	)
	// ConfiguredCloneFull intentionally predates these fields. Request-controlled
	// isolated calls must retain them rather than silently changing model behavior.
	clone.FirstTokenTimeout = c.FirstTokenTimeout
	clone.CallTimeout = c.CallTimeout
	clone.DeadlineRetryBase = c.DeadlineRetryBase
	clone.ForceToolChoiceAny = c.ForceToolChoiceAny
	clone.CallInterceptors = append([]CallInterceptor(nil), c.CallInterceptors...)

	var httpClient http.Client
	if c.Client != nil {
		httpClient = *c.Client
	}
	clone.Client = &httpClient
	if timeout > 0 {
		clone.Client.Timeout = timeout
		clone.requestTimeoutHard = true
	}
	if maxAttempts > 0 {
		// RetryCount is the number of *additional* attempts. Its zero value means
		// the historical default (4), so one total attempt must use -1.
		clone.RetryCount = maxAttempts - 1
		if maxAttempts == 1 {
			clone.RetryCount = -1
		}
		// Controlled planning calls deliberately use the conservative built-in
		// status set. In particular, a model-specific RetryStatuses containing
		// 400 must not turn contract errors into blind retries on this path.
		clone.RetryStatuses = nil
		base := clone.Client.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		clone.Client.Transport = &attemptCeilingTransport{base: base, max: maxAttempts}
	}
	return clone
}

// attemptCeilingTransport is the final backstop against extra HTTP requests from
// retry paths outside the ordinary for-loop (notably fallback/cache adaptation).
// The normal retry count should stop the loop first; reaching this error means a
// non-standard path tried to exceed the explicit request budget.
type attemptCeilingTransport struct {
	base http.RoundTripper
	max  int

	mu       sync.Mutex
	attempts int
}

func (t *attemptCeilingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	if t.attempts >= t.max {
		t.mu.Unlock()
		return nil, fmt.Errorf("llm request total attempt ceiling reached (%d)", t.max)
	}
	t.attempts++
	t.mu.Unlock()
	return t.base.RoundTrip(req)
}
