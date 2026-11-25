package provider

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// UpstreamError holds only the HTTP facts needed to classify an upstream
// failure. It is separate from the client-facing status, body and headers.
type UpstreamError struct {
	Status     int       `json:"status"`
	RetryAfter string    `json:"retry_after,omitempty"`
	ResetAt    time.Time `json:"reset_at,omitzero"`
	ReceivedAt time.Time `json:"-"`
}

func newAPIError(resp *http.Response, body []byte, receivedAt time.Time) *APIError {
	return &APIError{
		Status:     resp.StatusCode,
		Body:       string(body),
		RetryAfter: retryAfterHeader(resp.Header.Get("Retry-After")),
		ResetAt:    resetAtHeader(resp.Header, receivedAt),
		ReceivedAt: receivedAt,
	}
}

func retryAfterHeader(value string) string {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil && seconds <= math.MaxInt64/uint64(time.Second) {
		return strconv.FormatUint(seconds, 10)
	}
	if date, err := http.ParseTime(value); err == nil {
		return date.UTC().Format(http.TimeFormat)
	}
	return ""
}

func resetAtHeader(header http.Header, receivedAt time.Time) time.Time {
	var latest time.Time
	add := func(reset time.Time) {
		if reset.After(receivedAt) && reset.After(latest) && reset.Year() <= 9999 {
			latest = reset.UTC()
		}
	}
	// Only parse known header formats. Never infer a reset from the body or
	// guess whether an arbitrary numeric header is a timestamp or a delay.
	const lastRFC3339Second = 253402300799 // 9999-12-31T23:59:59Z
	if seconds, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil && seconds >= 0 && seconds <= lastRFC3339Second {
		add(time.Unix(seconds, 0))
	}
	for _, name := range []string{"requests", "tokens"} {
		prefix := "X-RateLimit-"
		if n, err := strconv.ParseUint(header.Get(prefix+"Remaining-"+name), 10, 64); err == nil && n > 0 {
			continue
		}
		if delay, err := time.ParseDuration(header.Get(prefix + "Reset-" + name)); err == nil && delay > 0 {
			add(receivedAt.Add(delay))
		}
	}
	for _, name := range []string{"requests", "tokens", "input-tokens", "output-tokens"} {
		prefix := "Anthropic-RateLimit-" + name
		if n, err := strconv.ParseUint(header.Get(prefix+"-Remaining"), 10, 64); err == nil && n > 0 {
			continue
		}
		if reset, err := time.Parse(time.RFC3339, header.Get(prefix+"-Reset")); err == nil {
			add(reset)
		}
	}
	return latest
}

func upstreamFailure(err error) (int, string, *UpstreamError) {
	msg := err.Error()
	if len(msg) > 600 {
		msg = msg[:600]
	}
	msg = "model request failed: " + msg
	status := http.StatusBadGateway
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return status, msg, nil
	}
	if apiErr.Status == http.StatusTooManyRequests {
		status = http.StatusTooManyRequests
	}
	return status, msg, &UpstreamError{
		Status:     apiErr.Status,
		RetryAfter: retryAfterHeader(apiErr.RetryAfter),
		ResetAt:    apiErr.ResetAt,
		ReceivedAt: apiErr.ReceivedAt,
	}
}
