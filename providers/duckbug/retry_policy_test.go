package duckbugprovider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/duckbugio/duckbug-go/core"
)

// retryPolicyVersion is the major.minor of the shared policy shouldRetry implements.
const retryPolicyVersion = "1.0"

type retryPolicy struct {
	SpecVersion      string `json:"specVersion"`
	TransportFailure struct {
		Retry bool `json:"retry"`
	} `json:"transportFailure"`
	Rules []struct {
		Match struct {
			Status        int  `json:"status"`
			StatusAtLeast int  `json:"statusAtLeast"`
			Always        bool `json:"always"`
		} `json:"match"`
		Retry bool `json:"retry"`
	} `json:"rules"`
	Cases []struct {
		Status int  `json:"status"`
		Retry  bool `json:"retry"`
	} `json:"cases"`
}

func (p retryPolicy) decide(t *testing.T, status int) bool {
	t.Helper()
	for _, rule := range p.Rules {
		match := rule.Match
		if match.Always || (match.Status != 0 && match.Status == status) ||
			(match.StatusAtLeast != 0 && status >= match.StatusAtLeast) {
			return rule.Retry
		}
	}
	t.Fatalf("no rule matches status %d", status)
	return false
}

func TestShouldRetryMatchesSharedPolicy(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "schemas", "retry-policy.json"))
	if err != nil {
		t.Fatal(err)
	}
	var policy retryPolicy
	if err := json.Unmarshal(raw, &policy); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(policy.SpecVersion, retryPolicyVersion+".") {
		t.Fatalf("vendored policy is %s, this SDK implements %s", policy.SpecVersion, retryPolicyVersion)
	}
	if len(policy.Rules) == 0 || len(policy.Cases) == 0 {
		t.Fatal("the vendored policy has no rules or no cases")
	}
	if got := shouldRetry(core.TransportResult{ErrorMessage: "dial failed"}); got != policy.TransportFailure.Retry {
		t.Fatalf("transport failure: got %t, want %t", got, policy.TransportFailure.Retry)
	}
	for status := 200; status <= 599; status++ {
		if got, want := shouldRetry(core.TransportResult{StatusCode: status}), policy.decide(t, status); got != want {
			t.Errorf("status %d: got %t, want %t", status, got, want)
		}
	}
	for _, c := range policy.Cases {
		if got := shouldRetry(core.TransportResult{StatusCode: c.Status}); got != c.Retry {
			t.Errorf("case %d: got %t, want %t", c.Status, got, c.Retry)
		}
	}
}

func TestHTTPTransportRespectsRetryAfter(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		header   string
		requests int32
		minWait  time.Duration
	}{
		{name: "waits for a short value", header: "1", requests: 2, minWait: time.Second},
		{name: "stops at a long value", header: "3600", requests: 1},
		{name: "ignores an unreadable value", header: "soon", requests: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if requests.Add(1) > 1 {
					w.WriteHeader(http.StatusCreated)
					return
				}
				w.Header().Set("Retry-After", tc.header)
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			defer server.Close()

			transport := NewHTTPTransport(HTTPTransportConfig{
				Client: server.Client(), MaxRetries: 2, RetryDelay: time.Millisecond,
			})
			started := time.Now()
			result := transport.Send(context.Background(), server.URL, core.EventTypeLog, map[string]any{"message": "hello"})
			elapsed := time.Since(started)

			if got := requests.Load(); got != tc.requests {
				t.Fatalf("expected %d request(s), got %d", tc.requests, got)
			}
			if result.IsSuccess() != (tc.requests > 1) {
				t.Fatalf("unexpected result: %+v", result)
			}
			if elapsed < tc.minWait || (tc.minWait == 0 && elapsed > 900*time.Millisecond) {
				t.Fatalf("unexpected wait of %s", elapsed)
			}
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()

	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	for value, want := range map[string]time.Duration{
		"":                              0,
		"-1":                            0,
		"3":                             3 * time.Second,
		"5":                             5 * time.Second,
		"Fri, 01 Jan 2027 12:00:02 GMT": 2 * time.Second,
		"Fri, 01 Jan 2027 11:00:00 GMT": 0,
	} {
		if got := parseRetryAfter(value, now); got != want {
			t.Errorf("%q: got %s, want %s", value, got, want)
		}
	}
	for _, value := range []string{"6", "9223372036854775807", "Sat, 02 Jan 2027 12:00:00 GMT"} {
		if got := parseRetryAfter(value, now); got <= maxRetryAfter {
			t.Errorf("%q: %s must be over the limit", value, got)
		}
	}
}

func TestBatchEndKeepsBothLimits(t *testing.T) {
	t.Parallel()

	event := map[string]any{"message": strings.Repeat("x", 100)}
	items := []map[string]any{event, event, event}
	encoded, err := json.Marshal(items[:2])
	if err != nil {
		t.Fatal(err)
	}
	if got := batchEnd(items, 0, len(encoded)+1); got != 2 {
		t.Fatalf("expected two events to fit, got %d", got)
	}
	if got := batchEnd(items, 2, len(encoded)+1); got != 3 {
		t.Fatalf("expected the rest to follow, got %d", got)
	}
	if got := batchEnd(items, 0, 10); got != 1 {
		t.Fatalf("expected an oversized event to travel alone, got %d", got)
	}
	if got := batchEnd(make([]map[string]any, maxBatchSize+1), 0, maxBatchBytes); got != maxBatchSize {
		t.Fatalf("expected %d events, got %d", maxBatchSize, got)
	}
}
