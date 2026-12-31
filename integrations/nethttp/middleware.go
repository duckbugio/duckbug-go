package nethttp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/duckbugio/duckbug-go"
	"github.com/duckbugio/duckbug-go/internal/sdkrequest"
	"github.com/duckbugio/duckbug-go/pond"
)

type Config struct {
	CapturePanics          bool
	CaptureHandled5xx      bool
	Repanic                bool
	ReadBody               bool
	MaxBodyBytes           int64
	Handled5xxMaxBodyBytes int
	CaptureTransactions    bool
	TransactionSampleRate  float64
	IgnoredPaths           []string
	IgnoredPathPrefixes    []string
	SkipRequest            func(*http.Request) bool
	PathTemplate           func(*http.Request) string
	PathRedactor           func(string) string
}

type Option func(*Config)

const defaultProductionTransactionSampleRate = 0.10

func Middleware(duck *duckbug.Duck, options ...Option) func(http.Handler) http.Handler {
	config := Config{
		CapturePanics:          true,
		ReadBody:               false,
		MaxBodyBytes:           64 << 10,
		Handled5xxMaxBodyBytes: 4 << 10,
		CaptureTransactions:    false,
		TransactionSampleRate:  1,
	}
	for _, option := range options {
		if option != nil {
			option(&config)
		}
	}

	return func(next http.Handler) http.Handler {
		if next == nil {
			next = http.NotFoundHandler()
		}

		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if shouldIgnoreRequest(r, config) {
				next.ServeHTTP(w, r)
				return
			}

			preOverride, hasPreOverride := pathOverride(r, config)
			reqCtx := buildRequestContext(r, config, preOverride, hasPreOverride)
			ctx := pond.WithRequestContext(r.Context(), reqCtx)
			r = r.WithContext(ctx)

			tracker := newResponseWriterTracker(w, config)
			tx := startTransaction(duck, r, config, preOverride, hasPreOverride)
			defer func() {
				if recovered := recover(); recovered != nil {
					capturePanic := duck != nil && config.CapturePanics
					captureTx := duck != nil && tx != nil

					var postCtx context.Context
					var postPath string
					if capturePanic || captureTx {
						postOverride, hasPostOverride := pathOverride(r, config)
						postCtx = contextWithResolvedURL(r, reqCtx, postOverride, hasPostOverride)
						if captureTx {
							postPath = resolvePath(r, postOverride, hasPostOverride)
						}
					}

					if capturePanic {
						duck.QuackRecoveredPanicContext(postCtx, recovered, "nethttp_middleware")
					}
					if config.Repanic {
						if captureTx {
							captureTransaction(duck, r, postCtx, tracker.responseStatus(false), tx, postPath)
						}
						panic(recovered)
					}
					if !tracker.wroteHeader && !tracker.hijacked {
						http.Error(tracker.writer, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
					}
					if captureTx {
						captureTransaction(duck, r, postCtx, tracker.responseStatus(false), tx, postPath)
					}
				}
			}()

			next.ServeHTTP(tracker.writer, r)

			statusCode := tracker.responseStatus(true)
			capture5xx := shouldCaptureHandled5xx(duck, tracker, config)
			captureTx := duck != nil && tx != nil && shouldCaptureTransaction(config.TransactionSampleRate, statusCode)
			if !capture5xx && !captureTx {
				return
			}

			postOverride, hasPostOverride := pathOverride(r, config)
			postCtx := contextWithResolvedURL(r, reqCtx, postOverride, hasPostOverride)
			postPath := resolvePath(r, postOverride, hasPostOverride)
			if capture5xx {
				captureHandled5xx(duck, r, postCtx, tracker, postPath)
			}
			if captureTx {
				captureTransaction(duck, r, postCtx, statusCode, tx, postPath)
			}
		})
	}
}

func WithCapturePanics(enabled bool) Option {
	return func(config *Config) {
		config.CapturePanics = enabled
	}
}

// WithProductionDefaults enables the most common HTTP server production setup:
// panic capture, handled 5xx capture, and transaction capture with conservative sampling.
func WithProductionDefaults() Option {
	return func(config *Config) {
		config.CapturePanics = true
		config.CaptureHandled5xx = true
		config.CaptureTransactions = true
		config.Handled5xxMaxBodyBytes = 4 << 10
		config.TransactionSampleRate = defaultProductionTransactionSampleRate
	}
}

func WithCaptureHandled5xx(enabled bool) Option {
	return func(config *Config) {
		config.CaptureHandled5xx = enabled
	}
}

func WithRepanic(enabled bool) Option {
	return func(config *Config) {
		config.Repanic = enabled
	}
}

func WithReadBody(enabled bool) Option {
	return func(config *Config) {
		config.ReadBody = enabled
	}
}

func WithMaxBodyBytes(limit int64) Option {
	return func(config *Config) {
		config.MaxBodyBytes = limit
	}
}

func WithHandled5xxMaxBodyBytes(limit int) Option {
	return func(config *Config) {
		config.Handled5xxMaxBodyBytes = limit
	}
}

func WithCaptureTransactions(enabled bool) Option {
	return func(config *Config) {
		config.CaptureTransactions = enabled
	}
}

func WithTransactionSampleRate(rate float64) Option {
	return func(config *Config) {
		config.TransactionSampleRate = rate
	}
}

func WithIgnoredPaths(paths ...string) Option {
	return func(config *Config) {
		config.IgnoredPaths = append(config.IgnoredPaths, paths...)
	}
}

func WithIgnoredPathPrefixes(prefixes ...string) Option {
	return func(config *Config) {
		config.IgnoredPathPrefixes = append(config.IgnoredPathPrefixes, prefixes...)
	}
}

func WithSkipRequest(fn func(*http.Request) bool) Option {
	return func(config *Config) {
		config.SkipRequest = fn
	}
}

// WithPathTemplate configures a resolver for the matched route template
// (for example, chi.RouteContext(r.Context()).RoutePattern()). When it returns
// a non-empty value, that template replaces the raw URL path in handled 5xx
// error messages, details["path"], transaction names/context, and middleware
// request URLs (handled 5xx errors, recovered panics, and transactions).
//
// Because RequestContext.URL is captured on r.Context() before next.ServeHTTP
// runs, for routers that populate the route pattern during next.ServeHTTP
// (such as chi with r.Use), WithPathTemplate alone does not rewrite the URL
// seen by LogContext, QuackContext, or slog calls inside matched handlers.
// Pass WithPathRedactor as well to redact secrets in those events and on
// unmatched routes.
func WithPathTemplate(fn func(*http.Request) string) Option {
	return func(config *Config) {
		config.PathTemplate = fn
	}
}

// WithPathRedactor configures a fallback redactor for raw URL paths when
// PathTemplate is not set or returns an empty string, including unmatched
// routes and pre-routing RequestContext.URL values used by LogContext,
// QuackContext, or slog calls inside handlers.
func WithPathRedactor(fn func(string) string) Option {
	return func(config *Config) {
		config.PathRedactor = fn
	}
}

// IsInternalRequest reports whether the request was generated by DuckBug SDK transport itself.
func IsInternalRequest(r *http.Request) bool {
	return sdkrequest.IsInternalRequest(r)
}

func shouldIgnoreRequest(r *http.Request, config Config) bool {
	if r == nil {
		return true
	}
	if IsInternalRequest(r) {
		return true
	}
	if config.SkipRequest != nil && config.SkipRequest(r) {
		return true
	}

	path := strings.TrimSpace(r.URL.Path)
	for _, item := range config.IgnoredPaths {
		if path == strings.TrimSpace(item) {
			return true
		}
	}
	for _, item := range config.IgnoredPathPrefixes {
		prefix := strings.TrimSpace(item)
		if prefix != "" && strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func startTransaction(
	duck *duckbug.Duck,
	r *http.Request,
	config Config,
	overridePath string,
	hasOverride bool,
) *duckbug.Transaction {
	if duck == nil || !config.CaptureTransactions || isWebsocketRequest(r) {
		return nil
	}

	path := resolvePath(r, overridePath, hasOverride)
	method := requestMethod(r)
	userAgent := requestUserAgent(r)

	tx := duck.StartTransaction(method+" "+path, "http.server")
	tx.SetContext(map[string]any{
		"method":    method,
		"path":      path,
		"userAgent": userAgent,
	})
	return tx
}

func captureTransaction(
	duck *duckbug.Duck,
	r *http.Request,
	ctx context.Context,
	statusCode int,
	tx *duckbug.Transaction,
	path string,
) {
	if duck == nil || tx == nil {
		return
	}

	method := requestMethod(r)
	userAgent := requestUserAgent(r)
	tx.SetName(method + " " + path)
	tx.SetContext(map[string]any{
		"method":    method,
		"path":      path,
		"userAgent": userAgent,
	})

	if statusCode != 0 {
		tx.AddMeasurement("http.response.status_code", statusCode, "code")
	}
	tx.Finish(transactionStatusFromHTTPStatus(statusCode))
	duck.CaptureTransactionContext(ctx, tx)
}

func shouldCaptureHandled5xx(duck *duckbug.Duck, tracker *responseWriterTracker, config Config) bool {
	return duck != nil && tracker != nil && config.CaptureHandled5xx && tracker.statusCode >= http.StatusInternalServerError
}

func captureHandled5xx(
	duck *duckbug.Duck,
	r *http.Request,
	ctx context.Context,
	tracker *responseWriterTracker,
	path string,
) {
	if duck == nil || tracker == nil {
		return
	}
	method := requestMethod(r)
	userAgent := requestUserAgent(r)
	responseBody := tracker.responseSnippet()
	responseMessage := extractResponseMessage(responseBody)
	details := map[string]any{
		"method":                method,
		"path":                  path,
		"status":                tracker.statusCode,
		"userAgent":             userAgent,
		"responseAcceptedBytes": tracker.acceptedBytes,
	}
	if responseMessage != "" {
		details["responseMessage"] = responseMessage
	}
	if responseBody != "" {
		details["responseBody"] = responseBody
	}
	duck.QuackContextDetails(
		ctx,
		httpStatusError(tracker.statusCode, method, path),
		details,
		true,
		"nethttp_response_5xx",
	)
}

func extractResponseMessage(body string) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	var payload struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err == nil && strings.TrimSpace(payload.Message) != "" {
		return strings.TrimSpace(payload.Message)
	}
	return body
}

func httpStatusError(statusCode int, method, path string) error {
	method = strings.TrimSpace(method)
	if method == "" {
		method = http.MethodGet
	}
	path = strings.TrimSpace(path)
	if path == "" {
		path = "/"
	}
	return fmt.Errorf("http %d: %s %s", statusCode, method, path)
}

func shouldCaptureTransaction(sampleRate float64, statusCode int) bool {
	if statusCode >= http.StatusInternalServerError {
		return true
	}
	switch {
	case sampleRate <= 0:
		return false
	case sampleRate >= 1:
		return true
	default:
		return rand.Float64() < sampleRate
	}
}

func transactionStatusFromHTTPStatus(statusCode int) string {
	switch {
	case statusCode == 0:
		return "unknown_error"
	case statusCode >= http.StatusInternalServerError:
		return "internal_error"
	case statusCode >= http.StatusBadRequest:
		return "invalid_argument"
	default:
		return "ok"
	}
}

func isWebsocketRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket")
}

func buildRequestContext(
	r *http.Request,
	config Config,
	overridePath string,
	hasOverride bool,
) pond.RequestContext {
	return pond.RequestContext{
		IP:          clientIP(r),
		URL:         requestURL(r, overridePath, hasOverride),
		Method:      strings.TrimSpace(r.Method),
		Headers:     headersToMap(r.Header),
		QueryParams: valuesToMap(r.URL.Query()),
		BodyParams:  bodyParams(r, config),
		Cookies:     cookiesToMap(r.Cookies()),
	}
}

func contextWithResolvedURL(
	r *http.Request,
	reqCtx pond.RequestContext,
	overridePath string,
	hasOverride bool,
) context.Context {
	if r == nil {
		return context.Background()
	}
	if !hasOverride {
		return r.Context()
	}
	updatedURL := requestURL(r, overridePath, true)
	if updatedURL == reqCtx.URL {
		return r.Context()
	}
	reqCtx.URL = updatedURL
	return pond.WithRequestContext(r.Context(), reqCtx)
}

func pathOverride(r *http.Request, config Config) (string, bool) {
	if r != nil && config.PathTemplate != nil {
		if template := strings.TrimSpace(config.PathTemplate(r)); template != "" {
			return template, true
		}
	}

	if r != nil && r.URL != nil && config.PathRedactor != nil {
		rawPath := strings.TrimSpace(r.URL.Path)
		if rawPath != "" {
			if redacted := strings.TrimSpace(config.PathRedactor(rawPath)); redacted != "" && redacted != rawPath {
				return redacted, true
			}
		}
	}

	return "", false
}

func resolvePath(r *http.Request, overridePath string, hasOverride bool) string {
	if hasOverride {
		return overridePath
	}
	if r != nil && r.URL != nil {
		if path := strings.TrimSpace(r.URL.Path); path != "" {
			return path
		}
	}
	return "/"
}

func requestMethod(r *http.Request) string {
	if r != nil {
		if method := strings.TrimSpace(r.Method); method != "" {
			return method
		}
	}
	return http.MethodGet
}

func requestUserAgent(r *http.Request) string {
	if r == nil {
		return ""
	}
	return strings.TrimSpace(r.Header.Get("User-Agent"))
}

func clientIP(r *http.Request) string {
	candidates := []string{
		r.Header.Get("CF-Connecting-IP"),
		r.Header.Get("X-Forwarded-For"),
		r.Header.Get("X-Real-IP"),
		r.Header.Get("Client-IP"),
	}
	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		if strings.Contains(candidate, ",") {
			candidate = strings.TrimSpace(strings.Split(candidate, ",")[0])
		}
		if ip := net.ParseIP(candidate); ip != nil {
			return ip.String()
		}
	}

	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil {
		if ip := net.ParseIP(host); ip != nil {
			return ip.String()
		}
	}
	if ip := net.ParseIP(strings.TrimSpace(r.RemoteAddr)); ip != nil {
		return ip.String()
	}
	return ""
}

func requestURL(r *http.Request, overridePath string, hasOverride bool) string {
	if r == nil || r.URL == nil {
		return ""
	}

	scheme := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
	if scheme == "" {
		if r.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}

	if hasOverride {
		return formatRequestURLWithPath(r, scheme, overridePath)
	}

	if r.Host == "" {
		return r.URL.String()
	}

	cloned := *r.URL
	cloned.Scheme = scheme
	cloned.Host = r.Host
	return cloned.String()
}

func formatRequestURLWithPath(r *http.Request, scheme string, path string) string {
	var buf strings.Builder
	if r.Host != "" {
		buf.WriteString(scheme)
		buf.WriteString("://")
		buf.WriteString(r.Host)
		if !strings.HasPrefix(path, "/") {
			buf.WriteByte('/')
		}
		buf.WriteString(path)
	} else {
		if r.URL.Scheme != "" {
			buf.WriteString(r.URL.Scheme)
			buf.WriteByte(':')
		}
		if r.URL.Host != "" {
			buf.WriteString("//")
			buf.WriteString(r.URL.Host)
			if !strings.HasPrefix(path, "/") {
				buf.WriteByte('/')
			}
		}
		buf.WriteString(path)
	}
	if r.URL.ForceQuery || r.URL.RawQuery != "" {
		buf.WriteByte('?')
		buf.WriteString(r.URL.RawQuery)
	}
	if r.URL.Fragment != "" {
		buf.WriteByte('#')
		buf.WriteString(r.URL.EscapedFragment())
	}
	return buf.String()
}

func headersToMap(headers http.Header) map[string]any {
	if len(headers) == 0 {
		return nil
	}
	out := make(map[string]any, len(headers))
	for key, values := range headers {
		if len(values) == 0 {
			continue
		}
		if len(values) == 1 {
			out[key] = values[0]
			continue
		}
		items := make([]any, len(values))
		for i := range values {
			items[i] = values[i]
		}
		out[key] = items
	}
	return out
}

func valuesToMap(values url.Values) map[string]any {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]any, len(values))
	for key, items := range values {
		if len(items) == 0 {
			continue
		}
		if len(items) == 1 {
			out[key] = items[0]
			continue
		}
		normalized := make([]any, len(items))
		for i := range items {
			normalized[i] = items[i]
		}
		out[key] = normalized
	}
	return out
}

func cookiesToMap(cookies []*http.Cookie) map[string]any {
	if len(cookies) == 0 {
		return nil
	}
	out := make(map[string]any, len(cookies))
	for _, item := range cookies {
		out[item.Name] = item.Value
	}
	return out
}

func bodyParams(r *http.Request, config Config) map[string]any {
	if !config.ReadBody || r == nil || r.Body == nil {
		return nil
	}
	if config.MaxBodyBytes <= 0 {
		return nil
	}
	if r.ContentLength <= 0 || r.ContentLength > config.MaxBodyBytes {
		return nil
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil
	}
	r.Body = io.NopCloser(bytes.NewReader(body))

	contentType := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	switch {
	case strings.Contains(contentType, "application/json"):
		var decoded any
		if err := json.Unmarshal(body, &decoded); err != nil {
			return nil
		}
		if mapped, ok := decoded.(map[string]any); ok {
			return mapped
		}
	case strings.Contains(contentType, "application/x-www-form-urlencoded"):
		values, err := url.ParseQuery(string(body))
		if err != nil {
			return nil
		}
		return valuesToMap(values)
	}

	return nil
}
