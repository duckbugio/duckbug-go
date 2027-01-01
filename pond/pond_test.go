package pond

import (
	"context"
	"encoding/json"
	"net/url"
	"reflect"
	"testing"
)

func TestSanitizeValueMasksSlicesAndMaps(t *testing.T) {
	t.Parallel()

	p := New(Config{
		SensitiveFields: []string{"custom_secret"},
		EnvProvider:     func() map[string]string { return nil },
	})

	t.Run("slice of map[string]any", func(t *testing.T) {
		t.Parallel()

		input := []map[string]any{
			{
				"category": "auth",
				"token":    "raw-token",
				"data": map[string]any{
					"password":      "nested-password",
					"custom_secret": "nested-custom",
					"user":          "alice",
				},
			},
			{
				"category": "http",
				"nested": []map[string]string{
					{"api_key": "raw-api-key", "ok": "yes"},
				},
			},
		}

		got := p.SanitizeValue(input)
		items, ok := got.([]any)
		if !ok || len(items) != 2 {
			t.Fatalf("expected []any of length 2, got %#v", got)
		}

		first := mustMap(t, items[0])
		if first["token"] != DefaultMask {
			t.Fatalf("expected token to be masked, got %#v", first["token"])
		}
		if first["category"] != "auth" {
			t.Fatalf("expected category to be preserved, got %#v", first["category"])
		}
		data := mustMap(t, first["data"])
		if data["password"] != DefaultMask {
			t.Fatalf("expected nested password to be masked, got %#v", data["password"])
		}
		if data["custom_secret"] != DefaultMask {
			t.Fatalf("expected nested custom_secret to be masked, got %#v", data["custom_secret"])
		}
		if data["user"] != "alice" {
			t.Fatalf("expected user to be preserved, got %#v", data["user"])
		}

		second := mustMap(t, items[1])
		nested, ok := second["nested"].([]any)
		if !ok || len(nested) != 1 {
			t.Fatalf("expected nested slice of length 1, got %#v", second["nested"])
		}
		nestedItem := mustMap(t, nested[0])
		if nestedItem["api_key"] != DefaultMask {
			t.Fatalf("expected nested api_key to be masked, got %#v", nestedItem["api_key"])
		}
		if nestedItem["ok"] != "yes" {
			t.Fatalf("expected nested ok to be preserved, got %#v", nestedItem["ok"])
		}

		// Original input must remain untouched.
		if input[0]["token"] != "raw-token" {
			t.Fatalf("expected original input not to be mutated, got %#v", input[0]["token"])
		}
		if input[0]["data"].(map[string]any)["password"] != "nested-password" {
			t.Fatalf("expected original nested map not to be mutated")
		}
	})

	t.Run("other slice, array, named map, and pointer types", func(t *testing.T) {
		t.Parallel()

		type namedMap map[string]any
		type namedBreadcrumbs []map[string]any

		namedInput := namedBreadcrumbs{
			{"token": "raw-token", "label": "step-1"},
		}
		namedGot, ok := p.SanitizeValue(namedInput).([]any)
		if !ok || len(namedGot) != 1 {
			t.Fatalf("expected named slice to sanitize to []any, got %#v", namedGot)
		}
		if mustMap(t, namedGot[0])["token"] != DefaultMask {
			t.Fatalf("expected token in named slice to be masked, got %#v", namedGot[0])
		}

		stringMaps := []map[string]string{
			{"password": "pw", "keep": "ok"},
		}
		stringMapsGot, ok := p.SanitizeValue(stringMaps).([]any)
		if !ok || len(stringMapsGot) != 1 {
			t.Fatalf("expected []map[string]string to sanitize to []any, got %#v", stringMapsGot)
		}
		if mustMap(t, stringMapsGot[0])["password"] != DefaultMask || mustMap(t, stringMapsGot[0])["keep"] != "ok" {
			t.Fatalf("unexpected sanitized []map[string]string: %#v", stringMapsGot[0])
		}

		intMaps := []map[string]int{
			{"secret": 999, "count": 2},
		}
		intMapsGot, ok := p.SanitizeValue(intMaps).([]any)
		if !ok || len(intMapsGot) != 1 {
			t.Fatalf("expected []map[string]int to sanitize to []any, got %#v", intMapsGot)
		}
		if mustMap(t, intMapsGot[0])["secret"] != DefaultMask || mustMap(t, intMapsGot[0])["count"] != 2 {
			t.Fatalf("unexpected sanitized []map[string]int: %#v", intMapsGot[0])
		}

		urlValuesSlice := []url.Values{
			{"token": {"abc"}, "page": {"1"}},
		}
		urlValuesGot, ok := p.SanitizeValue(urlValuesSlice).([]any)
		if !ok || len(urlValuesGot) != 1 {
			t.Fatalf("expected []url.Values to sanitize to []any, got %#v", urlValuesGot)
		}
		urlValuesItem := mustMap(t, urlValuesGot[0])
		if urlValuesItem["token"] != DefaultMask {
			t.Fatalf("expected token in url.Values to be masked, got %#v", urlValuesItem["token"])
		}
		if !reflect.DeepEqual(urlValuesItem["page"], []any{"1"}) {
			t.Fatalf("expected page in url.Values to be preserved, got %#v", urlValuesItem["page"])
		}

		nestedSlices := [][]map[string]any{
			{{"password": "pw"}},
		}
		nestedGot, ok := p.SanitizeValue(nestedSlices).([]any)
		if !ok || len(nestedGot) != 1 {
			t.Fatalf("expected [][]map[string]any to sanitize, got %#v", nestedGot)
		}
		innerSlice, ok := nestedGot[0].([]any)
		if !ok || len(innerSlice) != 1 || mustMap(t, innerSlice[0])["password"] != DefaultMask {
			t.Fatalf("unexpected nested slice result: %#v", nestedGot)
		}

		arrayOfMaps := [2]map[string]any{
			{"token": "raw"},
			{"ok": true},
		}
		arrayGot, ok := p.SanitizeValue(arrayOfMaps).([]any)
		if !ok || len(arrayGot) != 2 {
			t.Fatalf("expected array of maps to sanitize to []any, got %#v", arrayGot)
		}
		if mustMap(t, arrayGot[0])["token"] != DefaultMask || mustMap(t, arrayGot[1])["ok"] != true {
			t.Fatalf("unexpected array of maps result: %#v", arrayGot)
		}

		custom := namedMap{"authorization": "Bearer secret", "env": "prod"}
		customGot := mustMap(t, p.SanitizeValue(&custom))
		if customGot["authorization"] != DefaultMask || customGot["env"] != "prod" {
			t.Fatalf("unexpected pointer to named map result: %#v", customGot)
		}

		var nilMapPtr *map[string]any
		if got := p.SanitizeValue(nilMapPtr); got != nil {
			t.Fatalf("expected nil map pointer to return nil, got %#v", got)
		}

		var nilSlice []map[string]any
		if got := p.SanitizeValue(nilSlice); got != nil {
			t.Fatalf("expected nil slice to return nil, got %#v", got)
		}

		emptySlice := []map[string]any{}
		if got, ok := p.SanitizeValue(emptySlice).([]any); !ok || len(got) != 0 {
			t.Fatalf("expected empty non-nil slice to return empty []any, got %#v", got)
		}

		rawBytes := []byte("hello")
		if got, ok := p.SanitizeValue(rawBytes).([]byte); !ok || string(got) != "hello" {
			t.Fatalf("expected []byte to be preserved, got %#v", got)
		}

		rawJSON := json.RawMessage(`{"a":1}`)
		if got, ok := p.SanitizeValue(rawJSON).(json.RawMessage); !ok || string(got) != `{"a":1}` {
			t.Fatalf("expected json.RawMessage to be preserved, got %#v", got)
		}
	})
}

func TestSanitizeURLMasksSensitiveQueryParams(t *testing.T) {
	t.Parallel()

	p := New(Config{
		SensitiveFields: []string{"access_key"},
		EnvProvider:     func() map[string]string { return nil },
	})

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty",
			in:   "   ",
			want: "",
		},
		{
			name: "no query",
			in:   "https://example.com/checkout",
			want: "https://example.com/checkout",
		},
		{
			name: "grpc full method",
			in:   "/checkout.Checkout/Pay",
			want: "/checkout.Checkout/Pay",
		},
		{
			name: "non-sensitive query preserved",
			in:   "https://example.com/checkout?page=2&sort=asc",
			want: "https://example.com/checkout?page=2&sort=asc",
		},
		{
			name: "single sensitive param",
			in:   "https://example.com/checkout?token=abc",
			want: "https://example.com/checkout?token=***",
		},
		{
			name: "mixed sensitive and non-sensitive preserves order",
			in:   "https://example.com/checkout?page=1&token=abc&password=123&sort=desc&access_key=custom",
			want: "https://example.com/checkout?page=1&token=***&password=***&sort=desc&access_key=***",
		},
		{
			name: "repeated sensitive params",
			in:   "https://example.com/checkout?token=first&page=2&token=second",
			want: "https://example.com/checkout?token=***&page=2&token=***",
		},
		{
			name: "case insensitive sensitive keys",
			in:   "https://example.com/checkout?TOKEN=abc&Api_Key=xyz",
			want: "https://example.com/checkout?TOKEN=***&Api_Key=***",
		},
		{
			name: "percent encoded sensitive key",
			in:   "https://example.com/checkout?api%5Fkey=secret&%74oken=abc&ok=1",
			want: "https://example.com/checkout?api%5Fkey=***&%74oken=***&ok=1",
		},
		{
			name: "preserves fragment",
			in:   "https://example.com/checkout?token=abc&page=1#summary",
			want: "https://example.com/checkout?token=***&page=1#summary",
		},
		{
			name: "relative url",
			in:   "/checkout?token=abc&page=1",
			want: "/checkout?token=***&page=1",
		},
		{
			name: "preserves route template and redacted path markers unescaped",
			in:   "https://example.com/ingest/{projectID}:{key}/errors?token=abc&batch=1",
			want: "https://example.com/ingest/{projectID}:{key}/errors?token=***&batch=1",
		},
		{
			name: "preserves redacted path marker unescaped",
			in:   "https://example.com/ingest/[redacted]/logs?token=abc&batch=1",
			want: "https://example.com/ingest/[redacted]/logs?token=***&batch=1",
		},
		{
			name: "semicolon separated query params",
			in:   "https://example.com/checkout?page=1;token=secret&ok=1",
			want: "https://example.com/checkout?page=1;token=***&ok=1",
		},
		{
			name: "sensitive value containing semicolon masked completely",
			in:   "https://example.com/checkout?token=part1;part2&ok=1",
			want: "https://example.com/checkout?token=***&ok=1",
		},
		{
			name: "non-sensitive value containing semicolon untouched",
			in:   "https://example.com/checkout?filter=a;b",
			want: "https://example.com/checkout?filter=a;b",
		},
		{
			name: "sensitive key with empty value",
			in:   "https://example.com/checkout?token=&page=1",
			want: "https://example.com/checkout?token=***&page=1",
		},
		{
			name: "sensitive key without equals sign",
			in:   "https://example.com/checkout?token&page=1",
			want: "https://example.com/checkout?token&page=1",
		},
		{
			name: "value containing equals sign",
			in:   "https://example.com/checkout?token=a=b=c&page=1",
			want: "https://example.com/checkout?token=***&page=1",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := p.SanitizeURL(tc.in); got != tc.want {
				t.Fatalf("SanitizeURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSanitizeURLCustomMaskAndNilReceiver(t *testing.T) {
	t.Parallel()

	custom := New(Config{
		Mask:        "[REDACTED]",
		EnvProvider: func() map[string]string { return nil },
	})
	if got := custom.SanitizeURL("https://example.com/checkout?token=abc&page=1"); got != "https://example.com/checkout?token=[REDACTED]&page=1" {
		t.Fatalf("unexpected custom-masked url: %q", got)
	}

	delimiters := New(Config{
		Mask:        "redacted&masked",
		EnvProvider: func() map[string]string { return nil },
	})
	if got := delimiters.SanitizeURL("https://example.com/checkout?token=abc&page=1"); got != "https://example.com/checkout?token=redacted%26masked&page=1" {
		t.Fatalf("unexpected delimiter-escaped custom-masked url: %q", got)
	}

	var nilPond *Pond
	if got := nilPond.SanitizeURL("https://example.com/checkout?token=abc"); got != "https://example.com/checkout?token=***" {
		t.Fatalf("expected nil pond to mask url with defaults, got %q", got)
	}
}

func TestCollectSanitizesRequestURL(t *testing.T) {
	t.Parallel()

	p := New(Config{
		SensitiveFields: []string{"api_token"},
		EnvProvider:     func() map[string]string { return nil },
	})

	ctx := WithRequestContext(context.Background(), RequestContext{
		URL: "https://example.com/checkout?token=abc&api_token=xyz&page=1",
		QueryParams: map[string]any{
			"token":     "abc",
			"api_token": "xyz",
			"page":      "1",
		},
	})

	collected := p.Collect(ctx)
	if collected.URL != "https://example.com/checkout?token=***&api_token=***&page=1" {
		t.Fatalf("unexpected collected url: %q", collected.URL)
	}
	if collected.QueryParams["token"] != DefaultMask || collected.QueryParams["api_token"] != DefaultMask {
		t.Fatalf("expected sensitive queryParams to be masked, got %#v", collected.QueryParams)
	}
	if collected.QueryParams["page"] != "1" {
		t.Fatalf("expected non-sensitive queryParam to be preserved, got %#v", collected.QueryParams)
	}
}

func mustMap(t *testing.T, value any) map[string]any {
	t.Helper()
	mapped, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any, got %T (%#v)", value, value)
	}
	return mapped
}

func TestSanitizeURLRemovesUserInfo(t *testing.T) {
	p := Ripple(nil)
	for raw, want := range map[string]string{
		"https://user:pass@example.com/a?x=1":         "https://example.com/a?x=1",
		"https://user@example.com":                    "https://example.com",
		"https://u:p@ss@example.com/a?token=t#f":      "https://example.com/a?token=***#f",
		"//user:pass@example.com/a":                   "//example.com/a",
		"https://example.com/@user?mail=a@b.c":        "https://example.com/@user?mail=a@b.c",
		"/login?next=https://user:pass@example.com/a": "/login?next=https://user:pass@example.com/a",
	} {
		if got := p.SanitizeURL(raw); got != want {
			t.Errorf("%q: got %q, want %q", raw, got, want)
		}
	}
}
