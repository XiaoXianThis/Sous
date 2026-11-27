package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
)

func TestFailureCause(t *testing.T) {
	api := func(status int, body string) error {
		return fmt.Errorf("stream: %w", &APIError{Status: status, Body: body})
	}
	for _, tc := range []struct {
		name   string
		err    error
		cause  string
		status int
	}{
		{"bad gateway", api(502, "<html>bad gateway</html>"), CauseUpstream, 502},
		{"gateway wraps invalid code", api(502, `{"error":{"code":"invalid_request","message":"private schema"}}`), CauseBadRequest, 502},
		{"gateway wraps invalid type", api(502, `{"error":{"code":"unexpected_code","type":"invalid_request_error"}}`), CauseBadRequest, 502},
		{"gateway wraps invalid type with numeric code", api(502, `{"error":{"code":400,"type":"invalid_request_error"}}`), CauseBadRequest, 502},
		{"gateway wraps invalid schema", api(502, `{"error":{"code":"invalid_function_parameters"}}`), CauseBadRequest, 502},
		{"does not classify message text as a code", api(502, `{"error":{"message":"invalid_request"}}`), CauseUpstream, 502},
		{"service unavailable", api(503, ""), CauseUpstream, 503},
		{"gateway timeout", api(504, ""), CauseTimeout, 504},
		{"request timeout", api(408, ""), CauseTimeout, 408},
		{"rate limited", api(429, `{"error":{"type":"rate_limit_error"}}`), CauseRateLimited, 429},
		{"quota by code", api(429, `{"error":{"code":"insufficient_quota","message":"sk-secret"}}`), CauseQuota, 429},
		{"payment required", api(402, ""), CauseQuota, 402},
		{"unauthorized", api(401, ""), CauseAuth, 401},
		{"forbidden", api(403, ""), CauseAuth, 403},
		{"model by status", api(404, ""), CauseModelUnavailable, 404},
		{"model by code", api(400, `{"error":{"code":"model_not_found"}}`), CauseModelUnavailable, 400},
		{"context by code", api(400, `{"error":{"code":"context_length_exceeded"}}`), CauseContextLength, 400},
		{"too large", api(413, ""), CauseContextLength, 413},
		{"bad request", api(400, "private provider diagnostic"), CauseBadRequest, 400},
		{"unsafe code ignored", api(400, `{"error":{"code":"https://evil.example/x"}}`), CauseBadRequest, 400},
		{"deadline", fmt.Errorf("call: %w", context.DeadlineExceeded), CauseTimeout, 0},
		{"net timeout", &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}, CauseTimeout, 0},
		{"refused", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, CauseNetwork, 0},
		{"reset", fmt.Errorf("read: %w", syscall.ECONNRESET), CauseNetwork, 0},
		{"cut stream", fmt.Errorf("sse: %w", io.ErrUnexpectedEOF), CauseNetwork, 0},
		{"stream event", errors.New("overloaded"), CauseStream, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cause, status := FailureCause(tc.err)
			if cause != tc.cause || status != tc.status {
				t.Fatalf("FailureCause = %q %d, want %q %d", cause, status, tc.cause, tc.status)
			}
		})
	}
}
