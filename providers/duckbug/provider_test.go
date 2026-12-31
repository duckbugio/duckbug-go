package duckbugprovider

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/duckbugio/duckbug-go/core"
)

type fakeTransport struct {
	mu             sync.Mutex
	sendCalls      int
	sendBatchCalls int
	lastPayload    map[string]any
	lastBatch      []map[string]any
	batches        [][]map[string]any
	sendResult     core.TransportResult
	batchResult    core.TransportResult
	sendBlock      chan struct{}
	batchStarted   chan struct{}
	batchOnce      sync.Once
}

func (t *fakeTransport) Send(_ context.Context, _ string, _ core.EventType, data map[string]any) core.TransportResult {
	if t.sendBlock != nil {
		<-t.sendBlock
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sendCalls++
	t.lastPayload = cloneMap(data)
	return t.sendResult
}

func (t *fakeTransport) SendBatch(_ context.Context, _ string, _ core.EventType, items []map[string]any) core.TransportResult {
	if t.batchStarted != nil {
		t.batchOnce.Do(func() {
			close(t.batchStarted)
		})
	}
	if t.sendBlock != nil {
		<-t.sendBlock
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sendBatchCalls++
	cloned := append([]map[string]any(nil), items...)
	t.lastBatch = cloned
	t.batches = append(t.batches, cloned)
	return t.batchResult
}

func TestProviderFlushesBatchOnBatchSize(t *testing.T) {
	t.Parallel()

	transport := &fakeTransport{batchResult: core.TransportResult{StatusCode: 201}}
	provider := New(
		"https://duckbug.local/api/ingest/project:key",
		WithTransport(transport),
		WithAsync(false),
		WithBatchSize(2),
	)

	provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeLog, map[string]any{
		"eventId": "a",
		"time":    1,
		"level":   "INFO",
		"message": "first",
	}))
	provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeLog, map[string]any{
		"eventId": "b",
		"time":    2,
		"level":   "INFO",
		"message": "second",
	}))

	if transport.sendCalls != 0 {
		t.Fatalf("expected no single sends, got %d", transport.sendCalls)
	}
	if transport.sendBatchCalls != 1 {
		t.Fatalf("expected one batch send, got %d", transport.sendBatchCalls)
	}
	if len(transport.lastBatch) != 2 {
		t.Fatalf("expected two batch items, got %d", len(transport.lastBatch))
	}
}

func TestProviderSendsTransactionImmediatelyEvenWhenBatchEnabled(t *testing.T) {
	t.Parallel()

	transport := &fakeTransport{sendResult: core.TransportResult{StatusCode: 201}}
	provider := New(
		"https://duckbug.local/api/ingest/project:key",
		WithTransport(transport),
		WithAsync(false),
		WithBatchSize(10),
	)

	provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeTransaction, map[string]any{
		"eventId":     "a",
		"traceId":     "trace-1",
		"spanId":      "span-1",
		"transaction": "GET /checkout",
		"op":          "http.server",
		"startTime":   1,
		"endTime":     2,
		"duration":    1,
	}))

	if transport.sendCalls != 1 {
		t.Fatalf("expected one single send for transaction, got %d", transport.sendCalls)
	}
	if transport.sendBatchCalls != 0 {
		t.Fatalf("expected no batch send for transaction, got %d", transport.sendBatchCalls)
	}
}

func TestProviderAppliesPrivacyAndBeforeSend(t *testing.T) {
	t.Parallel()

	transport := &fakeTransport{sendResult: core.TransportResult{StatusCode: 201}}
	provider := New(
		"https://duckbug.local/api/ingest/project:key",
		WithTransport(transport),
		WithAsync(false),
		WithPrivacy(PrivacyOptions{
			CaptureRequestContext: true,
			CaptureHeaders:        false,
			CaptureBody:           false,
			CaptureSession:        false,
			CaptureCookies:        false,
			CaptureFiles:          false,
			CaptureEnv:            false,
		}),
		WithBeforeSend(func(eventType core.EventType, payload map[string]any) (map[string]any, bool) {
			payload["sdk"] = map[string]any{"name": "duckbug-go"}
			return payload, true
		}),
	)

	provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeLog, map[string]any{
		"eventId":     "a",
		"time":        1,
		"level":       "INFO",
		"message":     "first",
		"headers":     map[string]any{"Authorization": "***"},
		"bodyParams":  map[string]any{"token": "***"},
		"cookies":     map[string]any{"sid": "1"},
		"session":     map[string]any{"user": "42"},
		"files":       map[string]any{"avatar": "a.png"},
		"env":         map[string]any{"API_KEY": "***"},
		"queryParams": map[string]any{"page": 1},
	}))

	if transport.sendCalls != 1 {
		t.Fatalf("expected one single send, got %d", transport.sendCalls)
	}
	if _, ok := transport.lastPayload["headers"]; ok {
		t.Fatal("expected headers to be removed by privacy config")
	}
	if _, ok := transport.lastPayload["bodyParams"]; ok {
		t.Fatal("expected bodyParams to be removed by privacy config")
	}
	if _, ok := transport.lastPayload["env"]; ok {
		t.Fatal("expected env to be removed by privacy config")
	}
	if _, ok := transport.lastPayload["queryParams"]; !ok {
		t.Fatal("expected queryParams to be preserved")
	}
	if sdk, ok := transport.lastPayload["sdk"].(map[string]any); !ok || sdk["name"] != "duckbug-go" {
		t.Fatalf("expected beforeSend mutation to survive, got %#v", transport.lastPayload["sdk"])
	}
}

func TestProviderDuplicateConflictDoesNotCallFailureHandler(t *testing.T) {
	t.Parallel()

	transport := &fakeTransport{
		sendResult: core.TransportResult{
			StatusCode: 409,
			Duplicate:  true,
		},
	}
	failures := 0
	provider := New(
		"https://duckbug.local/api/ingest/project:key",
		WithTransport(transport),
		WithAsync(false),
		WithTransportFailureHandler(func(info core.FailureInfo) {
			failures++
		}),
	)

	provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeError, map[string]any{
		"eventId":    "a",
		"time":       1,
		"message":    "boom",
		"stacktrace": []any{},
		"file":       "main.go",
		"line":       1,
	}))

	if failures != 0 {
		t.Fatalf("expected duplicate conflict to be treated as success, got %d failures", failures)
	}
}

func TestProviderCallsFailureHandlerOnTransportError(t *testing.T) {
	t.Parallel()

	transport := &fakeTransport{
		sendResult: core.TransportResult{
			StatusCode:   500,
			ResponseBody: "backend failed",
			Attempts:     1,
		},
	}
	var captured core.FailureInfo
	provider := New(
		"https://duckbug.local/api/ingest/project:key",
		WithTransport(transport),
		WithAsync(false),
		WithTransportFailureHandler(func(info core.FailureInfo) {
			captured = info
		}),
	)

	provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeError, map[string]any{
		"eventId":    "a",
		"time":       1,
		"message":    "boom",
		"stacktrace": []any{},
		"file":       "main.go",
		"line":       1,
	}))

	if captured.Type != core.EventTypeError {
		t.Fatalf("expected failure info for error event, got %#v", captured.Type)
	}
	if captured.Result.StatusCode != 500 {
		t.Fatalf("expected status 500, got %d", captured.Result.StatusCode)
	}
	if captured.Message == "" {
		t.Fatal("expected non-empty failure message")
	}
}

func TestProviderDropsWhenQueueIsFull(t *testing.T) {
	t.Parallel()

	sendBlock := make(chan struct{})
	transport := &fakeTransport{
		sendResult: core.TransportResult{StatusCode: 201},
		sendBlock:  sendBlock,
	}
	failures := 0
	provider := New(
		"https://duckbug.local/api/ingest/project:key",
		WithTransport(transport),
		WithQueueSize(1),
		WithTransportFailureHandler(func(info core.FailureInfo) {
			failures++
		}),
	)

	for i := 0; i < 1000; i++ {
		provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeLog, map[string]any{
			"eventId": fmt.Sprintf("%d", i),
			"time":    i + 1,
			"level":   "INFO",
			"message": "queued",
		}))
	}
	close(sendBlock)
	provider.Flush(context.Background())

	if failures == 0 {
		t.Fatal("expected at least one queue-full failure")
	}
}

func TestProviderConfigEnablesAsyncByDefault(t *testing.T) {
	t.Parallel()

	provider := NewWithConfig(Config{
		DSN: "https://duckbug.local/api/ingest/project:key",
	})

	if !provider.async {
		t.Fatal("expected async delivery to be enabled by default")
	}
	if provider.queue == nil {
		t.Fatal("expected async provider queue to be initialized")
	}
}

// uuid4Pattern is the server's `validate:"omitempty,uuid4"` rule spelled out:
// ingest rejects anything else with 400, so an id this provider mints has to
// match it or the event is dropped instead of deduplicated.
var uuid4Pattern = regexp.MustCompile(
	`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`,
)

func TestProviderMintsEventIDWhenCallerOmitsIt(t *testing.T) {
	t.Parallel()

	transport := &fakeTransport{sendResult: core.TransportResult{StatusCode: 201}}
	provider := New(
		"https://duckbug.local/api/ingest/project:key",
		WithTransport(transport),
		WithAsync(false),
	)

	provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeLog, map[string]any{
		"time":    1,
		"level":   "INFO",
		"message": "no id from the caller",
	}))

	eventID, ok := transport.lastPayload["eventId"].(string)
	if !ok {
		t.Fatalf("expected provider to mint an eventId, got %#v", transport.lastPayload["eventId"])
	}
	if !uuid4Pattern.MatchString(eventID) {
		t.Fatalf("expected a uuid4 the server accepts, got %q", eventID)
	}
}

func TestProviderMintsDistinctEventIDsPerEvent(t *testing.T) {
	t.Parallel()

	transport := &fakeTransport{batchResult: core.TransportResult{StatusCode: 201}}
	provider := New(
		"https://duckbug.local/api/ingest/project:key",
		WithTransport(transport),
		WithAsync(false),
		WithBatchSize(2),
	)

	for i := 0; i < 2; i++ {
		provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeLog, map[string]any{
			"time":    i + 1,
			"level":   "INFO",
			"message": "batched without an id",
		}))
	}

	if len(transport.lastBatch) != 2 {
		t.Fatalf("expected two batch items, got %d", len(transport.lastBatch))
	}
	first, _ := transport.lastBatch[0]["eventId"].(string)
	second, _ := transport.lastBatch[1]["eventId"].(string)
	if !uuid4Pattern.MatchString(first) || !uuid4Pattern.MatchString(second) {
		t.Fatalf("expected uuid4 ids on both batch items, got %q and %q", first, second)
	}
	if first == second {
		t.Fatalf("expected distinct ids per event, both were %q", first)
	}
}

func TestProviderKeepsCallerSuppliedEventID(t *testing.T) {
	t.Parallel()

	transport := &fakeTransport{sendResult: core.TransportResult{StatusCode: 201}}
	provider := New(
		"https://duckbug.local/api/ingest/project:key",
		WithTransport(transport),
		WithAsync(false),
	)

	const callerID = "550e8400-e29b-41d4-a716-446655440000"
	provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeLog, map[string]any{
		"eventId": callerID,
		"time":    1,
		"level":   "INFO",
		"message": "caller owns the id",
	}))

	if got := transport.lastPayload["eventId"]; got != callerID {
		t.Fatalf("expected the caller's id to survive, got %#v", got)
	}
}

func TestProviderRestoresEventIDDroppedByBeforeSend(t *testing.T) {
	t.Parallel()

	transport := &fakeTransport{sendResult: core.TransportResult{StatusCode: 201}}
	provider := New(
		"https://duckbug.local/api/ingest/project:key",
		WithTransport(transport),
		WithAsync(false),
		WithBeforeSend(func(_ core.EventType, payload map[string]any) (map[string]any, bool) {
			delete(payload, "eventId")
			return payload, true
		}),
	)

	provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeLog, map[string]any{
		"eventId": "550e8400-e29b-41d4-a716-446655440000",
		"time":    1,
		"level":   "INFO",
		"message": "beforeSend dropped the id",
	}))

	eventID, ok := transport.lastPayload["eventId"].(string)
	if !ok || !uuid4Pattern.MatchString(eventID) {
		t.Fatalf("expected a uuid4 to be restored after beforeSend, got %#v", transport.lastPayload["eventId"])
	}
}

func TestProviderFlushWaitsForBackgroundTimerFlush(t *testing.T) {
	t.Parallel()

	batchStarted := make(chan struct{})
	sendBlock := make(chan struct{})
	transport := &fakeTransport{
		batchResult:  core.TransportResult{StatusCode: 201},
		batchStarted: batchStarted,
		sendBlock:    sendBlock,
	}
	provider := New(
		"https://duckbug.local/api/ingest/project:key",
		WithTransport(transport),
		WithBatchSize(10),
		WithFlushInterval(5*time.Millisecond),
	)

	for i := 0; i < 2; i++ {
		provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeLog, map[string]any{
			"time":    i + 1,
			"level":   "INFO",
			"message": fmt.Sprintf("event-%d", i),
		}))
	}

	select {
	case <-batchStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for background timer flush to start")
	}

	flushReturned := make(chan struct{})
	go func() {
		provider.Flush(context.Background())
		close(flushReturned)
	}()

	select {
	case <-flushReturned:
		close(sendBlock)
		t.Fatal("Flush returned while background timer batch send was still in flight")
	case <-time.After(50 * time.Millisecond):
	}

	close(sendBlock)

	select {
	case <-flushReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Flush to return after background send completed")
	}

	transport.mu.Lock()
	defer transport.mu.Unlock()
	if transport.sendBatchCalls != 1 {
		t.Fatalf("expected 1 batch send, got %d", transport.sendBatchCalls)
	}
	if len(transport.lastBatch) != 2 {
		t.Fatalf("expected 2 items in flushed batch, got %d", len(transport.lastBatch))
	}
}

func TestProviderCapsBatchSizeAtMax(t *testing.T) {
	t.Parallel()

	transport := &fakeTransport{
		sendResult:  core.TransportResult{StatusCode: 201},
		batchResult: core.TransportResult{StatusCode: 201},
	}
	provider := New(
		"https://duckbug.local/api/ingest/project:key",
		WithTransport(transport),
		WithAsync(false),
		WithBatchSize(1500),
	)

	if provider.batchSize != maxBatchSize {
		t.Fatalf("expected batchSize to be capped at %d, got %d", maxBatchSize, provider.batchSize)
	}

	const totalEvents = 1005
	for i := 0; i < totalEvents; i++ {
		provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeLog, map[string]any{
			"time":    i + 1,
			"level":   "INFO",
			"message": fmt.Sprintf("event-%d", i),
		}))
	}
	provider.Flush(context.Background())

	transport.mu.Lock()
	defer transport.mu.Unlock()
	if transport.sendCalls != 0 {
		t.Fatalf("expected no single sends, got %d", transport.sendCalls)
	}
	if len(transport.batches) != 2 {
		t.Fatalf("expected 2 batch sends, got %d", len(transport.batches))
	}
	if len(transport.batches[0]) != maxBatchSize {
		t.Fatalf("expected first batch size %d, got %d", maxBatchSize, len(transport.batches[0]))
	}
	if len(transport.batches[1]) != totalEvents-maxBatchSize {
		t.Fatalf("expected second batch size %d, got %d", totalEvents-maxBatchSize, len(transport.batches[1]))
	}
}

func TestProviderFlushChunksOversizedBuffer(t *testing.T) {
	t.Parallel()

	transport := &fakeTransport{
		sendResult:  core.TransportResult{StatusCode: 201},
		batchResult: core.TransportResult{StatusCode: 201},
	}
	provider := NewWithConfig(Config{
		DSN:          "https://duckbug.local/api/ingest/project:key",
		Transport:    transport,
		DisableAsync: true,
		BatchSize:    5000,
	})
	if provider.batchSize != maxBatchSize {
		t.Fatalf("expected batchSize to be capped at %d, got %d", maxBatchSize, provider.batchSize)
	}

	provider.mu.Lock()
	for i := 0; i < maxBatchSize+1; i++ {
		provider.buffers[core.EventTypeLog] = append(provider.buffers[core.EventTypeLog], map[string]any{
			"eventId": core.NewEventID(),
			"time":    i + 1,
			"level":   "INFO",
			"message": fmt.Sprintf("event-%d", i),
		})
	}
	provider.mu.Unlock()

	provider.Flush(context.Background())

	transport.mu.Lock()
	defer transport.mu.Unlock()
	if len(transport.batches) != 1 || len(transport.batches[0]) != maxBatchSize {
		t.Fatalf("expected one batch of %d items, got %d batches", maxBatchSize, len(transport.batches))
	}
	if transport.sendCalls != 1 {
		t.Fatalf("expected 1 single send for trailing item, got %d", transport.sendCalls)
	}
}

func TestProviderFlushRespectsContextCancellationDuringBackgroundFlush(t *testing.T) {
	t.Parallel()

	batchStarted := make(chan struct{})
	sendBlock := make(chan struct{})
	transport := &fakeTransport{
		batchResult:  core.TransportResult{StatusCode: 201},
		batchStarted: batchStarted,
		sendBlock:    sendBlock,
	}
	provider := New(
		"https://duckbug.local/api/ingest/project:key",
		WithTransport(transport),
		WithBatchSize(10),
		WithFlushInterval(5*time.Millisecond),
	)

	for i := 0; i < 2; i++ {
		provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeLog, map[string]any{
			"time":    i + 1,
			"level":   "INFO",
			"message": fmt.Sprintf("event-%d", i),
		}))
	}

	select {
	case <-batchStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for background timer flush to start")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	flushReturned := make(chan struct{})
	go func() {
		provider.Flush(ctx)
		close(flushReturned)
	}()

	select {
	case <-flushReturned:
	case <-time.After(2 * time.Second):
		close(sendBlock)
		t.Fatal("expected Flush to return promptly when context expires")
	}

	close(sendBlock)
	provider.Flush(context.Background())

	transport.mu.Lock()
	defer transport.mu.Unlock()
	if transport.sendBatchCalls != 1 {
		t.Fatalf("expected 1 batch send after unblocking, got %d", transport.sendBatchCalls)
	}
}

func TestProviderConcurrentCaptureAndFlush(t *testing.T) {
	t.Parallel()

	transport := &fakeTransport{
		sendResult:  core.TransportResult{StatusCode: 201},
		batchResult: core.TransportResult{StatusCode: 201},
	}
	provider := New(
		"https://duckbug.local/api/ingest/project:key",
		WithTransport(transport),
		WithBatchSize(16),
		WithQueueSize(256),
		WithFlushInterval(2*time.Millisecond),
	)

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeLog, map[string]any{
					"time":    i + 1,
					"level":   "INFO",
					"message": fmt.Sprintf("worker-%d-event-%d", id, i),
				}))
				if i%5 == 0 {
					provider.Flush(context.Background())
				}
			}
		}(g)
	}
	wg.Wait()
	provider.Flush(context.Background())

	transport.mu.Lock()
	defer transport.mu.Unlock()
	totalDelivered := transport.sendCalls
	for _, batch := range transport.batches {
		if len(batch) > maxBatchSize {
			t.Fatalf("batch size %d exceeded max %d", len(batch), maxBatchSize)
		}
		totalDelivered += len(batch)
	}
	if totalDelivered != 100 {
		t.Fatalf("expected 100 delivered events, got %d", totalDelivered)
	}
}

type contextAwareTransport struct {
	mu                     sync.Mutex
	errorStarted           chan struct{}
	errorOnce              sync.Once
	blockErrorUntilCtxDone bool
	delivered              map[core.EventType][]map[string]any
	canceledCalls          map[core.EventType]int
}

func newContextAwareTransport(blockErrorUntilCtxDone bool) *contextAwareTransport {
	return &contextAwareTransport{
		errorStarted:           make(chan struct{}),
		blockErrorUntilCtxDone: blockErrorUntilCtxDone,
		delivered:              map[core.EventType][]map[string]any{},
		canceledCalls:          map[core.EventType]int{},
	}
}

func (t *contextAwareTransport) Send(ctx context.Context, _ string, eventType core.EventType, data map[string]any) core.TransportResult {
	return t.handle(ctx, eventType, []map[string]any{data})
}

func (t *contextAwareTransport) SendBatch(ctx context.Context, _ string, eventType core.EventType, items []map[string]any) core.TransportResult {
	return t.handle(ctx, eventType, items)
}

func (t *contextAwareTransport) handle(ctx context.Context, eventType core.EventType, items []map[string]any) core.TransportResult {
	if eventType == core.EventTypeError && t.blockErrorUntilCtxDone {
		blocked := false
		t.errorOnce.Do(func() {
			close(t.errorStarted)
			blocked = true
		})
		if blocked {
			<-ctx.Done()
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if ctx != nil && ctx.Err() != nil {
		t.canceledCalls[eventType]++
		return core.TransportResult{
			ErrorMessage: ctx.Err().Error(),
			Attempts:     1,
		}
	}
	for _, item := range items {
		t.delivered[eventType] = append(t.delivered[eventType], cloneMap(item))
	}
	return core.TransportResult{StatusCode: 201, Attempts: 1}
}

func TestProviderFlushPreservesBufferedLogsWhenContextExpiresDuringErrorFlush(t *testing.T) {
	t.Parallel()

	for _, async := range []bool{true, false} {
		name := "sync"
		if async {
			name = "async"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			transport := newContextAwareTransport(true)
			var failuresMu sync.Mutex
			failureCounts := map[core.EventType]int{}

			provider := New(
				"https://duckbug.local/api/ingest/project:key",
				WithTransport(transport),
				WithAsync(async),
				WithBatchSize(10),
				WithFlushInterval(time.Hour),
				WithTransportFailureHandler(func(info core.FailureInfo) {
					failuresMu.Lock()
					failureCounts[info.Type]++
					failuresMu.Unlock()
				}),
			)

			provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeError, map[string]any{
				"time":       1,
				"message":    "boom",
				"stacktrace": []any{},
				"file":       "main.go",
				"line":       1,
			}))
			provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeLog, map[string]any{
				"time":    2,
				"level":   "INFO",
				"message": "log-1",
			}))
			provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeLog, map[string]any{
				"time":    3,
				"level":   "INFO",
				"message": "log-2",
			}))

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			flushReturned := make(chan struct{})
			go func() {
				provider.Flush(ctx)
				close(flushReturned)
			}()

			select {
			case <-transport.errorStarted:
			case <-time.After(2 * time.Second):
				cancel()
				t.Fatal("timed out waiting for error flush to start")
			}

			cancel()

			select {
			case <-flushReturned:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for canceled Flush to return")
			}

			provider.Flush(context.Background())

			transport.mu.Lock()
			canceledLogCalls := transport.canceledCalls[core.EventTypeLog]
			canceledErrorCalls := transport.canceledCalls[core.EventTypeError]
			deliveredLogs := append([]map[string]any(nil), transport.delivered[core.EventTypeLog]...)
			transport.mu.Unlock()

			if canceledErrorCalls != 1 {
				t.Fatalf("expected 1 canceled error flush attempt, got %d", canceledErrorCalls)
			}
			if canceledLogCalls != 0 {
				t.Fatalf("expected no log flush attempt with canceled context, got %d", canceledLogCalls)
			}
			if len(deliveredLogs) != 2 {
				t.Fatalf("expected 2 buffered logs to be delivered on subsequent Flush, got %d", len(deliveredLogs))
			}
			if deliveredLogs[0]["message"] != "log-1" || deliveredLogs[1]["message"] != "log-2" {
				t.Fatalf("unexpected delivered log messages: %#v, %#v", deliveredLogs[0]["message"], deliveredLogs[1]["message"])
			}

			failuresMu.Lock()
			logFailures := failureCounts[core.EventTypeLog]
			errorFailures := failureCounts[core.EventTypeError]
			failuresMu.Unlock()

			if errorFailures != 1 {
				t.Fatalf("expected 1 error transport failure, got %d", errorFailures)
			}
			if logFailures != 0 {
				t.Fatalf("expected no log transport failures, got %d", logFailures)
			}
		})
	}
}

func TestProviderSyncFlushWithCanceledContextPreservesBuffers(t *testing.T) {
	t.Parallel()

	transport := newContextAwareTransport(false)
	provider := New(
		"https://duckbug.local/api/ingest/project:key",
		WithTransport(transport),
		WithAsync(false),
		WithBatchSize(10),
	)

	provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeError, map[string]any{
		"time":       1,
		"message":    "boom",
		"stacktrace": []any{},
		"file":       "main.go",
		"line":       1,
	}))
	provider.CaptureEvent(context.Background(), core.NewEvent(core.EventTypeLog, map[string]any{
		"time":    2,
		"level":   "INFO",
		"message": "buffered-log",
	}))

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	provider.Flush(canceledCtx)

	transport.mu.Lock()
	if len(transport.canceledCalls) != 0 {
		t.Fatalf("expected no transport calls for canceled Flush, got %#v", transport.canceledCalls)
	}
	if len(transport.delivered[core.EventTypeError]) != 0 || len(transport.delivered[core.EventTypeLog]) != 0 {
		t.Fatalf("expected no deliveries during canceled Flush, got %#v", transport.delivered)
	}
	transport.mu.Unlock()

	provider.Flush(context.Background())

	transport.mu.Lock()
	defer transport.mu.Unlock()
	if len(transport.delivered[core.EventTypeError]) != 1 {
		t.Fatalf("expected 1 buffered error to be delivered on subsequent Flush, got %d", len(transport.delivered[core.EventTypeError]))
	}
	if len(transport.delivered[core.EventTypeLog]) != 1 {
		t.Fatalf("expected 1 buffered log to be delivered on subsequent Flush, got %d", len(transport.delivered[core.EventTypeLog]))
	}
}
