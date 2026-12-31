package duckbug_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	duckbug "github.com/duckbugio/duckbug-go"
	"github.com/duckbugio/duckbug-go/pond"
	"github.com/santhosh-tekuri/jsonschema/v6"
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

func (p *captureProvider) LastEvent(t *testing.T) duckbug.Event {
	t.Helper()

	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.events) == 0 {
		t.Fatal("expected at least one captured event")
	}
	return p.events[len(p.events)-1]
}

type captureTransport struct {
	mu       sync.Mutex
	dsn      string
	lastType duckbug.EventType
	lastData map[string]any
}

func (t *captureTransport) Send(_ context.Context, dsn string, eventType duckbug.EventType, data map[string]any) duckbug.TransportResult {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.dsn = dsn
	t.lastType = eventType
	raw, _ := json.Marshal(data)
	var decoded map[string]any
	_ = json.Unmarshal(raw, &decoded)
	t.lastData = decoded

	return duckbug.TransportResult{StatusCode: 201, Attempts: 1}
}

func (t *captureTransport) SendBatch(_ context.Context, dsn string, eventType duckbug.EventType, items []map[string]any) duckbug.TransportResult {
	if len(items) == 0 {
		return duckbug.TransportResult{StatusCode: 201, Attempts: 1}
	}
	return t.Send(context.Background(), dsn, eventType, items[0])
}

func TestDuckBuildsLogPayloadMatchingSchema(t *testing.T) {
	t.Parallel()

	provider := &captureProvider{}
	duck := duckbug.NewDuck(duckbug.Config{
		Providers: []duckbug.Provider{provider},
		Pond: pond.New(pond.Config{
			EnvProvider: func() map[string]string {
				return map[string]string{
					"API_KEY": "super-secret",
					"APP_ENV": "test",
				}
			},
		}),
		Now: func() time.Time {
			return time.UnixMilli(1704067200000)
		},
		EventIDGenerator: func() string {
			return "550e8400-e29b-41d4-a716-446655440000"
		},
	})

	duck.SetTag("service", "checkout")
	duck.SetRelease("checkout@1.2.3")
	duck.SetEnvironment("production")
	duck.SetService("checkout")
	duck.SetRequestID("req-123")

	ctx := pond.WithRequestContext(context.Background(), pond.RequestContext{
		IP:     "203.0.113.10",
		URL:    "https://example.com/checkout?token=abc",
		Method: "POST",
		Headers: map[string]any{
			"Authorization": "Bearer super-secret",
		},
		QueryParams: map[string]any{
			"password": "123456",
		},
		BodyParams: map[string]any{
			"token":  "abc",
			"amount": 42,
		},
	})

	duck.LogContext(ctx, "warning", "Payment provider timeout", map[string]any{
		"password": "super-secret",
		"attempt":  2,
	})

	event := provider.LastEvent(t)
	if event.Type != duckbug.EventTypeLog {
		t.Fatalf("expected log event, got %s", event.Type)
	}

	if got := event.Payload["level"]; got != "WARN" {
		t.Fatalf("expected WARN level, got %#v", got)
	}

	contextMap := asMap(t, event.Payload["context"])
	if contextMap["password"] != "***" {
		t.Fatalf("expected sensitive context field to be masked, got %#v", contextMap["password"])
	}

	headers := asMap(t, event.Payload["headers"])
	if headers["Authorization"] != "***" {
		t.Fatalf("expected Authorization header to be masked, got %#v", headers["Authorization"])
	}

	if got := event.Payload["url"]; got != "https://example.com/checkout?token=***" {
		t.Fatalf("expected sensitive query param in url to be masked, got %#v", got)
	}

	queryParams := asMap(t, event.Payload["queryParams"])
	if queryParams["password"] != "***" {
		t.Fatalf("expected password query param to be masked, got %#v", queryParams["password"])
	}

	bodyParams := asMap(t, event.Payload["bodyParams"])
	if bodyParams["token"] != "***" {
		t.Fatalf("expected token body param to be masked, got %#v", bodyParams["token"])
	}

	env := asMap(t, event.Payload["env"])
	if env["API_KEY"] != "***" {
		t.Fatalf("expected API_KEY env to be masked, got %#v", env["API_KEY"])
	}
	if env["APP_ENV"] != "test" {
		t.Fatalf("expected APP_ENV env to be preserved, got %#v", env["APP_ENV"])
	}

	validateAgainstSchema(t, filepath.Join("schemas", "log-event.schema.json"), event.Payload)
}

func TestDuckBuildsErrorPayloadMatchingSchema(t *testing.T) {
	t.Parallel()

	provider := &captureProvider{}
	duck := duckbug.NewDuck(duckbug.Config{
		Providers: []duckbug.Provider{provider},
		Pond: pond.New(pond.Config{
			EnvProvider: func() map[string]string { return nil },
		}),
		Now: func() time.Time {
			return time.UnixMilli(1704067200000)
		},
		EventIDGenerator: func() string {
			return "550e8400-e29b-41d4-a716-446655440000"
		},
	})

	ctx := pond.WithRequestContext(context.Background(), pond.RequestContext{
		Headers: map[string]any{"Authorization": "Bearer super-secret"},
	})

	duck.QuackContextDetails(ctx, errors.New("division by zero"), map[string]any{
		"token": "secret-token",
	}, false, "manual_test")

	event := provider.LastEvent(t)
	if event.Type != duckbug.EventTypeError {
		t.Fatalf("expected error event, got %s", event.Type)
	}

	if got := event.Payload["message"]; got != "division by zero" {
		t.Fatalf("unexpected message: %#v", got)
	}
	if got := event.Payload["mechanism"]; got != "manual_test" {
		t.Fatalf("unexpected mechanism: %#v", got)
	}
	if _, ok := event.Payload["stacktrace"]; !ok {
		t.Fatal("expected stacktrace to be present")
	}
	if file, ok := event.Payload["file"].(string); !ok || file == "" {
		t.Fatalf("expected non-empty file, got %#v", event.Payload["file"])
	}
	if _, ok := event.Payload["line"].(float64); !ok {
		t.Fatalf("expected numeric line after JSON roundtrip, got %#v", event.Payload["line"])
	}

	details := asMap(t, event.Payload["context"])
	if details["token"] != "***" {
		t.Fatalf("expected sensitive token to be masked, got %#v", details["token"])
	}

	validateAgainstSchema(t, filepath.Join("schemas", "error-event.schema.json"), event.Payload)
}

type emptyMessageError struct{}

func (emptyMessageError) Error() string { return "" }

type blankMessageError struct{}

func (*blankMessageError) Error() string { return "   \t\n " }

func TestDuckReplacesEmptyErrorMessageWithErrorType(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "errors.New empty",
			err:  errors.New(""),
			want: "*errors.errorString",
		},
		{
			name: "custom empty error",
			err:  emptyMessageError{},
			want: "duckbug_test.emptyMessageError",
		},
		{
			name: "custom whitespace error",
			err:  &blankMessageError{},
			want: "*duckbug_test.blankMessageError",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			provider := &captureProvider{}
			duck := duckbug.NewDuck(duckbug.Config{
				Providers: []duckbug.Provider{provider},
				Pond: pond.New(pond.Config{
					EnvProvider: func() map[string]string { return nil },
				}),
				Now: func() time.Time {
					return time.UnixMilli(1704067200000)
				},
				EventIDGenerator: func() string {
					return "550e8400-e29b-41d4-a716-446655440000"
				},
			})

			duck.Quack(tc.err)

			event := provider.LastEvent(t)
			if got := event.Payload["message"]; got != tc.want {
				t.Fatalf("expected message %q, got %#v", tc.want, got)
			}

			validateAgainstSchema(t, filepath.Join("schemas", "error-event.schema.json"), event.Payload)
		})
	}
}

func TestDuckReplacesEmptyLogMessage(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		message string
	}{
		{name: "empty", message: ""},
		{name: "whitespace only", message: "  \t\n "},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			provider := &captureProvider{}
			duck := duckbug.NewDuck(duckbug.Config{
				Providers: []duckbug.Provider{provider},
				Pond: pond.New(pond.Config{
					EnvProvider: func() map[string]string { return nil },
				}),
				Now: func() time.Time {
					return time.UnixMilli(1704067200000)
				},
				EventIDGenerator: func() string {
					return "550e8400-e29b-41d4-a716-446655440000"
				},
			})

			duck.Log("warn", tc.message, map[string]any{"source": "test"})

			event := provider.LastEvent(t)
			got, ok := event.Payload["message"].(string)
			if !ok || got != "(empty log message)" {
				t.Fatalf("expected fallback log message, got %#v", event.Payload["message"])
			}

			validateAgainstSchema(t, filepath.Join("schemas", "log-event.schema.json"), event.Payload)
		})
	}
}

func TestDuckBuildsTransactionPayload(t *testing.T) {
	t.Parallel()

	provider := &captureProvider{}
	duck := duckbug.NewDuck(duckbug.Config{
		Providers: []duckbug.Provider{provider},
		Pond: pond.New(pond.Config{
			EnvProvider: func() map[string]string { return nil },
		}),
		Now: func() time.Time {
			return time.UnixMilli(1704067200000)
		},
		EventIDGenerator: func() string {
			return "550e8400-e29b-41d4-a716-446655440000"
		},
	})

	transaction := duck.StartTransaction("GET /checkout", "http.server")
	if transaction == nil {
		t.Fatal("expected non-nil transaction")
	}
	transaction.SetContext(map[string]any{
		"token": "secret-token",
		"route": "/checkout",
	})
	transaction.AddMeasurement("http.response.status_code", 200, "code")
	transaction.AddMeasurement("db.rows", 3, "")
	child := transaction.StartChild("db.query", "select order")
	child.SetData(map[string]any{
		"password": "secret-password",
		"sql":      "select * from orders",
	})
	child.Finish("ok", transaction.StartTimestampMs()+11)
	transaction.Finish("ok", transaction.StartTimestampMs()+25)

	duck.CaptureTransaction(transaction)

	event := provider.LastEvent(t)
	if event.Type != duckbug.EventTypeTransaction {
		t.Fatalf("expected transaction event, got %s", event.Type)
	}
	if _, ok := event.Payload["time"]; ok {
		t.Fatalf("did not expect time field in transaction payload, got %#v", event.Payload["time"])
	}
	if event.Payload["transaction"] != "GET /checkout" {
		t.Fatalf("unexpected transaction name: %#v", event.Payload["transaction"])
	}
	if event.Payload["op"] != "http.server" {
		t.Fatalf("unexpected operation: %#v", event.Payload["op"])
	}
	if event.Payload["status"] != "ok" {
		t.Fatalf("unexpected transaction status: %#v", event.Payload["status"])
	}
	if traceID, ok := event.Payload["traceId"].(string); !ok || traceID == "" {
		t.Fatalf("expected non-empty traceId, got %#v", event.Payload["traceId"])
	}
	if spanID, ok := event.Payload["spanId"].(string); !ok || spanID == "" {
		t.Fatalf("expected non-empty spanId, got %#v", event.Payload["spanId"])
	}
	contextMap := asMap(t, event.Payload["context"])
	if contextMap["token"] != "***" {
		t.Fatalf("expected sensitive transaction context field to be masked, got %#v", contextMap["token"])
	}
	measurements := asMap(t, event.Payload["measurements"])
	statusCodeMeasurement := asMap(t, measurements["http.response.status_code"])
	if statusCodeMeasurement["value"] != float64(200) {
		t.Fatalf("unexpected measurement value: %#v", statusCodeMeasurement["value"])
	}
	if statusCodeMeasurement["unit"] != "code" {
		t.Fatalf("unexpected measurement unit: %#v", statusCodeMeasurement["unit"])
	}
	spans, ok := event.Payload["spans"].([]any)
	if !ok || len(spans) != 1 {
		t.Fatalf("expected one child span, got %#v", event.Payload["spans"])
	}
	childSpan := asMap(t, spans[0])
	data := asMap(t, childSpan["data"])
	if data["password"] != "***" {
		t.Fatalf("expected sensitive child span data to be masked, got %#v", data["password"])
	}
}

func TestTransactionSetName(t *testing.T) {
	t.Parallel()

	provider := &captureProvider{}
	duck := duckbug.NewDuck(duckbug.Config{
		Providers: []duckbug.Provider{provider},
		Pond: pond.New(pond.Config{
			EnvProvider: func() map[string]string { return nil },
		}),
	})

	var nilTx *duckbug.Transaction
	if got := nilTx.SetName("POST /ignored"); got != nil {
		t.Fatalf("expected nil transaction to stay nil, got %#v", got)
	}

	tx := duck.StartTransaction("POST /raw/path", "http.server")
	tx.SetName("   ")
	if got := tx.Name(); got != "POST /raw/path" {
		t.Fatalf("expected blank SetName to be ignored, got %q", got)
	}

	tx.SetName("  POST /ingest/{projectID}:{key}/errors  ")
	if got := tx.Name(); got != "POST /ingest/{projectID}:{key}/errors" {
		t.Fatalf("unexpected transaction name: %q", got)
	}

	tx.Finish("ok")
	duck.CaptureTransaction(tx)

	event := provider.LastEvent(t)
	if got := event.Payload["transaction"]; got != "POST /ingest/{projectID}:{key}/errors" {
		t.Fatalf("unexpected captured transaction name: %#v", got)
	}
}

func TestNewProvidesShortDefaultSetup(t *testing.T) {
	t.Parallel()

	transport := &captureTransport{}
	duck := duckbug.New(
		" https://duckbug.io/api/ingest/project:key ",
		duckbug.WithEnvironment("production"),
		duckbug.WithRelease("checkout@1.2.3"),
		duckbug.WithService("checkout"),
		duckbug.WithServerName("checkout-1"),
		duckbug.WithSensitiveFields("customerSecret"),
		duckbug.WithProviderOptions(
			duckbug.WithTransport(transport),
			duckbug.WithAsync(false),
		),
	)

	duck.Log("warn", "checkout degraded", map[string]any{
		"customerSecret": "top-secret",
	})

	transport.mu.Lock()
	defer transport.mu.Unlock()

	if transport.dsn != "https://duckbug.io/api/ingest/project:key" {
		t.Fatalf("unexpected dsn: %#v", transport.dsn)
	}
	if transport.lastType != duckbug.EventTypeLog {
		t.Fatalf("expected log event, got %s", transport.lastType)
	}
	if got := transport.lastData["service"]; got != "checkout" {
		t.Fatalf("unexpected service: %#v", got)
	}
	if got := transport.lastData["environment"]; got != "production" {
		t.Fatalf("unexpected environment: %#v", got)
	}
	if got := transport.lastData["release"]; got != "checkout@1.2.3" {
		t.Fatalf("unexpected release: %#v", got)
	}
	if got := transport.lastData["serverName"]; got != "checkout-1" {
		t.Fatalf("unexpected serverName: %#v", got)
	}
	contextMap := asMap(t, transport.lastData["context"])
	if got := contextMap["customerSecret"]; got != "***" {
		t.Fatalf("expected masked customerSecret, got %#v", got)
	}
}

func TestDuckPing(t *testing.T) {
	t.Parallel()

	duck := duckbug.New(
		"https://duckbug.io/api/ingest/project:key",
		duckbug.WithProviderOptions(
			duckbug.WithTransport(&captureTransport{}),
			duckbug.WithAsync(false),
		),
	)
	if err := duck.Ping(); err != nil {
		t.Fatalf("expected initialized duck to ping cleanly, got %v", err)
	}

	var nilDuck *duckbug.Duck
	if err := nilDuck.Ping(); err == nil {
		t.Fatal("expected nil duck to fail ping")
	}

	if err := (&duckbug.Duck{}).Ping(); err == nil {
		t.Fatal("expected zero-value duck to fail ping")
	}

	noProviders := duckbug.NewDuck(duckbug.Config{})
	if err := noProviders.Ping(); err == nil {
		t.Fatal("expected duck without providers to fail ping")
	}
}

func TestDuckMasksSensitiveFieldsInBreadcrumbsAndURL(t *testing.T) {
	t.Parallel()

	transport := &captureTransport{}
	duck := duckbug.New(
		"https://duckbug.io/api/ingest/project:key",
		duckbug.WithSensitiveFields("custom_key"),
		duckbug.WithProviderOptions(
			duckbug.WithTransport(transport),
			duckbug.WithAsync(false),
		),
	)

	duck.AddBreadcrumb(map[string]any{
		"category": "auth",
		"message":  "user login",
		"token":    "bc-secret-token",
		"data": map[string]any{
			"password":   "bc-nested-password",
			"custom_key": "bc-custom-secret",
			"user":       "alice",
			"steps": []map[string]any{
				{"secret": "bc-slice-secret", "step": "verify"},
			},
		},
	})

	ctx := pond.WithRequestContext(context.Background(), pond.RequestContext{
		IP:     "203.0.113.10",
		URL:    "https://example.com/checkout?token=url-secret-token&custom_key=url-custom-secret&page=2",
		Method: "GET",
		QueryParams: map[string]any{
			"token":      "url-secret-token",
			"custom_key": "url-custom-secret",
			"page":       "2",
		},
	})

	secrets := []string{
		"bc-secret-token",
		"bc-nested-password",
		"bc-custom-secret",
		"bc-slice-secret",
		"url-secret-token",
		"url-custom-secret",
	}

	checkPayload := func(t *testing.T, label string, payload map[string]any, schemaFile string) {
		t.Helper()

		if got := payload["url"]; got != "https://example.com/checkout?token=***&custom_key=***&page=2" {
			t.Fatalf("%s: expected masked url, got %#v", label, got)
		}

		breadcrumbs, ok := payload["breadcrumbs"].([]any)
		if !ok || len(breadcrumbs) != 1 {
			t.Fatalf("%s: expected 1 breadcrumb, got %#v", label, payload["breadcrumbs"])
		}
		bc := asMap(t, breadcrumbs[0])
		if bc["token"] != "***" {
			t.Fatalf("%s: expected breadcrumb token to be masked, got %#v", label, bc["token"])
		}
		if bc["category"] != "auth" || bc["message"] != "user login" {
			t.Fatalf("%s: expected non-sensitive breadcrumb fields to be preserved, got %#v", label, bc)
		}
		data := asMap(t, bc["data"])
		if data["password"] != "***" {
			t.Fatalf("%s: expected nested breadcrumb password to be masked, got %#v", label, data["password"])
		}
		if data["custom_key"] != "***" {
			t.Fatalf("%s: expected nested breadcrumb custom_key to be masked, got %#v", label, data["custom_key"])
		}
		if data["user"] != "alice" {
			t.Fatalf("%s: expected non-sensitive nested field to be preserved, got %#v", label, data["user"])
		}
		steps, ok := data["steps"].([]any)
		if !ok || len(steps) != 1 {
			t.Fatalf("%s: expected nested breadcrumb steps slice, got %#v", label, data["steps"])
		}
		step := asMap(t, steps[0])
		if step["secret"] != "***" || step["step"] != "verify" {
			t.Fatalf("%s: unexpected sanitized nested step: %#v", label, step)
		}

		serialized, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("%s: marshal payload: %v", label, err)
		}
		raw := string(serialized)
		for _, secret := range secrets {
			if strings.Contains(raw, secret) {
				t.Fatalf("%s: payload leaked secret %q: %s", label, secret, raw)
			}
		}

		if schemaFile != "" {
			validateAgainstSchema(t, filepath.Join("schemas", schemaFile), payload)
		}
	}

	duck.LogContext(ctx, "warn", "checkout retry", nil)
	transport.mu.Lock()
	logType := transport.lastType
	logPayload := transport.lastData
	transport.mu.Unlock()
	if logType != duckbug.EventTypeLog {
		t.Fatalf("expected log event, got %s", logType)
	}
	checkPayload(t, "log", logPayload, "log-event.schema.json")

	duck.QuackContext(ctx, errors.New("checkout failed"))
	transport.mu.Lock()
	errType := transport.lastType
	errPayload := transport.lastData
	transport.mu.Unlock()
	if errType != duckbug.EventTypeError {
		t.Fatalf("expected error event, got %s", errType)
	}
	checkPayload(t, "error", errPayload, "error-event.schema.json")

	tx := duck.StartTransaction("GET /checkout", "http.server")
	tx.Finish("ok")
	duck.CaptureTransactionContext(ctx, tx)
	transport.mu.Lock()
	txType := transport.lastType
	txPayload := transport.lastData
	transport.mu.Unlock()
	if txType != duckbug.EventTypeTransaction {
		t.Fatalf("expected transaction event, got %s", txType)
	}
	if _, leaked := txPayload["level"]; leaked {
		t.Fatalf("transaction: unexpected leaked log field level: %#v", txPayload["level"])
	}
	if _, leaked := txPayload["stacktrace"]; leaked {
		t.Fatalf("transaction: unexpected leaked error field stacktrace: %#v", txPayload["stacktrace"])
	}
	if _, leaked := txPayload["time"]; leaked {
		t.Fatalf("transaction: unexpected leaked field time: %#v", txPayload["time"])
	}
	if got := txPayload["transaction"]; got != "GET /checkout" {
		t.Fatalf("transaction: unexpected transaction name: %#v", got)
	}
	checkPayload(t, "transaction", txPayload, "")
}

func TestCaptureTransportReplacesLastData(t *testing.T) {
	t.Parallel()

	transport := &captureTransport{}
	transport.Send(context.Background(), "https://duckbug.io/api/ingest/project:key", duckbug.EventTypeLog, map[string]any{
		"level":   "WARN",
		"message": "first",
	})
	first := transport.lastData

	transport.Send(context.Background(), "https://duckbug.io/api/ingest/project:key", duckbug.EventTypeError, map[string]any{
		"message": "second",
	})
	second := transport.lastData

	if _, leaked := second["level"]; leaked {
		t.Fatalf("expected subsequent send not to retain previous keys, got %#v", second)
	}
	if first["message"] != "first" || first["level"] != "WARN" {
		t.Fatalf("expected previously captured payload to remain intact, got %#v", first)
	}
	if second["message"] != "second" {
		t.Fatalf("expected second payload message, got %#v", second["message"])
	}
}

func validateAgainstSchema(t *testing.T, schemaPath string, payload map[string]any) {
	t.Helper()

	compiler := jsonschema.NewCompiler()
	schema, err := compiler.Compile(schemaPath)
	if err != nil {
		t.Fatalf("compile schema %s: %v", schemaPath, err)
	}
	if err := schema.Validate(payload); err != nil {
		t.Fatalf("payload does not match schema %s: %v", schemaPath, err)
	}
}

func asMap(t *testing.T, value any) map[string]any {
	t.Helper()
	mapped, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any, got %T", value)
	}
	return mapped
}
