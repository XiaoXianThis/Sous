package hub

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

func TestResponsesProtocolMismatch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		message string
		want    bool
	}{
		{"missing endpoint", 404, "not found", true},
		{"method not allowed", 405, "method not allowed", true},
		{"explicit rejection", 400, "This model does not support the Responses API", true},
		{"chat only", 400, "This model only supports Chat Completions", true},
		{"stream rejection", 200, "Responses API is unsupported", true},
		{"missing model", 404, "The requested model does not exist", false},
		{"bad input", 400, "Responses API requires the input field", false},
		{"rate limit", 429, "Retry the Responses request", false},
		{"unauthorized", 401, "Unauthorized for Responses API", false},
		{"upstream unavailable", 503, "Gateway unavailable", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/responses" {
					t.Errorf("upstream path = %s", r.URL.Path)
				}
				if tc.status == http.StatusOK {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: {\"type\":\"error\",\"message\":%q}\n\n", tc.message)
					return
				}
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"error":{"message":%q}}`, tc.message)
			}))
			t.Cleanup(upstream.Close)
			p, err := provider.New(provider.Config{Kind: "openai-responses", BaseURL: upstream.URL + "/v1"})
			if err != nil {
				t.Fatal(err)
			}
			out := provider.ServeHTTPBody(context.Background(), p, "fixture", "", "/v1/responses", []byte(`{"input":"hi"}`), provider.ServeLimits{})
			if got := responsesProtocolMismatch("/v1/responses", out); got != tc.want {
				t.Errorf("mismatch = %t, want %t (relay body: %s)", got, tc.want, out.Body)
			}
			if responsesProtocolMismatch("/v1/chat/completions", out) {
				t.Error("classified a Chat Completions route as a Responses mismatch")
			}
		})
	}
}
