package nethttp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	duckbug "github.com/duckbugio/duckbug-go"
	"github.com/duckbugio/duckbug-go/pond"
)

type captureProvider struct {
	mu     sync.Mutex
	events []duckbug.Event
}

func (p *captureProvider) CaptureEvent(_ context.Context, event duckbug.Event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cloned := duckbug.Event{Type: event.Type}
	raw, _ := json.Marshal(event.Payload)
	_ = json.Unmarshal(raw, &cloned.Payload)
	p.events = append(p.events, cloned)
}

func TestMiddlewareAttachesRequestContext(t *testing.T) {
	t.Parallel()

	provider := &captureProvider{}
	duck := duckbug.NewDuck(duckbug.Config{
		Providers: []duckbug.Provider{provider},
		Pond: pond.New(pond.Config{
			EnvProvider: func() map[string]string { return nil },
		}),
	})

	handler := Middleware(duck, WithReadBody(true))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		duck.LogContext(r.Context(), "info", "request received", map[string]any{
			"password": "123456",
		})
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodPost, "https://example.com/checkout?token=abc", bytes.NewBufferString(`{"api_key":"secret","amount":42}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer secret")
	req.AddCookie(&http.Cookie{Name: "session_id", Value: "cookie-value"})

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 response, got %d", rec.Code)
	}
	if len(provider.events) != 1 {
		t.Fatalf("expected one captured event, got %d", len(provider.events))
	}

	payload := provider.events[0].Payload
	if payload["method"] != "POST" {
		t.Fatalf("expected POST method, got %#v", payload["method"])
	}
	if payload["url"] != "https://example.com/checkout?token=***" {
		t.Fatalf("expected token in url to be masked, got %#v", payload["url"])
	}
	headers := asMap(t, payload["headers"])
	if headers["Authorization"] != "***" {
		t.Fatalf("expected Authorization to be masked, got %#v", headers["Authorization"])
	}
	queryParams := asMap(t, payload["queryParams"])
	if queryParams["token"] != "***" {
		t.Fatalf("expected token query param to be masked, got %#v", queryParams["token"])
	}
	bodyParams := asMap(t, payload["bodyParams"])
	if bodyParams["api_key"] != "***" {
		t.Fatalf("expected api_key body field to be masked, got %#v", bodyParams["api_key"])
	}
	contextMap := asMap(t, payload["context"])
	if contextMap["password"] != "***" {
		t.Fatalf("expected custom context password to be masked, got %#v", contextMap["password"])
	}
}

func TestMiddlewareCapturesTransactionWhenEnabled(t *testing.T) {
	t.Parallel()

	provider := &captureProvider{}
	duck := duckbug.NewDuck(duckbug.Config{
		Providers: []duckbug.Provider{provider},
	})

	handler := Middleware(
		duck,
		WithCaptureTransactions(true),
		WithTransactionSampleRate(1),
	)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))

	req := httptest.NewRequest(http.MethodPost, "https://example.com/checkout", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if len(provider.events) != 1 {
		t.Fatalf("expected one captured event, got %d", len(provider.events))
	}
	if provider.events[0].Type != duckbug.EventTypeTransaction {
		t.Fatalf("expected transaction event, got %s", provider.events[0].Type)
	}
	if provider.events[0].Payload["transaction"] != "POST /checkout" {
		t.Fatalf("unexpected transaction name: %#v", provider.events[0].Payload["transaction"])
	}
}

func TestMiddlewareSkipsIgnoredPaths(t *testing.T) {
	t.Parallel()

	provider := &captureProvider{}
	duck := duckbug.NewDuck(duckbug.Config{
		Providers: []duckbug.Provider{provider},
	})

	handler := Middleware(
		duck,
		WithCaptureTransactions(true),
		WithTransactionSampleRate(1),
		WithIgnoredPaths("/health"),
		WithIgnoredPathPrefixes("/ingest/"),
	)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	for _, path := range []string{"/health", "/ingest/project:key/errors"} {
		req := httptest.NewRequest(http.MethodGet, "https://example.com"+path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
	}

	if len(provider.events) != 0 {
		t.Fatalf("expected ignored paths to produce no events, got %d", len(provider.events))
	}
}

func TestMiddlewareSkipsInternalSDKRequests(t *testing.T) {
	t.Parallel()

	provider := &captureProvider{}
	duck := duckbug.NewDuck(duckbug.Config{
		Providers: []duckbug.Provider{provider},
	})

	handler := Middleware(
		duck,
		WithCaptureTransactions(true),
		WithCaptureHandled5xx(true),
	)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))

	req := httptest.NewRequest(http.MethodPost, "https://example.com/ingest/project:key/logs", nil)
	req.Header.Set("X-DuckBug-Internal", "1")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if len(provider.events) != 0 {
		t.Fatalf("expected internal SDK request to be ignored, got %d events", len(provider.events))
	}
}

func TestMiddlewareCapturesHandled5xxWhenEnabled(t *testing.T) {
	t.Parallel()

	provider := &captureProvider{}
	duck := duckbug.NewDuck(duckbug.Config{
		Providers: []duckbug.Provider{provider},
	})

	handler := Middleware(
		duck,
		WithCaptureHandled5xx(true),
	)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"db exploded"}`))
	}))

	req := httptest.NewRequest(http.MethodPost, "https://example.com/checkout", nil)
	req.Header.Set("User-Agent", "duckbug-test")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 response, got %d", rec.Code)
	}
	if len(provider.events) != 1 {
		t.Fatalf("expected one captured event, got %d", len(provider.events))
	}
	event := provider.events[0]
	if event.Type != duckbug.EventTypeError {
		t.Fatalf("expected error event, got %s", event.Type)
	}
	if got := event.Payload["message"]; got != "http 500: POST /checkout" {
		t.Fatalf("unexpected message: %#v", got)
	}
	if got := event.Payload["mechanism"]; got != "nethttp_response_5xx" {
		t.Fatalf("unexpected mechanism: %#v", got)
	}
	if got := event.Payload["handled"]; got != true {
		t.Fatalf("expected handled=true, got %#v", got)
	}
	contextMap := asMap(t, event.Payload["context"])
	if got := contextMap["path"]; got != "/checkout" {
		t.Fatalf("unexpected path: %#v", got)
	}
	if got := contextMap["responseMessage"]; got != "db exploded" {
		t.Fatalf("unexpected response message: %#v", got)
	}
}

func TestMiddlewareHandled5xxMessageDoesNotDependOnResponseBody(t *testing.T) {
	t.Parallel()

	provider := &captureProvider{}
	duck := duckbug.NewDuck(duckbug.Config{
		Providers: []duckbug.Provider{provider},
	})

	handler := Middleware(
		duck,
		WithCaptureHandled5xx(true),
	)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"` + r.Header.Get("X-Test-Message") + `"}`))
	}))

	firstReq := httptest.NewRequest(http.MethodPost, "https://example.com/checkout", nil)
	firstReq.Header.Set("X-Test-Message", "db exploded")
	firstRec := httptest.NewRecorder()
	handler.ServeHTTP(firstRec, firstReq)

	secondReq := httptest.NewRequest(http.MethodPost, "https://example.com/checkout", nil)
	secondReq.Header.Set("X-Test-Message", "queue exploded")
	secondRec := httptest.NewRecorder()
	handler.ServeHTTP(secondRec, secondReq)

	if len(provider.events) != 2 {
		t.Fatalf("expected two captured events, got %d", len(provider.events))
	}

	firstContext := asMap(t, provider.events[0].Payload["context"])
	secondContext := asMap(t, provider.events[1].Payload["context"])

	if got := provider.events[0].Payload["message"]; got != "http 500: POST /checkout" {
		t.Fatalf("unexpected first message: %#v", got)
	}
	if got := provider.events[1].Payload["message"]; got != "http 500: POST /checkout" {
		t.Fatalf("unexpected second message: %#v", got)
	}
	if got := firstContext["responseMessage"]; got != "db exploded" {
		t.Fatalf("unexpected first response message: %#v", got)
	}
	if got := secondContext["responseMessage"]; got != "queue exploded" {
		t.Fatalf("unexpected second response message: %#v", got)
	}
}

func TestMiddlewareProductionDefaultsCaptureErrorAndTransactionOn5xx(t *testing.T) {
	t.Parallel()

	provider := &captureProvider{}
	duck := duckbug.NewDuck(duckbug.Config{
		Providers: []duckbug.Provider{provider},
	})

	handler := Middleware(
		duck,
		WithProductionDefaults(),
	)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"boom"}`))
	}))

	req := httptest.NewRequest(http.MethodGet, "https://example.com/orders", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 response, got %d", rec.Code)
	}

	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.events) != 2 {
		t.Fatalf("expected two captured events, got %d", len(provider.events))
	}
	if provider.events[0].Type != duckbug.EventTypeError {
		t.Fatalf("expected first event to be error, got %s", provider.events[0].Type)
	}
	if got := provider.events[0].Payload["message"]; got != "http 500: GET /orders" {
		t.Fatalf("unexpected first event message: %#v", got)
	}
	if provider.events[1].Type != duckbug.EventTypeTransaction {
		t.Fatalf("expected second event to be transaction, got %s", provider.events[1].Type)
	}
}

func TestMiddlewareHandled5xxAndTransactionUsePathTemplate(t *testing.T) {
	t.Parallel()

	type fakeRouteContext struct {
		pattern string
	}
	type routeContextKey struct{}

	const (
		rawPath  = "/ingest/550e8400-e29b-41d4-a716-446655440000:super-secret-key/errors"
		template = "/ingest/{projectID}:{key}/errors"
	)

	t.Run("with path template resolved during routing", func(t *testing.T) {
		t.Parallel()

		provider := &captureProvider{}
		duck := duckbug.NewDuck(duckbug.Config{
			Providers: []duckbug.Provider{provider},
			Pond: pond.New(pond.Config{
				EnvProvider: func() map[string]string { return nil },
			}),
		})

		handler := Middleware(
			duck,
			WithCaptureHandled5xx(true),
			WithCaptureTransactions(true),
			WithTransactionSampleRate(1),
			WithPathTemplate(func(r *http.Request) string {
				if rctx, ok := r.Context().Value(routeContextKey{}).(*fakeRouteContext); ok && rctx != nil {
					return rctx.pattern
				}
				return ""
			}),
		)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Mimics chi: route pattern is populated inside next.ServeHTTP.
			if rctx, ok := r.Context().Value(routeContextKey{}).(*fakeRouteContext); ok && rctx != nil {
				rctx.pattern = template
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"ingest failed"}`))
		}))

		req := httptest.NewRequest(http.MethodPost, "https://example.com"+rawPath, nil)
		req = req.WithContext(context.WithValue(req.Context(), routeContextKey{}, &fakeRouteContext{}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 response, got %d", rec.Code)
		}

		provider.mu.Lock()
		events := append([]duckbug.Event(nil), provider.events...)
		provider.mu.Unlock()

		if len(events) != 2 {
			t.Fatalf("expected 2 captured events, got %d", len(events))
		}

		errEvent := events[0]
		if errEvent.Type != duckbug.EventTypeError {
			t.Fatalf("expected first event to be error, got %s", errEvent.Type)
		}
		if got := errEvent.Payload["message"]; got != "http 500: POST "+template {
			t.Fatalf("unexpected error message: %#v", got)
		}
		if got := errEvent.Payload["url"]; got != "https://example.com"+template {
			t.Fatalf("unexpected error url: %#v", got)
		}
		errCtx := asMap(t, errEvent.Payload["context"])
		if got := errCtx["path"]; got != template {
			t.Fatalf("unexpected error context path: %#v", got)
		}

		txEvent := events[1]
		if txEvent.Type != duckbug.EventTypeTransaction {
			t.Fatalf("expected second event to be transaction, got %s", txEvent.Type)
		}
		if got := txEvent.Payload["transaction"]; got != "POST "+template {
			t.Fatalf("unexpected transaction name: %#v", got)
		}
		if got := txEvent.Payload["url"]; got != "https://example.com"+template {
			t.Fatalf("unexpected transaction url: %#v", got)
		}
		txCtx := asMap(t, txEvent.Payload["context"])
		if got := txCtx["path"]; got != template {
			t.Fatalf("unexpected transaction context path: %#v", got)
		}

		for i, event := range events {
			serialized, err := json.Marshal(event.Payload)
			if err != nil {
				t.Fatalf("marshal event %d: %v", i, err)
			}
			if strings.Contains(string(serialized), "super-secret-key") {
				t.Fatalf("event %d (%s) leaked raw ingest secret: %s", i, event.Type, string(serialized))
			}
		}
	})

	t.Run("without path template keeps previous behavior", func(t *testing.T) {
		t.Parallel()

		provider := &captureProvider{}
		duck := duckbug.NewDuck(duckbug.Config{
			Providers: []duckbug.Provider{provider},
			Pond: pond.New(pond.Config{
				EnvProvider: func() map[string]string { return nil },
			}),
		})

		handler := Middleware(
			duck,
			WithCaptureHandled5xx(true),
			WithCaptureTransactions(true),
			WithTransactionSampleRate(1),
		)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))

		req := httptest.NewRequest(http.MethodPost, "https://example.com"+rawPath, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		provider.mu.Lock()
		events := append([]duckbug.Event(nil), provider.events...)
		provider.mu.Unlock()

		if len(events) != 2 {
			t.Fatalf("expected 2 captured events, got %d", len(events))
		}
		if got := events[0].Payload["message"]; got != "http 500: POST "+rawPath {
			t.Fatalf("unexpected error message: %#v", got)
		}
		errCtx := asMap(t, events[0].Payload["context"])
		if got := errCtx["path"]; got != rawPath {
			t.Fatalf("unexpected error context path: %#v", got)
		}
		if got := events[1].Payload["transaction"]; got != "POST "+rawPath {
			t.Fatalf("unexpected transaction name: %#v", got)
		}
		txCtx := asMap(t, events[1].Payload["context"])
		if got := txCtx["path"]; got != rawPath {
			t.Fatalf("unexpected transaction context path: %#v", got)
		}
	})
}

func TestMiddlewarePathRedactorFallback(t *testing.T) {
	t.Parallel()

	ingestSecretPattern := regexp.MustCompile(`^(/ingest/)[^/]+(/.*)?$`)
	redact := func(path string) string {
		return ingestSecretPattern.ReplaceAllString(path, "${1}[redacted]${2}")
	}

	const rawPath = "/ingest/550e8400-e29b-41d4-a716-446655440000:top-secret-key/logs"

	t.Run("redactor runs when path template returns empty", func(t *testing.T) {
		t.Parallel()

		provider := &captureProvider{}
		duck := duckbug.NewDuck(duckbug.Config{
			Providers: []duckbug.Provider{provider},
			Pond: pond.New(pond.Config{
				EnvProvider: func() map[string]string { return nil },
			}),
		})

		handler := Middleware(
			duck,
			WithCaptureHandled5xx(true),
			WithCaptureTransactions(true),
			WithTransactionSampleRate(1),
			WithPathTemplate(func(_ *http.Request) string { return "" }),
			WithPathRedactor(redact),
		)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			duck.LogContext(r.Context(), "warn", "ingest degraded", nil)
			w.WriteHeader(http.StatusInternalServerError)
		}))

		req := httptest.NewRequest(http.MethodPost, "https://example.com"+rawPath+"?batch=1", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		provider.mu.Lock()
		events := append([]duckbug.Event(nil), provider.events...)
		provider.mu.Unlock()

		if len(events) != 3 {
			t.Fatalf("expected 3 captured events (log, error, transaction), got %d", len(events))
		}

		expectedPath := "/ingest/[redacted]/logs"
		expectedURL := "https://example.com/ingest/[redacted]/logs?batch=1"

		if events[0].Type != duckbug.EventTypeLog {
			t.Fatalf("expected first event to be log, got %s", events[0].Type)
		}
		if got := events[0].Payload["url"]; got != expectedURL {
			t.Fatalf("unexpected log url: %#v", got)
		}

		if events[1].Type != duckbug.EventTypeError {
			t.Fatalf("expected second event to be error, got %s", events[1].Type)
		}
		if got := events[1].Payload["message"]; got != "http 500: POST "+expectedPath {
			t.Fatalf("unexpected error message: %#v", got)
		}
		if got := events[1].Payload["url"]; got != expectedURL {
			t.Fatalf("unexpected error url: %#v", got)
		}
		errCtx := asMap(t, events[1].Payload["context"])
		if got := errCtx["path"]; got != expectedPath {
			t.Fatalf("unexpected error context path: %#v", got)
		}

		if events[2].Type != duckbug.EventTypeTransaction {
			t.Fatalf("expected third event to be transaction, got %s", events[2].Type)
		}
		if got := events[2].Payload["transaction"]; got != "POST "+expectedPath {
			t.Fatalf("unexpected transaction name: %#v", got)
		}
		if got := events[2].Payload["url"]; got != expectedURL {
			t.Fatalf("unexpected transaction url: %#v", got)
		}
		txCtx := asMap(t, events[2].Payload["context"])
		if got := txCtx["path"]; got != expectedPath {
			t.Fatalf("unexpected transaction context path: %#v", got)
		}

		for i, event := range events {
			serialized, err := json.Marshal(event.Payload)
			if err != nil {
				t.Fatalf("marshal event %d: %v", i, err)
			}
			if strings.Contains(string(serialized), "top-secret-key") {
				t.Fatalf("event %d (%s) leaked raw ingest secret: %s", i, event.Type, string(serialized))
			}
		}
	})

	t.Run("path template takes precedence over path redactor", func(t *testing.T) {
		t.Parallel()

		provider := &captureProvider{}
		duck := duckbug.NewDuck(duckbug.Config{
			Providers: []duckbug.Provider{provider},
			Pond: pond.New(pond.Config{
				EnvProvider: func() map[string]string { return nil },
			}),
		})

		const template = "/ingest/{projectID}:{key}/logs"
		handler := Middleware(
			duck,
			WithCaptureHandled5xx(true),
			WithCaptureTransactions(true),
			WithTransactionSampleRate(1),
			WithPathTemplate(func(_ *http.Request) string { return template }),
			WithPathRedactor(redact),
		)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))

		req := httptest.NewRequest(http.MethodPost, "https://example.com"+rawPath, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		provider.mu.Lock()
		events := append([]duckbug.Event(nil), provider.events...)
		provider.mu.Unlock()

		if len(events) != 2 {
			t.Fatalf("expected 2 captured events, got %d", len(events))
		}
		if got := events[0].Payload["message"]; got != "http 500: POST "+template {
			t.Fatalf("unexpected error message: %#v", got)
		}
		if got := events[1].Payload["transaction"]; got != "POST "+template {
			t.Fatalf("unexpected transaction name: %#v", got)
		}
	})

	t.Run("redacts unmatched path without trailing slash", func(t *testing.T) {
		t.Parallel()

		provider := &captureProvider{}
		duck := duckbug.NewDuck(duckbug.Config{
			Providers: []duckbug.Provider{provider},
			Pond: pond.New(pond.Config{
				EnvProvider: func() map[string]string { return nil },
			}),
		})

		const unmatchedPath = "/ingest/550e8400-e29b-41d4-a716-446655440000:top-secret-key"
		handler := Middleware(
			duck,
			WithCaptureTransactions(true),
			WithTransactionSampleRate(1),
			WithPathTemplate(func(_ *http.Request) string { return "" }),
			WithPathRedactor(redact),
		)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			duck.LogContext(r.Context(), "warn", "route not found", nil)
			w.WriteHeader(http.StatusNotFound)
		}))

		req := httptest.NewRequest(http.MethodPost, "https://example.com"+unmatchedPath, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		provider.mu.Lock()
		events := append([]duckbug.Event(nil), provider.events...)
		provider.mu.Unlock()

		if len(events) != 2 {
			t.Fatalf("expected 2 captured events (log, transaction), got %d", len(events))
		}
		if got := events[0].Payload["url"]; got != "https://example.com/ingest/[redacted]" {
			t.Fatalf("unexpected log url: %#v", got)
		}
		if got := events[1].Payload["transaction"]; got != "POST /ingest/[redacted]" {
			t.Fatalf("unexpected transaction name: %#v", got)
		}
		if got := events[1].Payload["url"]; got != "https://example.com/ingest/[redacted]" {
			t.Fatalf("unexpected transaction url: %#v", got)
		}
		for i, event := range events {
			serialized, err := json.Marshal(event.Payload)
			if err != nil {
				t.Fatalf("marshal event %d: %v", i, err)
			}
			if strings.Contains(string(serialized), "top-secret-key") {
				t.Fatalf("event %d (%s) leaked raw ingest secret: %s", i, event.Type, string(serialized))
			}
		}
	})

	t.Run("handler LogContext uses redacted URL while middleware events use route template", func(t *testing.T) {
		t.Parallel()

		type fakeRouteContext struct {
			pattern string
		}
		type routeContextKey struct{}

		provider := &captureProvider{}
		duck := duckbug.NewDuck(duckbug.Config{
			Providers: []duckbug.Provider{provider},
			Pond: pond.New(pond.Config{
				EnvProvider: func() map[string]string { return nil },
			}),
		})

		const template = "/ingest/{projectID}:{key}/logs"
		handler := Middleware(
			duck,
			WithCaptureHandled5xx(true),
			WithCaptureTransactions(true),
			WithTransactionSampleRate(1),
			WithPathTemplate(func(r *http.Request) string {
				if rctx, ok := r.Context().Value(routeContextKey{}).(*fakeRouteContext); ok && rctx != nil {
					return rctx.pattern
				}
				return ""
			}),
			WithPathRedactor(redact),
		)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if rctx, ok := r.Context().Value(routeContextKey{}).(*fakeRouteContext); ok && rctx != nil {
				rctx.pattern = template
			}
			duck.LogContext(r.Context(), "info", "processing ingest", nil)
			w.WriteHeader(http.StatusInternalServerError)
		}))

		req := httptest.NewRequest(http.MethodPost, "https://example.com"+rawPath, nil)
		req = req.WithContext(context.WithValue(req.Context(), routeContextKey{}, &fakeRouteContext{}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		provider.mu.Lock()
		events := append([]duckbug.Event(nil), provider.events...)
		provider.mu.Unlock()

		if len(events) != 3 {
			t.Fatalf("expected 3 captured events (log, error, transaction), got %d", len(events))
		}
		if got := events[0].Payload["url"]; got != "https://example.com/ingest/[redacted]/logs" {
			t.Fatalf("unexpected handler log url: %#v", got)
		}
		if got := events[1].Payload["url"]; got != "https://example.com"+template {
			t.Fatalf("unexpected handled 5xx url: %#v", got)
		}
		if got := events[2].Payload["url"]; got != "https://example.com"+template {
			t.Fatalf("unexpected transaction url: %#v", got)
		}
		for i, event := range events {
			serialized, err := json.Marshal(event.Payload)
			if err != nil {
				t.Fatalf("marshal event %d: %v", i, err)
			}
			if strings.Contains(string(serialized), "top-secret-key") {
				t.Fatalf("event %d (%s) leaked raw ingest secret: %s", i, event.Type, string(serialized))
			}
		}
	})
}

func TestMiddlewarePathResolutionCallCounts(t *testing.T) {
	t.Parallel()

	type fakeRouteContext struct {
		pattern string
	}
	type routeContextKey struct{}

	const (
		rawPath  = "/ingest/550e8400-e29b-41d4-a716-446655440000:secret-key/errors"
		template = "/ingest/{projectID}:{key}/errors"
	)

	ingestSecretPattern := regexp.MustCompile(`^(/ingest/)[^/]+(/.*)?$`)

	t.Run("2xx without captured events skips post-routing resolution", func(t *testing.T) {
		t.Parallel()

		provider := &captureProvider{}
		duck := duckbug.NewDuck(duckbug.Config{
			Providers: []duckbug.Provider{provider},
		})

		var templateCalls, redactorCalls int
		handler := Middleware(
			duck,
			WithCaptureHandled5xx(true),
			WithCaptureTransactions(true),
			WithTransactionSampleRate(0),
			WithPathTemplate(func(r *http.Request) string {
				templateCalls++
				if rctx, ok := r.Context().Value(routeContextKey{}).(*fakeRouteContext); ok && rctx != nil {
					return rctx.pattern
				}
				return ""
			}),
			WithPathRedactor(func(path string) string {
				redactorCalls++
				return ingestSecretPattern.ReplaceAllString(path, "${1}[redacted]${2}")
			}),
		)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if rctx, ok := r.Context().Value(routeContextKey{}).(*fakeRouteContext); ok && rctx != nil {
				rctx.pattern = template
			}
			w.WriteHeader(http.StatusNoContent)
		}))

		req := httptest.NewRequest(http.MethodPost, "https://example.com"+rawPath, nil)
		req = req.WithContext(context.WithValue(req.Context(), routeContextKey{}, &fakeRouteContext{}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if templateCalls != 1 {
			t.Fatalf("expected PathTemplate to be called once before routing, got %d", templateCalls)
		}
		if redactorCalls != 1 {
			t.Fatalf("expected PathRedactor to be called once before routing, got %d", redactorCalls)
		}
		if len(provider.events) != 0 {
			t.Fatalf("expected no captured events, got %d", len(provider.events))
		}
	})

	t.Run("5xx with error and transaction resolves once before and once after routing", func(t *testing.T) {
		t.Parallel()

		provider := &captureProvider{}
		duck := duckbug.NewDuck(duckbug.Config{
			Providers: []duckbug.Provider{provider},
		})

		var templateCalls, redactorCalls int
		handler := Middleware(
			duck,
			WithCaptureHandled5xx(true),
			WithCaptureTransactions(true),
			WithTransactionSampleRate(1),
			WithPathTemplate(func(r *http.Request) string {
				templateCalls++
				if rctx, ok := r.Context().Value(routeContextKey{}).(*fakeRouteContext); ok && rctx != nil {
					return rctx.pattern
				}
				return ""
			}),
			WithPathRedactor(func(path string) string {
				redactorCalls++
				return ingestSecretPattern.ReplaceAllString(path, "${1}[redacted]${2}")
			}),
		)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if rctx, ok := r.Context().Value(routeContextKey{}).(*fakeRouteContext); ok && rctx != nil {
				rctx.pattern = template
			}
			w.WriteHeader(http.StatusInternalServerError)
		}))

		req := httptest.NewRequest(http.MethodPost, "https://example.com"+rawPath, nil)
		req = req.WithContext(context.WithValue(req.Context(), routeContextKey{}, &fakeRouteContext{}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if templateCalls != 2 {
			t.Fatalf("expected PathTemplate to be called twice (pre/post routing), got %d", templateCalls)
		}
		if redactorCalls != 1 {
			t.Fatalf("expected PathRedactor to be called once before routing, got %d", redactorCalls)
		}
		if len(provider.events) != 2 {
			t.Fatalf("expected 2 captured events, got %d", len(provider.events))
		}
	})

	t.Run("panic with capture resolves once before and once after routing", func(t *testing.T) {
		t.Parallel()

		provider := &captureProvider{}
		duck := duckbug.NewDuck(duckbug.Config{
			Providers: []duckbug.Provider{provider},
		})

		var templateCalls, redactorCalls int
		handler := Middleware(
			duck,
			WithCapturePanics(true),
			WithCaptureTransactions(true),
			WithTransactionSampleRate(1),
			WithPathTemplate(func(r *http.Request) string {
				templateCalls++
				if rctx, ok := r.Context().Value(routeContextKey{}).(*fakeRouteContext); ok && rctx != nil {
					return rctx.pattern
				}
				return ""
			}),
			WithPathRedactor(func(path string) string {
				redactorCalls++
				return ingestSecretPattern.ReplaceAllString(path, "${1}[redacted]${2}")
			}),
		)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if rctx, ok := r.Context().Value(routeContextKey{}).(*fakeRouteContext); ok && rctx != nil {
				rctx.pattern = template
			}
			panic("boom")
		}))

		req := httptest.NewRequest(http.MethodPost, "https://example.com"+rawPath, nil)
		req = req.WithContext(context.WithValue(req.Context(), routeContextKey{}, &fakeRouteContext{}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if templateCalls != 2 {
			t.Fatalf("expected PathTemplate to be called twice (pre/post routing), got %d", templateCalls)
		}
		if redactorCalls != 1 {
			t.Fatalf("expected PathRedactor to be called once before routing, got %d", redactorCalls)
		}
		if len(provider.events) != 2 {
			t.Fatalf("expected 2 captured events, got %d", len(provider.events))
		}
	})

	t.Run("panic without capture skips post-routing resolution", func(t *testing.T) {
		t.Parallel()

		provider := &captureProvider{}
		duck := duckbug.NewDuck(duckbug.Config{
			Providers: []duckbug.Provider{provider},
		})

		var templateCalls int
		handler := Middleware(
			duck,
			WithCapturePanics(false),
			WithCaptureTransactions(false),
			WithPathTemplate(func(_ *http.Request) string {
				templateCalls++
				return ""
			}),
		)(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			panic("boom")
		}))

		req := httptest.NewRequest(http.MethodPost, "https://example.com"+rawPath, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if templateCalls != 1 {
			t.Fatalf("expected PathTemplate to be called once before routing, got %d", templateCalls)
		}
		if len(provider.events) != 0 {
			t.Fatalf("expected no captured events, got %d", len(provider.events))
		}
	})
}

func TestMiddlewarePanicUsesPathTemplate(t *testing.T) {
	t.Parallel()

	type fakeRouteContext struct {
		pattern string
	}
	type routeContextKey struct{}

	const (
		rawPath  = "/ingest/550e8400-e29b-41d4-a716-446655440000:panic-secret-key/logs"
		template = "/ingest/{projectID}:{key}/logs"
	)

	provider := &captureProvider{}
	duck := duckbug.NewDuck(duckbug.Config{
		Providers: []duckbug.Provider{provider},
		Pond: pond.New(pond.Config{
			EnvProvider: func() map[string]string { return nil },
		}),
	})

	handler := Middleware(
		duck,
		WithCaptureTransactions(true),
		WithTransactionSampleRate(1),
		WithPathTemplate(func(r *http.Request) string {
			if rctx, ok := r.Context().Value(routeContextKey{}).(*fakeRouteContext); ok && rctx != nil {
				return rctx.pattern
			}
			return ""
		}),
	)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if rctx, ok := r.Context().Value(routeContextKey{}).(*fakeRouteContext); ok && rctx != nil {
			rctx.pattern = template
		}
		panic("boom")
	}))

	req := httptest.NewRequest(http.MethodPost, "https://example.com"+rawPath, nil)
	req = req.WithContext(context.WithValue(req.Context(), routeContextKey{}, &fakeRouteContext{}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 response, got %d", rec.Code)
	}

	provider.mu.Lock()
	events := append([]duckbug.Event(nil), provider.events...)
	provider.mu.Unlock()

	if len(events) != 2 {
		t.Fatalf("expected 2 captured events, got %d", len(events))
	}

	panicEvent := events[0]
	if panicEvent.Type != duckbug.EventTypeError {
		t.Fatalf("expected first event to be error, got %s", panicEvent.Type)
	}
	if got := panicEvent.Payload["url"]; got != "https://example.com"+template {
		t.Fatalf("unexpected panic event url: %#v", got)
	}

	txEvent := events[1]
	if txEvent.Type != duckbug.EventTypeTransaction {
		t.Fatalf("expected second event to be transaction, got %s", txEvent.Type)
	}
	if got := txEvent.Payload["transaction"]; got != "POST "+template {
		t.Fatalf("unexpected transaction name: %#v", got)
	}
	if got := txEvent.Payload["url"]; got != "https://example.com"+template {
		t.Fatalf("unexpected transaction url: %#v", got)
	}
	txCtx := asMap(t, txEvent.Payload["context"])
	if got := txCtx["path"]; got != template {
		t.Fatalf("unexpected transaction context path: %#v", got)
	}

	for i, event := range events {
		serialized, err := json.Marshal(event.Payload)
		if err != nil {
			t.Fatalf("marshal event %d: %v", i, err)
		}
		if strings.Contains(string(serialized), "panic-secret-key") {
			t.Fatalf("event %d (%s) leaked raw ingest secret: %s", i, event.Type, string(serialized))
		}
	}
}

func TestMiddlewareMasksSensitiveQueryParamsInURL(t *testing.T) {
	t.Parallel()

	t.Run("masks sensitive query params across log, 5xx error, transaction, and panic", func(t *testing.T) {
		t.Parallel()

		provider := &captureProvider{}
		duck := duckbug.NewDuck(duckbug.Config{
			Providers: []duckbug.Provider{provider},
			Pond: pond.New(pond.Config{
				SensitiveFields: []string{"custom_key"},
				EnvProvider:     func() map[string]string { return nil },
			}),
		})

		handler := Middleware(
			duck,
			WithCaptureHandled5xx(true),
			WithCaptureTransactions(true),
			WithTransactionSampleRate(1),
		)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			duck.LogContext(r.Context(), "warn", "checkout slow", nil)
			if r.URL.Path == "/panic" {
				panic("boom")
			}
			w.WriteHeader(http.StatusInternalServerError)
		}))

		query := "?token=url-secret&password=pw-secret&custom_key=custom-secret&page=2"

		req5xx := httptest.NewRequest(http.MethodGet, "https://example.com/checkout"+query, nil)
		rec5xx := httptest.NewRecorder()
		handler.ServeHTTP(rec5xx, req5xx)

		reqPanic := httptest.NewRequest(http.MethodGet, "https://example.com/panic"+query, nil)
		recPanic := httptest.NewRecorder()
		handler.ServeHTTP(recPanic, reqPanic)

		provider.mu.Lock()
		events := append([]duckbug.Event(nil), provider.events...)
		provider.mu.Unlock()

		// 3 events from 5xx request (log, 5xx error, transaction) +
		// 3 events from panic request (log, panic error, transaction).
		if len(events) != 6 {
			t.Fatalf("expected 6 captured events, got %d", len(events))
		}

		expectedCheckoutURL := "https://example.com/checkout?token=***&password=***&custom_key=***&page=2"
		expectedPanicURL := "https://example.com/panic?token=***&password=***&custom_key=***&page=2"
		for i, event := range events {
			wantURL := expectedCheckoutURL
			if i >= 3 {
				wantURL = expectedPanicURL
			}
			if got := event.Payload["url"]; got != wantURL {
				t.Fatalf("event %d (%s): expected url %q, got %#v", i, event.Type, wantURL, got)
			}
			serialized, err := json.Marshal(event.Payload)
			if err != nil {
				t.Fatalf("marshal event %d: %v", i, err)
			}
			raw := string(serialized)
			for _, secret := range []string{"url-secret", "pw-secret", "custom-secret"} {
				if strings.Contains(raw, secret) {
					t.Fatalf("event %d (%s) leaked secret %q: %s", i, event.Type, secret, raw)
				}
			}
		}
	})

	t.Run("masks sensitive query params alongside PathTemplate and PathRedactor", func(t *testing.T) {
		t.Parallel()

		type fakeRouteContext struct {
			pattern string
		}
		type routeContextKey struct{}

		ingestSecretPattern := regexp.MustCompile(`^(/ingest/)[^/]+(/.*)?$`)
		redact := func(path string) string {
			return ingestSecretPattern.ReplaceAllString(path, "${1}[redacted]${2}")
		}

		const (
			rawPath  = "/ingest/550e8400-e29b-41d4-a716-446655440000:path-secret/logs"
			template = "/ingest/{projectID}:{key}/logs"
		)

		provider := &captureProvider{}
		duck := duckbug.NewDuck(duckbug.Config{
			Providers: []duckbug.Provider{provider},
			Pond: pond.New(pond.Config{
				EnvProvider: func() map[string]string { return nil },
			}),
		})

		handler := Middleware(
			duck,
			WithCaptureHandled5xx(true),
			WithCaptureTransactions(true),
			WithTransactionSampleRate(1),
			WithPathTemplate(func(r *http.Request) string {
				if rctx, ok := r.Context().Value(routeContextKey{}).(*fakeRouteContext); ok && rctx != nil {
					return rctx.pattern
				}
				return ""
			}),
			WithPathRedactor(redact),
		)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if rctx, ok := r.Context().Value(routeContextKey{}).(*fakeRouteContext); ok && rctx != nil {
				rctx.pattern = template
			}
			duck.LogContext(r.Context(), "info", "processing ingest", nil)
			w.WriteHeader(http.StatusInternalServerError)
		}))

		req := httptest.NewRequest(http.MethodPost, "https://example.com"+rawPath+"?token=query-secret&batch=1", nil)
		req = req.WithContext(context.WithValue(req.Context(), routeContextKey{}, &fakeRouteContext{}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		provider.mu.Lock()
		events := append([]duckbug.Event(nil), provider.events...)
		provider.mu.Unlock()

		if len(events) != 3 {
			t.Fatalf("expected 3 captured events, got %d", len(events))
		}
		if got := events[0].Payload["url"]; got != "https://example.com/ingest/[redacted]/logs?token=***&batch=1" {
			t.Fatalf("unexpected handler log url: %#v", got)
		}
		if got := events[1].Payload["url"]; got != "https://example.com"+template+"?token=***&batch=1" {
			t.Fatalf("unexpected 5xx error url: %#v", got)
		}
		if got := events[2].Payload["url"]; got != "https://example.com"+template+"?token=***&batch=1" {
			t.Fatalf("unexpected transaction url: %#v", got)
		}
		for i, event := range events {
			serialized, err := json.Marshal(event.Payload)
			if err != nil {
				t.Fatalf("marshal event %d: %v", i, err)
			}
			raw := string(serialized)
			for _, secret := range []string{"path-secret", "query-secret"} {
				if strings.Contains(raw, secret) {
					t.Fatalf("event %d (%s) leaked secret %q: %s", i, event.Type, secret, raw)
				}
			}
		}
	})

	t.Run("masks sensitive query params when Host is empty", func(t *testing.T) {
		t.Parallel()

		provider := &captureProvider{}
		duck := duckbug.NewDuck(duckbug.Config{
			Providers: []duckbug.Provider{provider},
			Pond: pond.New(pond.Config{
				EnvProvider: func() map[string]string { return nil },
			}),
		})

		handler := Middleware(duck)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			duck.LogContext(r.Context(), "info", "relative request", nil)
			w.WriteHeader(http.StatusNoContent)
		}))

		req := httptest.NewRequest(http.MethodGet, "/checkout?token=rel-secret&page=1", nil)
		req.Host = ""
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if len(provider.events) != 1 {
			t.Fatalf("expected 1 captured event, got %d", len(provider.events))
		}
		if got := provider.events[0].Payload["url"]; got != "/checkout?token=***&page=1" {
			t.Fatalf("expected masked relative url, got %#v", got)
		}
	})
}

func asMap(t *testing.T, value any) map[string]any {
	t.Helper()
	mapped, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any, got %T", value)
	}
	return mapped
}
