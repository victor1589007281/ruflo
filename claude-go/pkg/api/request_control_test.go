package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestWithRequestControlsCapsTotalAttempts(t *testing.T) {
	for _, maxAttempts := range []int{1, 2, 3} {
		t.Run(http.StatusText(500)+"/"+string(rune('0'+maxAttempts)), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"type":"server_error","message":"unavailable"}}`))
			}))
			defer srv.Close()
			c := newRetryTestClient(t, srv)
			c.RetryCount = 4
			sourceTimeout := c.Client.Timeout
			controlled := c.WithRequestControls(0, maxAttempts)
			if _, err := controlled.SendMessage(context.Background(), textMessages(), nil, nil, 16); err == nil {
				t.Fatal("503 must fail")
			}
			if got := int(calls.Load()); got != maxAttempts {
				t.Fatalf("HTTP attempts = %d, want %d", got, maxAttempts)
			}
			if c.RetryCount != 4 || c.Client.Timeout != sourceTimeout {
				t.Fatalf("source client was mutated: retry=%d timeout=%v", c.RetryCount, c.Client.Timeout)
			}
		})
	}
}

func TestWithRequestControlsPreservesBehaviorAndUsesConservativeStatuses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"bad contract"}}`))
	}))
	defer srv.Close()
	c := newRetryTestClient(t, srv)
	c.FirstTokenTimeout = 17 * time.Second
	c.CallTimeout = 19 * time.Second
	c.DeadlineRetryBase = 23 * time.Millisecond
	c.ForceToolChoiceAny = true
	c.RetryStatuses = []int{400}
	hook := func(LLMCallRecord) {}
	c.OnLLMMetrics = hook
	controlled := c.WithRequestControls(75*time.Millisecond, 2)
	if controlled.Client == c.Client || controlled.Client.Transport == c.Client.Transport {
		t.Fatal("controlled HTTP client/transport must be independent")
	}
	if controlled.Client.Timeout != 75*time.Millisecond || c.Client.Timeout == 75*time.Millisecond {
		t.Fatalf("timeout not isolated: controlled=%v source=%v", controlled.Client.Timeout, c.Client.Timeout)
	}
	if controlled.FirstTokenTimeout != c.FirstTokenTimeout || controlled.CallTimeout != c.CallTimeout ||
		controlled.DeadlineRetryBase != c.DeadlineRetryBase || !controlled.ForceToolChoiceAny || controlled.OnLLMMetrics == nil {
		t.Fatal("request controls dropped model behavior or metrics hook")
	}
	if controlled.retryableStatus(400) {
		t.Fatal("planning request controls must not blindly retry a model-specific 400 policy")
	}
	if _, err := controlled.SendMessage(context.Background(), textMessages(), nil, nil, 16); err == nil {
		t.Fatal("400 must fail")
	}
	// The handler above intentionally does not count; issue a second counted request
	// with a transport wrapper to pin the one-attempt 400 behavior without sleeping.
	var counted atomic.Int32
	base := controlled.Client.Transport
	controlled.Client.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		counted.Add(1)
		return base.RoundTrip(req)
	})
	_, _ = controlled.SendMessage(context.Background(), textMessages(), nil, nil, 16)
	if counted.Load() != 1 {
		t.Fatalf("400 attempts = %d, want 1", counted.Load())
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
