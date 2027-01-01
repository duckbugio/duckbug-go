package pond

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"strings"
)

const DefaultMask = "***"

var defaultSensitiveFields = []string{
	"password",
	"token",
	"api_key",
	"authorization",
	"cookie",
	"session",
	"secret",
}

var defaultSensitiveHeaderNames = []string{
	"authorization",
	"cookie",
	"set-cookie",
	"x-api-key",
	"x-auth-token",
}

type RequestContext struct {
	IP          string
	URL         string
	Method      string
	Headers     map[string]any
	QueryParams map[string]any
	BodyParams  map[string]any
	Cookies     map[string]any
	Session     map[string]any
	Files       map[string]any
}

type CollectedContext struct {
	IP          string
	URL         string
	Method      string
	Headers     map[string]any
	QueryParams map[string]any
	BodyParams  map[string]any
	Cookies     map[string]any
	Session     map[string]any
	Files       map[string]any
	Env         map[string]any
}

type Config struct {
	SensitiveFields      []string
	SensitiveHeaderNames []string
	Mask                 string
	EnvProvider          func() map[string]string
}

type Pond struct {
	sensitiveFields      map[string]struct{}
	sensitiveHeaderNames map[string]struct{}
	mask                 string
	envProvider          func() map[string]string
}

type requestContextKey struct{}

func Ripple(sensitiveFields []string) *Pond {
	return New(Config{
		SensitiveFields: sensitiveFields,
	})
}

func New(config Config) *Pond {
	mask := strings.TrimSpace(config.Mask)
	if mask == "" {
		mask = DefaultMask
	}

	fields := make(map[string]struct{}, len(defaultSensitiveFields)+len(config.SensitiveFields))
	for _, item := range defaultSensitiveFields {
		fields[strings.ToLower(strings.TrimSpace(item))] = struct{}{}
	}
	for _, item := range config.SensitiveFields {
		normalized := strings.ToLower(strings.TrimSpace(item))
		if normalized != "" {
			fields[normalized] = struct{}{}
		}
	}

	headers := make(map[string]struct{}, len(defaultSensitiveHeaderNames)+len(config.SensitiveHeaderNames))
	for _, item := range defaultSensitiveHeaderNames {
		headers[strings.ToLower(strings.TrimSpace(item))] = struct{}{}
	}
	for _, item := range config.SensitiveHeaderNames {
		normalized := strings.ToLower(strings.TrimSpace(item))
		if normalized != "" {
			headers[normalized] = struct{}{}
		}
	}

	envProvider := config.EnvProvider
	if envProvider == nil {
		envProvider = defaultEnvProvider
	}

	return &Pond{
		sensitiveFields:      fields,
		sensitiveHeaderNames: headers,
		mask:                 mask,
		envProvider:          envProvider,
	}
}

func WithRequestContext(ctx context.Context, req RequestContext) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, requestContextKey{}, req)
}

func RequestContextFromContext(ctx context.Context) (RequestContext, bool) {
	if ctx == nil {
		return RequestContext{}, false
	}
	req, ok := ctx.Value(requestContextKey{}).(RequestContext)
	return req, ok
}

func (p *Pond) Collect(ctx context.Context) CollectedContext {
	if p == nil {
		p = Ripple(nil)
	}

	var collected CollectedContext
	if req, ok := RequestContextFromContext(ctx); ok {
		collected = CollectedContext{
			IP:          strings.TrimSpace(req.IP),
			URL:         p.SanitizeURL(req.URL),
			Method:      strings.TrimSpace(req.Method),
			Headers:     p.SanitizeHeaders(req.Headers),
			QueryParams: p.SanitizeMap(req.QueryParams),
			BodyParams:  p.SanitizeMap(req.BodyParams),
			Cookies:     p.SanitizeMap(req.Cookies),
			Session:     p.SanitizeMap(req.Session),
			Files:       p.SanitizeMap(req.Files),
		}
	}

	collected.Env = p.SanitizeMap(stringMapToAnyMap(p.envProvider()))

	return collected
}

func (p *Pond) SanitizeHeaders(headers map[string]any) map[string]any {
	return p.sanitizeMap(headers, true)
}

func (p *Pond) SanitizeMap(values map[string]any) map[string]any {
	return p.sanitizeMap(values, false)
}

func (p *Pond) SanitizeValue(value any) any {
	if p == nil {
		p = Ripple(nil)
	}
	return p.sanitizeValue(value, false)
}

func (p *Pond) SanitizeURL(rawURL string) string {
	if p == nil {
		p = Ripple(nil)
	}
	return p.sanitizeURL(rawURL)
}

func (p *Pond) sanitizeMap(values map[string]any, headerMode bool) map[string]any {
	if p == nil {
		p = Ripple(nil)
	}
	if len(values) == 0 {
		return nil
	}

	out := make(map[string]any, len(values))
	for key, value := range values {
		trimmedKey := strings.TrimSpace(key)
		if trimmedKey == "" {
			continue
		}

		if p.shouldMaskKey(trimmedKey, headerMode) {
			out[trimmedKey] = p.mask
			continue
		}

		out[trimmedKey] = p.sanitizeValue(value, false)
	}

	if len(out) == 0 {
		return nil
	}

	return out
}

func (p *Pond) sanitizeValue(value any, headerMode bool) any {
	switch typed := value.(type) {
	case nil:
		return nil
	case string, bool,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64:
		return typed
	case []byte:
		return typed
	case map[string]any:
		if sanitized := p.sanitizeMap(typed, headerMode); sanitized != nil {
			return sanitized
		}
		return nil
	case map[string]string:
		if sanitized := p.sanitizeMap(stringMapToAnyMap(typed), headerMode); sanitized != nil {
			return sanitized
		}
		return nil
	case []any:
		if typed == nil {
			return nil
		}
		out := make([]any, len(typed))
		for i := range typed {
			out[i] = p.sanitizeValue(typed[i], false)
		}
		return out
	case []map[string]any:
		if typed == nil {
			return nil
		}
		out := make([]any, len(typed))
		for i := range typed {
			if sanitized := p.sanitizeMap(typed[i], false); sanitized != nil {
				out[i] = sanitized
			}
		}
		return out
	case []map[string]string:
		if typed == nil {
			return nil
		}
		out := make([]any, len(typed))
		for i := range typed {
			if sanitized := p.sanitizeMap(stringMapToAnyMap(typed[i]), false); sanitized != nil {
				out[i] = sanitized
			}
		}
		return out
	case []string:
		if typed == nil {
			return nil
		}
		out := make([]any, len(typed))
		for i := range typed {
			out[i] = typed[i]
		}
		return out
	default:
		return p.sanitizeReflectValue(value, headerMode)
	}
}

func (p *Pond) sanitizeReflectValue(value any, headerMode bool) any {
	rv := reflect.ValueOf(value)
	if !rv.IsValid() {
		return nil
	}

	unwrapped := false
	for i := 0; i < 8 && (rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface); i++ {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
		unwrapped = true
	}

	switch rv.Kind() {
	case reflect.Map:
		if unwrapped {
			if m, ok := rv.Interface().(map[string]any); ok {
				if sanitized := p.sanitizeMap(m, headerMode); sanitized != nil {
					return sanitized
				}
				return nil
			}
			if m, ok := rv.Interface().(map[string]string); ok {
				if sanitized := p.sanitizeMap(stringMapToAnyMap(m), headerMode); sanitized != nil {
					return sanitized
				}
				return nil
			}
		}
		if rv.IsNil() || rv.Len() == 0 {
			return nil
		}
		out := make(map[string]any, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			var key string
			if iter.Key().Kind() == reflect.String {
				key = iter.Key().String()
			} else {
				key = fmt.Sprint(iter.Key().Interface())
			}
			trimmedKey := strings.TrimSpace(key)
			if trimmedKey == "" {
				continue
			}
			if p.shouldMaskKey(trimmedKey, headerMode) {
				out[trimmedKey] = p.mask
				continue
			}
			out[trimmedKey] = p.sanitizeValue(iter.Value().Interface(), false)
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case reflect.Slice:
		if rv.IsNil() {
			return nil
		}
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return value
		}
		out := make([]any, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			out[i] = p.sanitizeValue(rv.Index(i).Interface(), false)
		}
		return out
	case reflect.Array:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return value
		}
		out := make([]any, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			out[i] = p.sanitizeValue(rv.Index(i).Interface(), false)
		}
		return out
	default:
		return value
	}
}

func (p *Pond) sanitizeURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}

	trimmed = stripUserInfo(trimmed)
	beforeFrag, frag, hasFrag := strings.Cut(trimmed, "#")
	base, rawQuery, hasQuery := strings.Cut(beforeFrag, "?")
	if !hasQuery || rawQuery == "" {
		return trimmed
	}

	sanitizedQuery, changed := p.sanitizeRawQuery(rawQuery)
	if !changed {
		return trimmed
	}

	var buf strings.Builder
	buf.Grow(len(base) + 1 + len(sanitizedQuery) + len(frag) + 1)
	buf.WriteString(base)
	buf.WriteByte('?')
	buf.WriteString(sanitizedQuery)
	if hasFrag {
		buf.WriteByte('#')
		buf.WriteString(frag)
	}
	return buf.String()
}

// stripUserInfo removes the user name and password from a URL authority.
func stripUserInfo(rawURL string) string {
	marker := strings.Index(rawURL, "//")
	if marker < 0 || (marker > 0 && rawURL[marker-1] != ':') || strings.ContainsAny(rawURL[:marker], "/?#") {
		return rawURL
	}
	start := marker + len("//")
	end := len(rawURL)
	if i := strings.IndexAny(rawURL[start:], "/?#"); i >= 0 {
		end = start + i
	}
	at := strings.LastIndexByte(rawURL[start:end], '@')
	if at < 0 {
		return rawURL
	}
	return rawURL[:start] + rawURL[start+at+1:]
}

func (p *Pond) sanitizeRawQuery(rawQuery string) (string, bool) {
	parts := strings.Split(rawQuery, "&")
	changed := false

	for i, part := range parts {
		if part == "" {
			continue
		}
		sanitizedPart, partChanged := p.sanitizeQueryPart(part)
		if partChanged {
			parts[i] = sanitizedPart
			changed = true
		}
	}

	if !changed {
		return rawQuery, false
	}
	return strings.Join(parts, "&"), true
}

func (p *Pond) sanitizeQueryPart(part string) (string, bool) {
	rawKey, _, hasEq := strings.Cut(part, "=")
	if hasEq && !strings.Contains(rawKey, ";") {
		if p.shouldMaskQueryKey(rawKey) {
			return rawKey + "=" + p.maskedQueryValue(), true
		}
	}

	if !strings.Contains(part, ";") {
		return part, false
	}

	subParts := strings.Split(part, ";")
	changed := false
	for i, sub := range subParts {
		if sub == "" {
			continue
		}
		subKey, _, subHasEq := strings.Cut(sub, "=")
		if subHasEq && p.shouldMaskQueryKey(subKey) {
			subParts[i] = subKey + "=" + p.maskedQueryValue()
			changed = true
		}
	}
	if !changed {
		return part, false
	}
	return strings.Join(subParts, ";"), true
}

func (p *Pond) shouldMaskQueryKey(rawKey string) bool {
	if p.shouldMaskKey(rawKey, false) {
		return true
	}
	if decoded, err := url.QueryUnescape(rawKey); err == nil && decoded != rawKey {
		return p.shouldMaskKey(decoded, false)
	}
	return false
}

func (p *Pond) maskedQueryValue() string {
	mask := p.mask
	if mask == "" {
		mask = DefaultMask
	}
	return encodeQueryMask(mask)
}

func encodeQueryMask(mask string) string {
	if mask == DefaultMask {
		return DefaultMask
	}
	var buf strings.Builder
	for i := 0; i < len(mask); i++ {
		c := mask[i]
		if c == '&' || c == ';' || c == '#' || c == '=' || c == '%' || c == '+' || c <= ' ' || c == 0x7f {
			if buf.Len() == 0 {
				buf.Grow(len(mask) + 6)
				buf.WriteString(mask[:i])
			}
			buf.WriteString(url.QueryEscape(mask[i : i+1]))
			continue
		}
		if buf.Len() > 0 {
			buf.WriteByte(c)
		}
	}
	if buf.Len() == 0 {
		return mask
	}
	return buf.String()
}

func (p *Pond) shouldMaskKey(key string, headerMode bool) bool {
	normalized := strings.ToLower(strings.TrimSpace(key))
	if normalized == "" {
		return false
	}

	if headerMode {
		if _, ok := p.sensitiveHeaderNames[normalized]; ok {
			return true
		}
	}

	_, ok := p.sensitiveFields[normalized]
	return ok
}

func defaultEnvProvider() map[string]string {
	values := make(map[string]string)
	for _, item := range os.Environ() {
		key, value, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		values[key] = value
	}
	return values
}

func stringMapToAnyMap(values map[string]string) map[string]any {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}
