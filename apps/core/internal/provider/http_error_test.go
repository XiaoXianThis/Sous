package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestHTTPErrorMetadataFromUpstream(t *testing.T) {
	reset := time.Now().UTC().Truncate(time.Second).Add(2 * time.Hour)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", reset.Add(-time.Hour).Format(http.TimeFormat))
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"limit reached"}}`)
	}))
	defer server.Close()
	for _, kind := range []string{"openai-chat", "openai-responses", "anthropic-messages"} {
		cfg := Config{Kind: kind, BaseURL: server.URL, Client: server.Client()}
		p, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		_, streamErr := p.Stream(t.Context(), conversation(), nil)
		_, listErr := ListModels(t.Context(), cfg)
		for _, err := range []error{streamErr, listErr} {
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != 429 || apiErr.RetryAfter != reset.Add(-time.Hour).Format(http.TimeFormat) || !apiErr.ResetAt.Equal(reset) || apiErr.ReceivedAt.IsZero() {
				t.Fatalf("%s: upstream metadata lost: %v (%+v)", kind, err, apiErr)
			}
		}
	}
}

func TestServedKeepsUpstreamStatusSeparate(t *testing.T) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	const message = `{"messages":[{"role":"user","content":"hi"}]}`
	for path, body := range map[string]string{
		"/v1/responses":        `{"input":"hi"}`,
		"/v1/chat/completions": message,
		"/v1/messages":         message,
	} {
		t.Run(path, func(t *testing.T) {
			for _, tc := range []struct {
				err              error
				status, upstream int
			}{
				{fmt.Errorf("wrapper: %w", &APIError{Status: 429, Body: "limit reached", RetryAfter: "00060", ResetAt: at, ReceivedAt: at.Add(-time.Hour)}), 429, 429},
				{&APIError{Status: 503, Body: "bad gateway: 429 rate limit"}, 502, 503},
				{&APIError{Status: 502, Body: "rate exceeded: 429"}, 502, 502},
				{&APIError{Status: 401, Body: "unrelated error mentions rate or 429"}, 502, 401},
				{errors.New("transport: rate exceeded: 429"), 502, 0},
				{context.Canceled, 502, 0},
			} {
				p := &flaky{failFor: 1, err: tc.err}
				out := ServeHTTPBody(t.Context(), p, "m", "", path, []byte(body), ServeLimits{})
				if out.Status != tc.status || (tc.upstream == 0) != (out.Upstream == nil) || out.Upstream != nil && out.Upstream.Status != tc.upstream {
					t.Fatalf("error %v translated to %d / %+v, want %d / %d", tc.err, out.Status, out.Upstream, tc.status, tc.upstream)
				}
				if tc.upstream == 429 {
					if out.Upstream.RetryAfter != "60" || !out.Upstream.ResetAt.Equal(at) || !out.Upstream.ReceivedAt.Equal(at.Add(-time.Hour)) {
						t.Fatalf("upstream timing metadata lost: %+v", out.Upstream)
					}
					meta, err := json.Marshal(out.Upstream)
					if err != nil || string(meta) != `{"status":429,"retry_after":"60","reset_at":"2026-11-25T12:00:00Z"}` {
						t.Fatalf("metadata = %s, err = %v", meta, err)
					}
					if strings.Contains(string(out.Body), "reset_at") || strings.Contains(string(out.Body), "retry_after") {
						t.Fatalf("metadata leaked into the existing wire body: %s", out.Body)
					}
				}
			}
		})
	}
}

func TestResetAtAllowlistedFormats(t *testing.T) {
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    time.Time
	}{
		{"openai", map[string]string{"x-ratelimit-reset-requests": "1m30s", "x-ratelimit-reset-tokens": "1h", "x-ratelimit-remaining-tokens": "12"}, at.Add(90 * time.Second)},
		{"anthropic", map[string]string{"anthropic-ratelimit-output-tokens-reset": "2026-11-26T12:00:00Z"}, at.Add(24 * time.Hour)},
		{"ambiguous", map[string]string{"ratelimit-reset": "120", "x-ratelimit-reset": "120", "x-reset-at": "2026-11-26T12:00:00Z"}, time.Time{}},
		{"malformed", map[string]string{"anthropic-ratelimit-requests-reset": "tomorrow", "x-ratelimit-reset-tokens": "-15m", "x-ratelimit-reset": "9999999999999999999"}, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := make(http.Header)
			for k, v := range tc.headers {
				h.Set(k, v)
			}
			if got := resetAtHeader(h, at); !got.Equal(tc.want) {
				t.Fatalf("reset = %v, want %v", got, tc.want)
			}
		})
	}
	for _, value := range []string{"-1", "1.5", "9999999999999999999", "unstructured 429"} {
		if got := retryAfterHeader(value); got != "" {
			t.Fatalf("invalid Retry-After retained: %q", got)
		}
	}
}
